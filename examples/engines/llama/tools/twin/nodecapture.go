package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"
)

// A node capture is what capture-proc.sh printed on a node while a
// profile was loaded: every role's argv, environment and program and
// library hashes, read from /proc. It closes the API's gap (gapEnv,
// gapWorkers): `twin capture --from-node-file` turns one file per node
// into a capture, and compare then covers all of it.

const nodeCaptureFormat = "twin-node-capture/1"

// NodeDoc is capture-proc.sh's document.
type NodeDoc struct {
	Format     string     `json:"format"`
	Label      string     `json:"label"`
	SaltID     string     `json:"salt_id"` // which salt the hmac: values are under
	CapturedAt string     `json:"captured_at"`
	Processes  []NodeProc `json:"processes"`
}

// NodeProc is one process of a NodeDoc. Strings are bytes (one character
// per byte, capture-proc.sh's header).
type NodeProc struct {
	PID       int       `json:"pid"`
	Exe       string    `json:"exe"`
	ExeSHA256 *string   `json:"exe_sha256"`
	ExeError  string    `json:"exe_error,omitempty"`
	Argv      []string  `json:"argv"`
	Env       []string  `json:"env"` // nil: not readable
	EnvError  string    `json:"env_error,omitempty"`
	Libs      []NodeLib `json:"libs"` // nil: maps not readable
	// Files are the model files (*.gguf) the process maps, with their
	// sizes: their identity, where the argv gives only a path.
	Files     []NodeFile `json:"files"`
	MapsError string     `json:"maps_error,omitempty"`
}

// NodeFile is one mapped model file.
type NodeFile struct {
	Path string `json:"path"`
	Size *int64 `json:"size"` // nil: not read
}

// NodeLib is one mapped shared library file.
type NodeLib struct {
	Path    string  `json:"path"`
	SHA256  *string `json:"sha256"`
	Deleted bool    `json:"deleted,omitempty"`
	Error   string  `json:"error,omitempty"`
}

// CaptureFile is a model file a captured role maps: its full path (never
// normalized) and size (-1 when not read).
type CaptureFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// CaptureLib is one library of a captured role: its path with the
// program's folder normalized, and its sha256 ("" when not read).
type CaptureLib struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// roleOfProgram names a llama process's role.
func roleOfProgram(program string) string {
	switch program {
	case "llama-server":
		return "host"
	case "rpc-server":
		return "worker"
	}
	return program
}

func readNodeDoc(file string) (*NodeDoc, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var d NodeDoc
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("%s: %v", file, err)
	}
	if d.Format != nodeCaptureFormat {
		return nil, fmt.Errorf("%s: not a capture-proc.sh document (format %q)", file, d.Format)
	}
	if d.Label == "" {
		return nil, fmt.Errorf("%s: no label: run capture-proc.sh with -l <the scheduler's node id>", file)
	}
	if d.SaltID == "" {
		return nil, fmt.Errorf("%s: no salt_id: made by an older capture-proc.sh, whose hashes were unsalted; capture again with -s <the batch's salt>", file)
	}
	if len(d.Processes) == 0 {
		return nil, fmt.Errorf("%s: no process captured", file)
	}
	return &d, nil
}

// bytesOf turns a capture-proc.sh string (a character per byte) back
// into its bytes.
func bytesOf(s string) (string, error) {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xff {
			return "", fmt.Errorf("character %U is not a byte", r)
		}
		b = append(b, byte(r))
	}
	return string(b), nil
}

