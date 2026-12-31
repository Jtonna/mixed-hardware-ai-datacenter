package main

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// What the API does not expose for a running instance. A capture names
// them.
const (
	gapEnv     = "the environment of every role (no route reports a launched process's environment)"
	gapWorkers = "the argv of RPC workers (status reports only the serving role's command)"
)

// Normalized values: the parts of a command line that differ between two
// loads by design.
const (
	normPort    = "{port}"
	normKeyFile = "{keyfile}"
	normFolder  = "{folder}"
)

// Capture is one loaded profile's launch: as the API reports it (source
// api), or as capture-proc.sh read it on the nodes (source node,
// nodecapture.go).
type Capture struct {
	Format     string        `json:"format"`
	Profile    string        `json:"profile"`
	Kind       string        `json:"kind"`   // llama or script (api), node
	Source     string        `json:"source"` // api or node
	CapturedAt string        `json:"captured_at"`
	Roles      []CaptureRole `json:"roles"`
	NotExposed []string      `json:"not_exposed"`
	// SaltID names the salt of a node capture's hmac: values: two node
	// captures compare only when made with the same salt.
	SaltID string `json:"salt_id,omitempty"`
	// Checked: the capture was held against the instance loaded under
	// Profile (an API capture always is; a node capture when it was read
	// in while the profile was loaded, crossCheck).
	Checked bool `json:"checked_against_instance"`
	// Bodies is the profile's body when the capture was made (bodies.go).
	Bodies *BodyStamp `json:"bodies"`
	// CL is the captured script profile's CL table against the settings
	// when the capture was made (cldrift.go); nil for a kind llama profile.
	CL    *CLCheck `json:"cl_table,omitempty"`
	Notes []string `json:"notes,omitempty"`
}

// CaptureRole is one role's command line, and from a node capture its
// environment and its program's and libraries' hashes.
type CaptureRole struct {
	Role      string            `json:"role"`
	Node      string            `json:"node"`
	Program   string            `json:"program"`         // the program's file name
	Folder    string            `json:"folder"`          // its folder when known
	Argv      []string          `json:"argv"`            // after the program, normalized
	Removed   map[string]string `json:"removed"`         // what normalizing replaced (port, key file, worker ports)
	Env       map[string]string `json:"env"`             // nil: not exposed
	Build     string            `json:"build,omitempty"` // a script role's build
	ExeSHA256 string            `json:"exe_sha256,omitempty"`
	Libs      []CaptureLib      `json:"libs,omitempty"`
	Files     []CaptureFile     `json:"files,omitempty"` // node captures: the model files mapped (nil from the API)
	// MapsError: the process's maps could not be read, so its libraries
	// and model files are not known.
	MapsError string   `json:"maps_error,omitempty"`
	Notes     []string `json:"notes,omitempty"`
}

const captureFormat = "twin-capture/1"

// instanceOf is profile's instance in a status document, nil when none.
func instanceOf(st map[string]any, profile string) map[string]any {
	for _, i := range list(st["instances"]) {
		if str(obj(i)["profile"]) == profile {
			return obj(i)
		}
	}
	return nil
}

// captureFrom reads the capture of a ready instance.
func captureFrom(profile string, in map[string]any, now time.Time) (*Capture, error) {
	if in == nil {
		return nil, fmt.Errorf("refused: %s is not loaded (give --load --apply to load it for the capture)", profile)
	}
	if s := str(in["state"]); s != "ready" {
		return nil, fmt.Errorf("refused: %s is %s, not ready", profile, s)
	}
	if err := notStale(profile, in); err != nil {
		return nil, err
	}
	argv, err := splitCommand(str(in["cmd"]))
	if err != nil {
		return nil, fmt.Errorf("%s: the status command line: %v", profile, err)
	}
	if len(argv) == 0 {
		return nil, fmt.Errorf("%s: the status has no command line for the instance", profile)
	}
	r := CaptureRole{Role: "host", Node: str(in["host_node"]), Program: path.Base(argv[0])}
	if d := path.Dir(argv[0]); d != "." {
		r.Folder = d
	}
	r.Argv, r.Removed = normalize(argv[1:], r.Folder)
	r.Argv = redactArgv(r.Argv)
	c := &Capture{Format: captureFormat, Profile: profile, Kind: "llama", Source: "api", CapturedAt: now.UTC().Format(time.RFC3339), NotExposed: []string{gapEnv}, Checked: true}
	if sc := obj(in["script"]); sc != nil {
		c.Kind = "script"
		for _, role := range list(sc["roles"]) {
			if obj(role)["serves"] == true {
				r.Role, r.Node, r.Build = str(obj(role)["name"]), str(obj(role)["node"]), str(obj(role)["build"])
			}
		}
		if len(list(sc["roles"])) > 1 {
			c.NotExposed = append(c.NotExposed, gapWorkers)
		}
	} else if len(list(in["nodes"])) > 1 {
		c.NotExposed = append(c.NotExposed, gapWorkers)
	}
	c.Roles = []CaptureRole{r}
	return c, nil
}

