package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// dockerd is a fake of the parts of the Docker Engine API the runner calls.
type dockerd struct {
	mu      sync.Mutex
	calls   []string
	image   bool // the image has been pulled
	created map[string]any
	archive []byte // the last PUT archive body
	archQ   string
}

func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

func (d *dockerd) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.calls = append(d.calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	d.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/v1.41")
	switch {
	case p == "/_ping":
		w.Write([]byte("OK"))
	case p == "/info":
		json.NewEncoder(w).Encode(map[string]any{"Runtimes": map[string]any{"runc": map[string]any{}, "nvidia": map[string]any{}}})
	case p == "/containers/create":
		d.mu.Lock()
		has := d.image
		d.mu.Unlock()
		if !has {
			w.WriteHeader(404)
			w.Write([]byte(`{"message":"No such image: x"}`))
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		d.mu.Lock()
		d.created = body
		d.mu.Unlock()
		w.WriteHeader(201)
		w.Write([]byte(`{"Id":"abc123"}`))
	case p == "/images/create":
		d.mu.Lock()
		d.image = true
		d.mu.Unlock()
		w.Write([]byte(`{"status":"Pulling"}` + "\n" + `{"status":"Digest: sha256:..."}` + "\n"))
	case p == "/containers/abc123/archive" && r.Method == http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.archive, d.archQ = b, r.URL.RawQuery+" "+r.Header.Get("Content-Type")
		d.mu.Unlock()
		w.WriteHeader(200)
	case p == "/containers/abc123/start":
		w.WriteHeader(204)
	case p == "/containers/abc123/kill":
		w.WriteHeader(409)
		w.Write([]byte(`{"message":"is not running"}`))
	case p == "/containers/abc123/json":
		w.Write([]byte(`{"Id":"abc123","Name":"/potluck-ln-1","State":{"Running":false,"ExitCode":137,"OOMKilled":true,"Pid":0},"Config":{"Labels":{"potluck.launch_unit":"potluck-launch-ln-1"}}}`))
	case p == "/containers/missing/json":
		w.WriteHeader(404)
		w.Write([]byte(`{"message":"No such container: missing"}`))
	case p == "/containers/abc123/wait":
		w.Write([]byte(`{"StatusCode":137}`))
	case p == "/containers/abc123" && r.Method == http.MethodDelete:
		w.WriteHeader(204)
	case p == "/containers/json":
		w.Write([]byte(`[{"Id":"abc123","Names":["/potluck-ln-1"],"State":"running","Labels":{"potluck.launch_unit":"potluck-launch-ln-1"}}]`))
	case p == "/containers/abc123/logs":
		w.Write(frame(1, "line one\n"))
		w.Write(frame(2, "err two\n"))
	default:
		w.WriteHeader(500)
	}
}

func testDocker(t *testing.T) (*DockerEngine, *dockerd) {
	d := &dockerd{}
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	return &DockerEngine{HTTP: srv.Client(), Base: srv.URL + "/v1.41"}, d
}

func TestDockerEngineCalls(t *testing.T) {
	de, d := testDocker(t)
	ctx := context.Background()
	if err := de.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if nv, err := de.HasNvidiaRuntime(ctx); err != nil || !nv {
		t.Fatal(nv, err)
	}
	spec := ContainerSpec{Name: "potluck-ln-1", Image: digestImg, Cmd: []string{"serve", "--port", "50100"}, Env: []string{"A=1"},
		Labels: map[string]string{LabelUnit: "potluck-launch-ln-1"}, Binds: []Bind{{Source: "/srv/models", Target: "/models"}},
		Files: []File{{Path: "/potluck-launch/key", Mode: 0o444, Data: []byte("secret-key-0123456789")}},
		Ports: []int{50100}, BindAddr: "192.0.2.5", MemoryBytes: 3 << 30, GPU: true, OOMScoreAdj: 900}
	id, err := de.Create(ctx, spec)
	if err != nil || id != "abc123" {
		t.Fatal(id, err)
	}
	// The image was pulled by digest after the first create said 404.
	joined := strings.Join(d.calls, "\n")
	if !strings.Contains(joined, "POST /v1.41/images/create?fromImage=registry.example%2Feng%2Fimg%40sha256%3A0123") {
		t.Fatal(joined)
	}
	b, _ := json.Marshal(d.created)
	for _, want := range []string{`"Memory":3221225472`, `"MemorySwap":3221225472`, `"/srv/models:/models:ro"`,
		`"50100/tcp":[{"HostIp":"192.0.2.5","HostPort":"50100"}]`, `"Driver":"nvidia"`, `"Count":-1`, `"Init":true`, `"potluck.launch_unit":"potluck-launch-ln-1"`, `"OomScoreAdj":900`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("create body lacks %s: %s", want, b)
		}
	}
	if !strings.Contains(joined, "name=potluck-ln-1") {
		t.Fatal(joined)
	}
	// The key went in through the archive call, never in the create body.
	if strings.Contains(string(b), "secret-key") {
		t.Fatal("the key is in the create body")
	}
	if d.archQ != "path=%2F application/x-tar" {
		t.Fatal(d.archQ)
	}
	tr := tar.NewReader(bytes.NewReader(d.archive))
	var names []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		data, _ := io.ReadAll(tr)
		names = append(names, fmt.Sprintf("%s %o %s", h.Name, h.Mode, data))
	}
	if strings.Join(names, "|") != "potluck-launch/ 755 |potluck-launch/key 444 secret-key-0123456789" {
		t.Fatal(names)
	}
	if err := de.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := de.Kill(ctx, id, "KILL"); err != nil {
		t.Fatal("a 409 (not running) is not an error:", err)
	}
	st, err := de.Inspect(ctx, id)
	if err != nil || st.Name != "potluck-ln-1" || !st.OOMKilled || st.ExitCode != 137 || st.Labels[LabelUnit] != "potluck-launch-ln-1" {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := de.Inspect(ctx, "missing"); !errors.Is(err, ErrNoContainer) {
		t.Fatal(err)
	}
	if code, err := de.Wait(ctx, id); err != nil || code != 137 {
		t.Fatal(code, err)
	}
	list, err := de.List(ctx, LabelUnit)
	if err != nil || len(list) != 1 || !list[0].Running || list[0].Name != "potluck-ln-1" {
		t.Fatalf("%+v %v", list, err)
	}
	if !strings.Contains(joined+strings.Join(d.calls, "\n"), "filters=%7B%22label%22%3A%5B%22potluck.launch_unit%22%5D%7D") {
		t.Fatal(d.calls)
	}
	var buf bytes.Buffer
	if err := de.Logs(ctx, id, time.Unix(1700000000, 0), &buf); err != nil || buf.String() != "line one\nerr two\n" {
		t.Fatalf("%q %v", buf.String(), err)
	}
	if !strings.Contains(strings.Join(d.calls, "\n"), "since=1700000000") {
		t.Fatal(d.calls)
	}
	if err := de.Remove(ctx, id); err != nil {
		t.Fatal(err)
	}
}

