package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DockerEngine is a ContainerEngine on Docker's HTTP API (Engine API v1.41,
// Docker 20.10 or later), spoken over its unix socket with net/http: no
// client library. Every call is a plain HTTP request; tests point it at an
// httptest server.
type DockerEngine struct {
	// HTTP talks to the daemon; NewDockerEngine dials the unix socket.
	HTTP *http.Client
	// Base is the URL prefix of every call, "http://docker/v1.41" by default.
	Base string
}

// DefaultDockerSocket is where the Docker daemon listens.
const DefaultDockerSocket = "/var/run/docker.sock"

// NewDockerEngine returns a DockerEngine on the unix socket at path.
func NewDockerEngine(path string) *DockerEngine {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
		DisableCompression: true,
	}
	return &DockerEngine{HTTP: &http.Client{Transport: tr}, Base: "http://docker/v1.41"}
}

type dockerError struct {
	Message string `json:"message"`
}

func (d *DockerEngine) do(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	u := strings.TrimRight(d.Base, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return d.HTTP.Do(req)
}

// call makes a request and decodes a 2xx answer into out (nil: drained).
// A 404 is ErrNoContainer wrapped with the daemon's message.
func (d *DockerEngine) call(ctx context.Context, method, path string, q url.Values, body, out any) error {
	resp, err := d.do(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var e dockerError
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		json.Unmarshal(b, &e)
		msg := e.Message
		if msg == "" {
			msg = strings.TrimSpace(string(b))
		}
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("%w: %s", ErrNoContainer, msg)
		}
		return fmt.Errorf("docker %s %s: HTTP %d: %s", method, path, resp.StatusCode, msg)
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Ping implements ContainerEngine.
func (d *DockerEngine) Ping(ctx context.Context) error {
	return d.call(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

// HasNvidiaRuntime implements ContainerEngine: GET /info lists the
// runtime "nvidia" when the Nvidia container toolkit is set up.
func (d *DockerEngine) HasNvidiaRuntime(ctx context.Context) (bool, error) {
	var info struct {
		Runtimes map[string]json.RawMessage `json:"Runtimes"`
	}
	if err := d.call(ctx, http.MethodGet, "/info", nil, nil, &info); err != nil {
		return false, err
	}
	_, ok := info.Runtimes["nvidia"]
	return ok, nil
}

type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type deviceRequest struct {
	Driver       string     `json:"Driver"`
	Count        int        `json:"Count"`
	Capabilities [][]string `json:"Capabilities"`
}

type hostConfig struct {
	Binds          []string                 `json:"Binds,omitempty"`
	PortBindings   map[string][]portBinding `json:"PortBindings,omitempty"`
	Memory         int64                    `json:"Memory"`
	MemorySwap     int64                    `json:"MemorySwap"`
	OomScoreAdj    int                      `json:"OomScoreAdj,omitempty"`
	DeviceRequests []deviceRequest          `json:"DeviceRequests,omitempty"`
	ShmSize        int64                    `json:"ShmSize,omitempty"`
	Init           bool                     `json:"Init"`
	AutoRemove     bool                     `json:"AutoRemove"`
}

type createBody struct {
	Image        string              `json:"Image"`
	Cmd          []string            `json:"Cmd"`
	Env          []string            `json:"Env"`
	Labels       map[string]string   `json:"Labels"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	HostConfig   hostConfig          `json:"HostConfig"`
}

// CreateBody is the body of POST /containers/create for s (exported for
// tests and for the report of what runs on a real machine).
func CreateBody(s ContainerSpec) any {
	b := createBody{Image: s.Image, Cmd: s.Cmd, Env: s.Env, Labels: s.Labels,
		HostConfig: hostConfig{Memory: s.MemoryBytes, MemorySwap: s.MemoryBytes, OomScoreAdj: s.OOMScoreAdj, Init: true, ShmSize: s.ShmBytes}}
	if b.Cmd == nil {
		b.Cmd = []string{}
	}
	if b.Env == nil {
		b.Env = []string{}
	}
	for _, m := range s.Binds {
		b.HostConfig.Binds = append(b.HostConfig.Binds, m+":"+m+":ro")
	}
	if len(s.Ports) > 0 {
		b.ExposedPorts = map[string]struct{}{}
		b.HostConfig.PortBindings = map[string][]portBinding{}
		for _, p := range s.Ports {
			k := strconv.Itoa(p) + "/tcp"
			b.ExposedPorts[k] = struct{}{}
			b.HostConfig.PortBindings[k] = []portBinding{{HostIP: s.BindAddr, HostPort: strconv.Itoa(p)}}
		}
	}
	if s.GPU {
		b.HostConfig.DeviceRequests = []deviceRequest{{Driver: "nvidia", Count: -1, Capabilities: [][]string{{"gpu"}}}}
	}
	return b
}

// Create implements ContainerEngine: create, and on "no such image" pull
// the image by its digest and create again.
func (d *DockerEngine) Create(ctx context.Context, s ContainerSpec) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	q := url.Values{"name": {s.Name}}
	err := d.call(ctx, http.MethodPost, "/containers/create", q, CreateBody(s), &out)
	if errors.Is(err, ErrNoContainer) { // 404: the image is not here
		if perr := d.pull(ctx, s.Image); perr != nil {
			return "", perr
		}
		err = d.call(ctx, http.MethodPost, "/containers/create", q, CreateBody(s), &out)
	}
	if err != nil {
		return "", err
	}
	return out.ID, nil
}

// pull is POST /images/create?fromImage=<ref>: a stream of JSON progress
// objects; one with "error" fails the pull.
func (d *DockerEngine) pull(ctx context.Context, ref string) error {
	resp, err := d.do(ctx, http.MethodPost, "/images/create", url.Values{"fromImage": {ref}}, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("pull %s: HTTP %d: %s", ref, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&m); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("pull %s: %w", ref, err)
		}
		if m.Error != "" {
			return fmt.Errorf("pull %s: %s", ref, m.Error)
		}
	}
}

// Start implements ContainerEngine.
func (d *DockerEngine) Start(ctx context.Context, id string) error {
	return d.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

// Kill implements ContainerEngine. A container that is not running answers
// 409, which is not an error here: it is already stopped.
func (d *DockerEngine) Kill(ctx context.Context, id, signal string) error {
	err := d.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/kill", url.Values{"signal": {signal}}, nil, nil)
	if err != nil && strings.Contains(err.Error(), "HTTP 409") {
		return nil
	}
	return err
}

type inspectAnswer struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	State struct {
		Running   bool `json:"Running"`
		ExitCode  int  `json:"ExitCode"`
		OOMKilled bool `json:"OOMKilled"`
		Pid       int  `json:"Pid"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

// Inspect implements ContainerEngine.
func (d *DockerEngine) Inspect(ctx context.Context, idOrName string) (ContainerState, error) {
	var a inspectAnswer
	if err := d.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(idOrName)+"/json", nil, nil, &a); err != nil {
		return ContainerState{}, err
	}
	return ContainerState{ID: a.ID, Name: strings.TrimPrefix(a.Name, "/"), Running: a.State.Running, ExitCode: a.State.ExitCode,
		OOMKilled: a.State.OOMKilled, Pid: a.State.Pid, Labels: a.Config.Labels}, nil
}

// Wait implements ContainerEngine.
func (d *DockerEngine) Wait(ctx context.Context, id string) (int, error) {
	var out struct {
		StatusCode int `json:"StatusCode"`
	}
	if err := d.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/wait", url.Values{"condition": {"not-running"}}, nil, &out); err != nil {
		return -1, err
	}
	return out.StatusCode, nil
}

// Remove implements ContainerEngine.
func (d *DockerEngine) Remove(ctx context.Context, id string) error {
	return d.call(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), url.Values{"force": {"1"}}, nil, nil)
}

// List implements ContainerEngine.
func (d *DockerEngine) List(ctx context.Context, label string) ([]ContainerState, error) {
	f, _ := json.Marshal(map[string][]string{"label": {label}})
	var list []struct {
		ID     string            `json:"Id"`
		Names  []string          `json:"Names"`
		State  string            `json:"State"`
		Labels map[string]string `json:"Labels"`
	}
	if err := d.call(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {string(f)}}, nil, &list); err != nil {
		return nil, err
	}
	out := make([]ContainerState, 0, len(list))
	for _, c := range list {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		out = append(out, ContainerState{ID: c.ID, Name: name, Running: c.State == "running", Labels: c.Labels})
	}
	return out, nil
}

// Logs implements ContainerEngine: GET /containers/{id}/logs with follow,
// demultiplexed (a container without a TTY sends frames of an 8-byte
// header, the stream in byte 0 and the length in bytes 4 to 7).
func (d *DockerEngine) Logs(ctx context.Context, id string, since time.Time, w io.Writer) error {
	q := url.Values{"follow": {"1"}, "stdout": {"1"}, "stderr": {"1"}}
	if !since.IsZero() {
		q.Set("since", strconv.FormatInt(since.Unix(), 10))
	}
	resp, err := d.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/logs", q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("logs: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return Demux(resp.Body, w)
}

// Demux copies the payload of Docker's multiplexed log stream to w. A body
// that does not start with a frame header (a container with a TTY) is
// copied as it is.
func Demux(r io.Reader, w io.Writer) error {
	br := bufio.NewReader(r)
	first, err := br.Peek(1)
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	if first[0] > 2 {
		_, err := io.Copy(w, br)
		return err
	}
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil
			}
			return err
		}
		n := int64(binary.BigEndian.Uint32(hdr[4:]))
		if _, err := io.CopyN(w, br, n); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}