// normalize replaces what differs between two loads by design: the value
// of --port and --api-key-file, the ports of --rpc's worker addresses,
// and the program's folder wherever an argument names it.
func normalize(args []string, folder string) ([]string, map[string]string) {
	out := slices.Clone(args)
	removed := map[string]string{}
	for i := 0; i+1 < len(out); i++ {
		switch out[i] {
		case "--port":
			removed["port"], out[i+1] = out[i+1], normPort
		case "--api-key-file":
			removed["keyfile"], out[i+1] = out[i+1], normKeyFile
		case "--rpc":
			addrs := strings.Split(out[i+1], ",")
			var ports []string
			for j, a := range addrs {
				if k := strings.LastIndexByte(a, ':'); k >= 0 {
					ports = append(ports, a[k+1:])
					addrs[j] = a[:k+1] + normPort
				}
			}
			removed["rpc_ports"], out[i+1] = strings.Join(ports, ","), strings.Join(addrs, ",")
		}
	}
	for i := range out {
		out[i] = normalizeValue(out[i], folder, "")
	}
	return out, removed
}

// hmacPrefix marks a value capture-proc.sh replaced by its HMAC.
const hmacPrefix = "hmac:"

// redacted replaces a secret in an API capture: the status reports a
// profile's arguments in clear but for the launch key.
const redacted = "{redacted}"

// secretFlag reports whether a flag's value may be a secret, by the
// rules of capture-proc.sh: a name with token, key, secret or pass (not
// one ending in -file), and -hft.
func secretFlag(f string) bool {
	f = strings.ToLower(f)
	return f == "-hft" || (strings.HasPrefix(f, "-") && !strings.HasSuffix(f, "-file") &&
		(strings.Contains(f, "token") || strings.Contains(f, "key") || strings.Contains(f, "secret") || strings.Contains(f, "pass")))
}

// urlCredentials matches a URL with a user part (scheme://user:pw@...).
var urlCredentials = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^/?#@]*@`)

// urlQuery matches a URL up to its query or fragment: a tokened or
// presigned URL (?token=..., ?X-Amz-Signature=...) carries its secret
// there, so everything from the "?" or "#" on is hidden.
var urlQuery = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^?#]*[?#]`)

// urlQueryAt is the index of the "?" or "#" that starts a URL's query or
// fragment in s, -1 when s holds no URL with one.
func urlQueryAt(s string) int {
	if loc := urlQuery.FindStringIndex(s); loc != nil {
		return loc[1] - 1
	}
	return -1
}

// redactArgv hides in an API capture what capture-proc.sh hides on a
// node: secret flags' values, arguments holding URL credentials, and the
// query and fragment of any URL. Both sides of a comparison are redacted
// alike, so equal stays equal; a difference in a secret is not seen.
func redactArgv(args []string) []string {
	out := slices.Clone(args)
	for i := 0; i < len(out); i++ {
		a := out[i]
		flag, _, eq := strings.Cut(a, "=")
		switch {
		case secretFlag(flag) && eq:
			out[i] = flag + "=" + redacted
		case secretFlag(flag) && i+1 < len(out):
			out[i+1] = redacted
			i++
		case urlCredentials.MatchString(a) && strings.HasPrefix(a, "-") && eq:
			out[i] = flag + "=" + redacted
		case urlCredentials.MatchString(a):
			out[i] = redacted
		case urlQueryAt(a) >= 0:
			out[i] = a[:urlQueryAt(a)] + redacted
		}
	}
	return out
}