func TestCreateBodyWithoutGPUOrPorts(t *testing.T) {
	b, _ := json.Marshal(CreateBody(ContainerSpec{Name: "n", Image: digestImg, MemoryBytes: 1 << 30}))
	s := string(b)
	if strings.Contains(s, "DeviceRequests") || strings.Contains(s, "PortBindings") || !strings.Contains(s, `"Cmd":[]`) || !strings.Contains(s, `"Memory":1073741824`) {
		t.Fatal(s)
	}
}

func TestDemuxTTYStream(t *testing.T) {
	var out bytes.Buffer
	if err := Demux(strings.NewReader("plain tty output\n"), &out); err != nil || out.String() != "plain tty output\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
	out.Reset()
	if err := Demux(io.MultiReader(bytes.NewReader(frame(1, "a")), bytes.NewReader(frame(2, "b\n"))), &out); err != nil || out.String() != "ab\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
}

func TestCreateBodyShmSize(t *testing.T) {
	b, _ := json.Marshal(CreateBody(ContainerSpec{Name: "n", Image: digestImg, MemoryBytes: 1 << 30, ShmBytes: 512 << 20}))
	if !strings.Contains(string(b), `"ShmSize":536870912`) {
		t.Fatalf("%s", b)
	}
	b, _ = json.Marshal(CreateBody(ContainerSpec{Name: "n", Image: digestImg, MemoryBytes: 1 << 30}))
	if strings.Contains(string(b), "ShmSize") {
		t.Fatalf("no shm asked, none sent: %s", b)
	}
}