func bytesOfAll(ss []string) ([]string, error) {
	out := make([]string, len(ss))
	for i, s := range ss {
		var err error
		if out[i], err = bytesOf(s); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// captureFromNodes builds profile's capture from one capture-proc.sh file
// per node, roles sorted by node, role and program.
func captureFromNodes(profile string, files []string, now time.Time) (*Capture, error) {
	c := &Capture{Format: captureFormat, Profile: profile, Kind: "node", Source: "node", CapturedAt: now.UTC().Format(time.RFC3339), NotExposed: []string{}}
	seen := map[string]bool{}
	for _, f := range files {
		d, err := readNodeDoc(f)
		if err != nil {
			return nil, err
		}
		if c.SaltID == "" {
			c.SaltID = d.SaltID
		} else if d.SaltID != c.SaltID {
			return nil, fmt.Errorf("%s: salt %s, the other node files %s: give every node capture of a batch the same salt file", f, d.SaltID, c.SaltID)
		}
		for _, p := range d.Processes {
			r, err := nodeRole(d.Label, p)
			if err != nil {
				return nil, fmt.Errorf("%s: process %d: %v", f, p.PID, err)
			}
			key := r.Node + " " + r.Program
			if seen[key] {
				return nil, fmt.Errorf("%s: two %s processes on %s: capture only the profile's own processes (give their pids)", f, r.Program, r.Node)
			}
			seen[key] = true
			c.Roles = append(c.Roles, r)
		}
	}
	slices.SortFunc(c.Roles, func(a, b CaptureRole) int {
		return strings.Compare(a.Node+"\x00"+a.Role+"\x00"+a.Program, b.Node+"\x00"+b.Role+"\x00"+b.Program)
	})
	return c, nil
}

func nodeRole(node string, p NodeProc) (CaptureRole, error) {
	argv, err := bytesOfAll(p.Argv)
	if err != nil {
		return CaptureRole{}, err
	}
	exe, err := bytesOf(p.Exe)
	if err != nil {
		return CaptureRole{}, err
	}
	if len(argv) == 0 {
		return CaptureRole{}, fmt.Errorf("no argv")
	}
	if exe == "" {
		exe = argv[0]
	}
	r := CaptureRole{Node: node, Program: path.Base(exe)}
	r.Role = roleOfProgram(r.Program)
	if d := path.Dir(exe); d != "." {
		r.Folder = d
	}
	r.Argv, r.Removed = normalize(argv[1:], r.Folder)
	if p.Env != nil {
		env, err := bytesOfAll(p.Env)
		if err != nil {
			return CaptureRole{}, err
		}
		r.Env = map[string]string{}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			if _, dup := r.Env[k]; dup {
				return CaptureRole{}, fmt.Errorf("the environment names %s twice", k)
			}
			r.Env[k] = normalizeValue(v, r.Folder, r.Removed["keyfile"])
		}
	} else {
		r.Notes = append(r.Notes, "environment not read: "+p.EnvError)
	}
	if p.ExeSHA256 != nil {
		r.ExeSHA256 = *p.ExeSHA256
	} else {
		r.Notes = append(r.Notes, "program not hashed: "+p.ExeError)
	}
	if p.MapsError != "" {
		// neither libraries nor model files are known: an empty list would
		// compare equal to another empty list
		r.MapsError = p.MapsError
		r.Notes = append(r.Notes, "libraries and model files not read: "+p.MapsError)
		return r, nil
	}
	for _, l := range p.Libs {
		lp, err := bytesOf(l.Path)
		if err != nil {
			return CaptureRole{}, err
		}
		cl := CaptureLib{Path: normalizeLibPath(lp, r.Folder)}
		switch {
		case l.SHA256 != nil:
			cl.SHA256 = *l.SHA256
		case l.Deleted:
			r.Notes = append(r.Notes, "library deleted on disk, not hashed: "+lp)
		default:
			r.Notes = append(r.Notes, "library not hashed: "+lp)
		}
		r.Libs = append(r.Libs, cl)
	}
	slices.SortFunc(r.Libs, func(a, b CaptureLib) int { return strings.Compare(a.Path, b.Path) })
	r.Files = []CaptureFile{}
	for _, f := range p.Files {
		fp, err := bytesOf(f.Path)
		if err != nil {
			return CaptureRole{}, err
		}
		cf := CaptureFile{Path: fp, Size: -1}
		if f.Size != nil {
			cf.Size = *f.Size
		} else {
			r.Notes = append(r.Notes, "model file size not read: "+fp)
		}
		r.Files = append(r.Files, cf)
	}
	slices.SortFunc(r.Files, func(a, b CaptureFile) int { return strings.Compare(a.Path, b.Path) })
	return r, nil
}

// normalizeLibPath replaces the program folder at the start of a mapped
// library's path: the folder is the one prefix that differs by design
// between the release programs and an engine set, and a library carries
// its sha256, so what follows the prefix and the file's content are still
// compared exactly.
func normalizeLibPath(p, folder string) string {
	if folder == "" || folder == "/" {
		return p
	}
	if rest, ok := strings.CutPrefix(p, folder+"/"); ok {
		return normFolder + "/" + rest
	}
	return p
}

// normalizeValue replaces, in an argument or an environment value, the
// key-file path, and the program folder where it stands as a whole value
// or list element (after the start, ":", "=" or ",", before the end, ":"
// or ","), as in LD_LIBRARY_PATH. A path under the folder is not
// replaced: a model or any other file there compares by its full path, so
// two different files never compare equal.
func normalizeValue(s, folder, keyfile string) string {
	if keyfile != "" {
		s = strings.ReplaceAll(s, keyfile, normKeyFile)
	}
	if folder == "" || folder == "/" {
		return s
	}
	var b strings.Builder
	for {
		i := strings.Index(s, folder)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		end := i + len(folder)
		whole := (i == 0 || s[i-1] == ':' || s[i-1] == '=' || s[i-1] == ',') &&
			(end == len(s) || s[end] == ':' || s[end] == ',')
		b.WriteString(s[:i])
		if whole {
			b.WriteString(normFolder)
		} else {
			b.WriteString(folder)
		}
		s = s[end:]
	}
}

// localNodeID is the scheduler's own machine in a status document (the
// view's node marked local), "" when it has none.
func localNodeID(st map[string]any) string {
	for _, n := range list(obj(st["view"])["nodes"]) {
		if obj(n)["local"] == true {
			return str(obj(n)["id"])
		}
	}
	return ""
}

// crossCheck holds a node capture against the loaded instance's status:
// the instance must run the profile's current body (not stale), the nodes
// must be the instance's, each node's processes the roles the status
// reports there, and the host's argv the command the status reports. An
// instance hosted on the scheduler's machine (host: server) lists only
// its workers: its host's node file comes from that machine, labelled
// with its node id (local), as a script twin's local role is. With the
// instance not loaded it says so in a note.
func crossCheck(c *Capture, in map[string]any, local string) error {
	if in == nil {
		c.Notes = append(c.Notes, "not checked against the status: the profile was not loaded when the files were read in")
		return nil
	}
	if err := notStale(c.Profile, in); err != nil {
		return err
	}
	want := instanceNodes(in)
	if str(in["host"]) == "server" && str(in["host_node"]) == "" {
		if local == "" {
			return fmt.Errorf("refused: %s runs llama-server on the scheduler's machine, and the status names no local node to hold its node file against", str(in["profile"]))
		}
		if !slices.Contains(want, local) {
			want = append(want, local)
		}
	}
	var got []string
	for _, r := range c.Roles {
		if !slices.Contains(got, r.Node) {
			got = append(got, r.Node)
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		return fmt.Errorf("refused: the node files cover %s, the instance runs on %s", strings.Join(got, ", "), strings.Join(want, ", "))
	}
	wantRoles, gotRoles := rolesOf(in, local), map[string][]string{}
	for _, r := range c.Roles {
		gotRoles[r.Node] = append(gotRoles[r.Node], r.Program)
	}
	for _, n := range want {
		slices.Sort(gotRoles[n])
		if !slices.Equal(gotRoles[n], wantRoles[n]) {
			return fmt.Errorf("refused: on %s the node files hold %v, the instance runs %v there: capture exactly the instance's processes", n, gotRoles[n], wantRoles[n])
		}
	}
	argv, err := splitCommand(str(in["cmd"]))
	if err != nil || len(argv) == 0 {
		c.Notes = append(c.Notes, "the status has no command line to check the host against")
		return nil
	}
	folder := path.Dir(argv[0])
	if folder == "." {
		folder = ""
	}
	sa, _ := normalize(argv[1:], folder)
	shown := redactArgv(sa) // an error never echoes a secret from the status
	for _, r := range c.Roles {
		if r.Role != "host" {
			continue
		}
		// a value capture-proc.sh hid as an HMAC (the status shows an
		// --api-key value as {key}, other secrets in clear) matches
		// whatever the status has there after the same kept prefix
		same := func(x, y string) bool {
			if x == y || x == viaJSON(y) {
				return true
			}
			kept, _, hidden := strings.Cut(y, hmacPrefix)
			return hidden && strings.HasPrefix(x, kept)
		}
		for j := 0; j < max(len(sa), len(r.Argv)); j++ {
			if x, y := at(sa, j), at(r.Argv, j); !same(x, y) {
				return fmt.Errorf("refused: the host process in the node file of %s is not the instance's: argv[%d] is %q there and %q in the status command", r.Node, j+1, y, at(shown, j))
			}
		}
		c.Notes = append(c.Notes, "host argv checked against the status command")
		c.Checked = true
		return nil
	}
	return fmt.Errorf("refused: no llama-server process in the node files")
}

// rolesOf is the programs the instance runs per node, sorted: a script
// instance's roles (their program's name, else llama-server for the
// serving role and rpc-server for the others), else llama-server on the
// host node (the scheduler's machine, local, for host: server) and an
// rpc-server on every other node it is placed on.
func rolesOf(in map[string]any, local string) map[string][]string {
	out := map[string][]string{}
	if roles := list(obj(in["script"])["roles"]); len(roles) > 0 {
		for _, r := range roles {
			ro := obj(r)
			prog := path.Base(str(ro["program"]))
			if str(ro["program"]) == "" {
				prog = map[bool]string{true: "llama-server", false: "rpc-server"}[ro["serves"] == true]
			}
			out[str(ro["node"])] = append(out[str(ro["node"])], prog)
		}
	} else {
		host := str(in["host_node"])
		if host == "" && str(in["host"]) == "server" {
			host = local
		}
		if host != "" {
			out[host] = append(out[host], "llama-server")
		}
		for _, n := range list(in["nodes"]) {
			if id := str(obj(n)["id"]); id != "" && id != host {
				out[id] = append(out[id], "rpc-server")
			}
		}
	}
	for k := range out {
		slices.Sort(out[k])
	}
	return out
}

// viaJSON is s as it comes out of a JSON document (the status): bytes
// that are not UTF-8 replaced as encoding/json replaces them.
func viaJSON(s string) string {
	b, _ := json.Marshal(s)
	var out string
	_ = json.Unmarshal(b, &out)
	return out
}