// splitCommand reverses the scheduler's command rendering: arguments
// separated by single spaces, an argument with other characters in single
// quotes with ' written as '\”.
func splitCommand(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	in, started := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case in && c == '\'':
			in = false
		case in:
			cur.WriteByte(c)
		case c == '\'':
			in, started = true, true
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			started = true
		case c == ' ':
			if started {
				out = append(out, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteByte(c)
			started = true
		}
	}
	if in {
		return nil, fmt.Errorf("an unclosed quote")
	}
	if started {
		out = append(out, cur.String())
	}
	return out, nil
}

// ---- loading for a capture or a request ----

// loadGuard checks that profile may be loaded by the tool: it is not
// loaded, nothing is queued, nothing else runs on the nodes its plan
// takes, and the plan starts without evicting. It returns those nodes.
func loadGuard(ctx context.Context, c *Client, profile string) ([]string, error) {
	st, err := c.Status(ctx)
	if err != nil {
		return nil, err
	}
	if instanceOf(st, profile) != nil {
		return nil, fmt.Errorf("refused: %s is already loaded; --load loads only what is not", profile)
	}
	if q := list(st["queue"]); len(q) > 0 {
		return nil, fmt.Errorf("refused: %d request(s) are queued (%s first); --load waits for an idle fleet", len(q), str(obj(q[0])["profile"]))
	}
	plan, err := c.Plan(ctx, profile)
	if err != nil {
		return nil, err
	}
	if a := str(plan["action"]); a != "start" || len(list(plan["victims"])) > 0 {
		return nil, fmt.Errorf("refused: the plan of %s is %q with %d victim(s); the tool never evicts", profile, a, len(list(plan["victims"])))
	}
	var nodes []string
	for _, n := range list(plan["placement"]) {
		nodes = append(nodes, str(obj(n)["id"]))
	}
	if h := str(plan["host_node"]); h != "" && !slices.Contains(nodes, h) {
		nodes = append(nodes, h)
	}
	for _, i := range list(st["instances"]) {
		im := obj(i)
		for _, n := range instanceNodes(im) {
			if slices.Contains(nodes, n) {
				return nil, fmt.Errorf("refused: %s is loaded on %s, a node %s would use; the tool never evicts", str(im["profile"]), n, profile)
			}
		}
	}
	return nodes, nil
}

func instanceNodes(in map[string]any) []string {
	var out []string
	add := func(n string) {
		if n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	add(str(in["host_node"]))
	for _, n := range list(in["nodes"]) {
		add(str(obj(n)["id"]))
	}
	for _, r := range list(obj(in["script"])["roles"]) {
		add(str(obj(r)["node"]))
	}
	return out
}

// Loader loads a profile for one task and unloads it after.
type Loader struct {
	C    *Client
	Wait time.Duration
	Poll time.Duration
	Say  func(string) // tells the operator something while it runs; may be nil
}

// instanceID names one instance: its profile and when it was created. An
// instance loaded again, by anyone, has another.
func instanceID(in map[string]any) string {
	return str(in["profile"]) + "@" + str(in["created"])
}

// With runs fn with profile loaded. load false: profile must be loaded
// already and stays loaded. load true: the guard must pass; the tool
// loads, waits for ready, runs fn and unloads the instance it started,
// also when fn fails, once no request is in flight.
func (l Loader) With(ctx context.Context, profile string, load bool, fn func(inst map[string]any) error) error {
	if !load {
		st, err := l.C.Status(ctx)
		if err != nil {
			return err
		}
		in := instanceOf(st, profile)
		if in == nil || str(in["state"]) != "ready" {
			return fmt.Errorf("refused: %s is not loaded and ready (give --load --apply to load it)", profile)
		}
		return fn(in)
	}
	in, id, err := l.Load(ctx, profile)
	if err != nil {
		return err
	}
	ferr := fn(in)
	uerr := l.Unload(ctx, profile, id)
	if uerr != nil {
		uerr = fmt.Errorf("%w (%s, the instance --load started: unload it from the scheduler once it is idle)", uerr, id)
	}
	if ferr != nil {
		return errors.Join(ferr, uerr)
	}
	return uerr
}

// Load loads profile and waits until it is ready, leaving it loaded; it
// returns the instance and its id (instanceID), which Unload needs. The
// guard refuses unless profile is not loaded, nothing is queued and the
// nodes its plan takes are idle; it never evicts. A load that does not
// become ready is unloaded, if it is the instance this load started.
func (l Loader) Load(ctx context.Context, profile string) (map[string]any, string, error) {
	if err := l.start(ctx, profile); err != nil {
		return nil, "", err
	}
	in, id, err := l.waitReady(ctx, profile)
	if err != nil {
		if id != "" {
			err = errors.Join(err, l.Unload(ctx, profile, id))
		}
		return nil, "", err
	}
	return in, id, nil
}

// start asks for a load of profile once the guard passes.
func (l Loader) start(ctx context.Context, profile string) error {
	if _, err := loadGuard(ctx, l.C, profile); err != nil {
		return err
	}
	if err := l.C.Do(ctx, "POST", "/api/load", nil, nil, map[string]any{"model": profile}, nil); err != nil {
		return fmt.Errorf("load %s: %w", profile, err)
	}
	return nil
}

// waitReady waits for profile's instance to be ready. id is the instance
// first seen after the load, also when it never became ready.
func (l Loader) waitReady(ctx context.Context, profile string) (map[string]any, string, error) {
	deadline := time.Now().Add(l.Wait)
	id := ""
	for absent, failed := 0, 0; ; {
		st, err := l.status(ctx)
		if err != nil {
			if failed++; failed >= statusFails || ctx.Err() != nil {
				return nil, id, fmt.Errorf("the status could not be read %d time(s) in a row: %w", failed, err)
			}
			if err := sleep(ctx, l.Poll); err != nil {
				return nil, id, err
			}
			continue
		}
		failed = 0
		in := instanceOf(st, profile)
		if in != nil && id == "" {
			id = instanceID(in)
		}
		if in != nil && str(in["state"]) == "ready" && instanceID(in) == id {
			return in, id, nil
		}
		if in == nil && !queued(st, profile) {
			if absent++; absent >= 3 {
				return nil, id, fmt.Errorf("%s did not load (no instance and not queued, three times)", profile)
			}
		}
		if time.Now().After(deadline) {
			return nil, id, fmt.Errorf("%s was not ready within %s", profile, l.Wait)
		}
		if err := sleep(ctx, l.Poll); err != nil {
			return nil, id, err
		}
	}
}

// Unload unloads profile's instance id, the one this tool loaded, once no
// request is in flight or waiting and nothing is queued for profile
// (waiting up to Wait). It refuses another instance of profile: one
// loaded again by someone else is not the tool's to stop. An instance
// that is gone already is not an error.
func (l Loader) Unload(ctx context.Context, profile, id string) error {
	deadline := time.Now().Add(l.Wait)
	for {
		st, err := l.C.Status(ctx)
		if err != nil {
			return err
		}
		in := instanceOf(st, profile)
		if in == nil {
			return nil
		}
		if got := instanceID(in); got != id {
			return fmt.Errorf("refused: the loaded %s is %s, not %s, the instance this tool loaded: it is not the tool's to unload", profile, got, id)
		}
		fl, _ := num(in["in_flight"])
		wt, _ := num(in["waiters"])
		if fl == 0 && wt == 0 && !queued(st, profile) {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("refused: %s has %d request(s) in flight, %d waiting, queued %v: left loaded", profile, fl, wt, queued(st, profile))
		}
		if err := sleep(ctx, l.Poll); err != nil {
			return err
		}
	}
	if err := l.C.Do(ctx, "POST", "/api/unload", nil, nil, map[string]any{"model": profile}, nil); err != nil {
		return fmt.Errorf("unload %s: %w", profile, err)
	}
	deadline = time.Now().Add(l.Wait)
	for {
		st, err := l.C.Status(ctx)
		if err != nil {
			return err
		}
		if instanceOf(st, profile) == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s was still loaded %s after the unload", profile, l.Wait)
		}
		if err := sleep(ctx, l.Poll); err != nil {
			return err
		}
	}
}

// LoadMarker is what twin load writes and twin unload reads: the
// instance the tool loaded.
type LoadMarker struct {
	Format   string `json:"format"`
	Profile  string `json:"profile"`
	Instance string `json:"instance"` // instanceID
	API      string `json:"api"`
	LoadedAt string `json:"loaded_at"`
}

const loadMarkerFormat = "twin-load/1"

func queued(st map[string]any, profile string) bool {
	for _, q := range list(st["queue"]) {
		if str(obj(q)["profile"]) == profile {
			return true
		}
	}
	return false
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// at is s[i], "(none)" past its end.
func at(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return "(none)"
}
