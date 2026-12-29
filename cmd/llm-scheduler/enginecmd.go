package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// `llm-scheduler engine ...` (docs/engine-packages.md): make engine
// packages on any machine and manage a running scheduler's engine store
// through its API. Nothing here writes into a scheduler's data folder:
// import, list, show, tag, activate, rm and rescan are HTTP calls.
//
//	engine manifest <dir> [--engine E --build B] [--exec PATTERN]... [--follow-links] [--image REF]
//	engine pack <dir> -o <archive.tar.gz|.tgz|.tar> [--manifest ...] [--follow-links]
//	engine import <archive> [--merge] [--comment TEXT]
//	engine list [--tag T] [--json]
//	engine show <engine>/<build> [--json]
//	engine tag <engine>/<build> [+TAG]... [-TAG]... [--note TEXT | --clear-note] [--comment TEXT]
//	engine activate <engine> <build> [--comment TEXT]
//	engine rm <engine> <build>
//	engine rescan
//
// The API commands take --url (default $LLM_SCHEDULER_URL, else
// http://127.0.0.1:8080) and --key (default $LLM_SCHEDULER_KEY; only needed
// where access keys are in use).

const (
	envSchedURL = "LLM_SCHEDULER_URL"
	envSchedKey = "LLM_SCHEDULER_KEY"
)

func engineUsage(w io.Writer) {
	fmt.Fprint(w, `usage: llm-scheduler engine <command> [arguments]

Make packages (on any machine):
  manifest <dir>              write <dir>/engine.json from the files in <dir>
  pack <dir> -o <archive>     write a package archive (.tar.gz, .tgz or .tar)

Manage a running scheduler's store (through its API):
  import <archive>            import a package archive (--merge adds platforms to an existing build)
  list                        list engines, builds (digest, tags) and problems (--tag T: only builds tagged T)
  show <engine>/<build>       one build: platforms and files with sha256, digests, tags, note, the profiles that pin it
  tag <engine>/<build> +T -T  add (+) and remove (-) tags, set the note (--note); tags are labels, never resolved to builds
  activate <engine> <build>   make a build the engine's active build
  rm <engine> <build>         remove a build (not the active one, not one in use or held by a node)
  rescan                      read the store's folder again

Pin a package (offline, from your own package, no scheduler):
  entry <package>             print the LLM_SCHEDULER_LOCAL_ENGINES entry that pins the package (a folder or an archive)

Run "llm-scheduler engine <command> -h" for a command's flags.
`)
}

func engineCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		engineUsage(stderr)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	cmds := map[string]func([]string, io.Writer, io.Writer) int{
		"show": engineShowCmd, "tag": engineTagCmd, // one build (enginetag.go)
		"manifest": engineManifestCmd, "pack": enginePackCmd, "import": engineImportCmd,
		"list": engineListCmd, "activate": engineActivateCmd, "rm": engineRmCmd, "rescan": engineRescanCmd,
		"entry": engineEntryCmd,
	}
	f, ok := cmds[args[0]]
	if !ok {
		fmt.Fprintf(stderr, "unknown engine command %q\n\n", args[0])
		engineUsage(stderr)
		return 2
	}
	return f(args[1:], stdout, stderr)
}

// parseAll parses flags placed before, between and after the positional
// arguments, and returns the positional ones.
func parseAll(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// manifestFlags are the choices of engine manifest (and pack --manifest).
type manifestFlags struct {
	o    enginestore.ManifestOptions
	exec multiFlag
}

func (m *manifestFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&m.o.Engine, "engine", "", "engine name (default: from the folder's engine.json)")
	fs.StringVar(&m.o.Build, "build", "", "build name (default: from the folder's engine.json)")
	fs.StringVar(&m.o.Image, "image", "", "runtime container: the image as name@sha256:<digest> (the folder then holds no platform programs)")
	fs.Var(&m.exec, "exec", "a file pattern listed with mode 0755 (path in its platform folder or base name, e.g. sd-server or '*.so*'); repeat for more")
	fs.BoolVar(&m.o.FollowLinks, "follow-links", false, "list a symbolic link as a copy of its target (the store holds regular files only)")
}

func (m *manifestFlags) options() enginestore.ManifestOptions {
	o := m.o
	o.Exec = append([]string(nil), m.exec...)
	return o
}

func writeManifest(dir string, o enginestore.ManifestOptions, stdout io.Writer) error {
	b, err := enginestore.GenerateManifest(dir, o)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, enginestore.ManifestName), b); err != nil {
		return err
	}
	var m struct {
		Engine, Build, Runtime string
		Platforms              map[string]struct{ Files []any }
		Tools                  map[string]struct{ Files []any }
		Lib                    []any
	}
	json.Unmarshal(b, &m)
	var parts []string
	for _, k := range sortedKeysOf(m.Platforms) {
		parts = append(parts, fmt.Sprintf("%s (%d files)", k, len(m.Platforms[k].Files)))
	}
	for _, k := range sortedKeysOf(m.Tools) {
		parts = append(parts, fmt.Sprintf("tools/%s (%d files)", k, len(m.Tools[k].Files)))
	}
	if len(m.Lib) > 0 {
		parts = append(parts, fmt.Sprintf("lib (%d files)", len(m.Lib)))
	}
	fmt.Fprintf(stdout, "wrote %s: %s/%s, runtime %s: %s\n", filepath.Join(dir, enginestore.ManifestName), m.Engine, m.Build, m.Runtime, strings.Join(parts, ", "))
	return nil
}

func sortedKeysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func writeFileAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".engine-*.tmp")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

func engineManifestCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("engine manifest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var mf manifestFlags
	mf.bind(fs)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: llm-scheduler engine manifest <dir> [--engine E --build B] [--exec PATTERN]... [--follow-links] [--image REF]")
		fmt.Fprintln(stderr, "Writes <dir>/engine.json listing every file under <dir>/<platform>/, <dir>/tools/<platform>/ and <dir>/lib/ with its sha256, size and mode.")
		fmt.Fprintln(stderr, "Names and modes already in <dir>/engine.json are kept unless a flag says otherwise.")
		fs.PrintDefaults()
	}
	pos, err := parseAll(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pos) != 1 {
		fs.Usage()
		return 2
	}
	if err := writeManifest(pos[0], mf.options(), stdout); err != nil {
		fmt.Fprintln(stderr, "engine manifest:", err)
		return 1
	}
	return 0
}

func flagExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

func enginePackCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("engine pack", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("o", "", "the archive to write: .tar.gz or .tgz (gzip) or .tar")
	refresh := fs.Bool("manifest", false, "write engine.json from the folder's files first (as engine manifest, with the flags below)")
	var mf manifestFlags
	mf.bind(fs)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: llm-scheduler engine pack <dir> -o <archive> [--manifest [--engine E --build B --exec PATTERN...]] [--follow-links]")
		fmt.Fprintln(stderr, "Writes engine.json and every file it lists, each checked against its listed size and sha256; an unlisted or changed file is an error.")
		fs.PrintDefaults()
	}
	pos, err := parseAll(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pos) != 1 || *out == "" {
		fs.Usage()
		return 2
	}
	gz := false
	switch low := strings.ToLower(*out); {
	case strings.HasSuffix(low, ".tar.gz"), strings.HasSuffix(low, ".tgz"):
		gz = true
	case strings.HasSuffix(low, ".tar"):
	default:
		fmt.Fprintln(stderr, "engine pack: -o must end in .tar.gz, .tgz or .tar")
		return 2
	}
	dir := pos[0]
	if *refresh {
		if err := writeManifest(dir, mf.options(), stdout); err != nil {
			fmt.Fprintln(stderr, "engine pack:", err)
			return 1
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(*out), ".pack-*.tmp")
	if err != nil {
		fmt.Fprintln(stderr, "engine pack:", err)
		return 1
	}
	res, err := enginestore.Pack(dir, tmp, enginestore.PackOptions{Gzip: gz, FollowLinks: mf.o.FollowLinks})
	cerr := tmp.Close()
	if err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), *out)
	}
	if err != nil {
		os.Remove(tmp.Name())
		fmt.Fprintln(stderr, "engine pack:", err)
		return 1
	}
	st, _ := os.Stat(*out)
	sum, _ := fileSHA(*out)
	fmt.Fprintf(stdout, "wrote %s: %s, %d files, %s of files, archive %d bytes, sha256 %s\n", *out, res.Ref, res.Files, mib(res.Bytes), st.Size(), sum)
	return 0
}

func mib(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }

func fileSHA(path string) (string, error) {
	b, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer b.Close()
	h := sha256.New()
	if _, err := io.Copy(h, b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// apiFlags are --url and --key.
type apiFlags struct{ url, key string }

func (a *apiFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&a.url, "url", "", "the scheduler's address (default $"+envSchedURL+", else http://127.0.0.1:8080)")
	fs.StringVar(&a.key, "key", "", "an access key with the settings permission (default $"+envSchedKey+"; not needed without access keys)")
}

func (a *apiFlags) base() string {
	u := a.url
	if u == "" {
		u = os.Getenv(envSchedURL)
	}
	if u == "" {
		u = "http://127.0.0.1:8080"
	}
	if !strings.Contains(u, "://") {
		u = "http://" + u
	}
	return strings.TrimRight(u, "/")
}

// call sends one request and returns the status and body. timeout 0: none.
func (a *apiFlags) call(method, path string, body io.Reader, size int64, ctype string, timeout time.Duration) (int, []byte, error) {
	req, err := http.NewRequest(method, a.base()+path, body)
	if err != nil {
		return 0, nil, err
	}
	if size >= 0 && body != nil {
		req.ContentLength = size
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	req.Header.Set("User-Agent", "llm-scheduler-engine/"+version)
	key := a.key
	if key == "" {
		key = os.Getenv(envSchedKey)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	return resp.StatusCode, b, err
}

// apiMessage is the error message of an API answer, or its body.
func apiMessage(b []byte) string {
	var m struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Uses []string `json:"uses"`
	}
	if json.Unmarshal(b, &m) == nil && m.Error.Message != "" {
		msg := m.Error.Message
		for _, u := range m.Uses {
			msg += "\n  in use by " + u
		}
		return msg
	}
	return strings.TrimSpace(string(b))
}

func apiFail(stderr io.Writer, what string, st int, b []byte, err error) int {
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", what, err)
	} else {
		fmt.Fprintf(stderr, "%s: HTTP %d: %s\n", what, st, apiMessage(b))
	}
	return 1
}

func engineImportCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("engine import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var af apiFlags
	af.bind(fs)
	merge := fs.Bool("merge", false, "add the archive's platforms to a build the store already has (nothing it holds may change)")
	comment := fs.String("comment", "", "comment for the audit log")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: llm-scheduler engine import <archive> [--merge] [--comment TEXT] [--url URL] [--key KEY]")
		fmt.Fprintln(stderr, "Sends a package archive (made by engine pack) to POST /api/engines/import. Import never makes a build active: use engine activate.")
		fs.PrintDefaults()
	}
	pos, err := parseAll(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pos) != 1 {
		fs.Usage()
		return 2
	}
	f, err := os.Open(pos[0])
	if err != nil {
		fmt.Fprintln(stderr, "engine import:", err)
		return 1
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fmt.Fprintln(stderr, "engine import:", err)
		return 1
	}
	head := make([]byte, 2)
	io.ReadFull(f, head)
	f.Seek(0, io.SeekStart)
	ctype := "application/x-tar"
	if enginestore.SniffGzip(head) {
		ctype = "application/gzip"
	}
	q := url.Values{}
	if *merge {
		q.Set("merge", "platform")
	}
	if *comment != "" {
		q.Set("comment", *comment)
	}
	path := "/api/engines/import"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	start := time.Now()
	code, b, err := af.call("POST", path, f, st.Size(), ctype, 0)
	if err != nil || (code != 200 && code != 201) {
		return apiFail(stderr, "engine import", code, b, err)
	}
	var r struct {
		Engine, Build    string
		Created          bool
		Unchanged        bool
		Added, Platforms []string
		Files            int
		Bytes            int64
		ArchiveSHA256    string `json:"archive_sha256"`
		Active           string
	}
	json.Unmarshal(b, &r)
	what := "imported"
	switch {
	case r.Unchanged:
		what = "already in the store, unchanged"
	case len(r.Added) > 0:
		what = "added " + strings.Join(r.Added, ", ") + " to"
	}
	fmt.Fprintf(stdout, "%s %s/%s: platforms %s; %d files, %s, archive sha256 %s (%s)\n", what, r.Engine, r.Build,
		strings.Join(r.Platforms, ", "), r.Files, mib(r.Bytes), r.ArchiveSHA256, time.Since(start).Round(time.Millisecond))
	switch {
	case r.Active == "":
		fmt.Fprintf(stdout, "%s has no active build: llm-scheduler engine activate %s %s\n", r.Engine, r.Engine, r.Build)
	case r.Active != r.Build:
		fmt.Fprintf(stdout, "the active build of %s stays %s (llm-scheduler engine activate %s %s to switch)\n", r.Engine, r.Active, r.Engine, r.Build)
	}
	return 0
}

func engineListCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("engine list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var af apiFlags
	af.bind(fs)
	asJSON := fs.Bool("json", false, "print GET /api/engines as it is")
	tag := fs.String("tag", "", "only the builds that carry this tag")
	if _, err := parseAll(fs, args); err != nil {
		return flagExit(err)
	}
	path := "/api/engines"
	if *tag != "" {
		path += "?tag=" + url.QueryEscape(*tag)
	}
	code, b, err := af.call("GET", path, nil, -1, "", 60*time.Second)
	if err != nil || code != 200 {
		return apiFail(stderr, "engine list", code, b, err)
	}
	if *asJSON {
		var out bytes.Buffer
		json.Indent(&out, b, "", "  ")
		fmt.Fprintln(stdout, out.String())
		return 0
	}
	var doc struct {
		Engines []struct {
			Engine, Active string
			Builds         []struct {
				Build, Runtime, Image, Digest string
				Active                        bool
				Platforms, Tools, Tags        []string
				PlatformDigests               map[string]string `json:"platform_digests"`
			}
		}
		Problems     []enginestore.Problem
		EngineImport string `json:"engine_import"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		fmt.Fprintln(stderr, "engine list:", err)
		return 1
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ENGINE\tBUILD\tACTIVE\tDIGEST\tTAGS\tRUNTIME\tPLATFORMS\tTOOLS")
	for _, e := range doc.Engines {
		for _, bd := range e.Builds {
			act := ""
			if bd.Active {
				act = "yes"
			}
			var plats []string
			for _, p := range bd.Platforms {
				plats = append(plats, p+"@"+shortDigest(bd.PlatformDigests[p]))
			}
			if bd.Image != "" {
				plats = []string{bd.Image}
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.Engine, bd.Build, act, shortDigest(bd.Digest), strings.Join(bd.Tags, ","),
				bd.Runtime, strings.Join(plats, ","), strings.Join(bd.Tools, ","))
		}
	}
	tw.Flush()
	for _, p := range doc.Problems {
		fmt.Fprintf(stdout, "problem: %s: %s\n", p.Path, p.Reason)
	}
	if doc.EngineImport == "off" {
		fmt.Fprintln(stdout, "engine_import is off on this scheduler: import, rm and rescan are refused")
	}
	return 0
}

func engineActivateCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("engine activate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var af apiFlags
	af.bind(fs)
	comment := fs.String("comment", "", "comment for the audit log")
	pos, err := parseAll(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pos) != 2 {
		fmt.Fprintln(stderr, "usage: llm-scheduler engine activate <engine> <build> [--comment TEXT] [--url URL] [--key KEY]")
		return 2
	}
	body, _ := json.Marshal(map[string]string{"build": pos[1], "comment": *comment})
	code, b, err := af.call("POST", "/api/engines/"+url.PathEscape(pos[0])+"/active", bytes.NewReader(body), int64(len(body)), "application/json", 60*time.Second)
	if err != nil || code != 200 {
		return apiFail(stderr, "engine activate", code, b, err)
	}
	fmt.Fprintf(stdout, "%s: active build %s\n", pos[0], pos[1])
	return 0
}

func engineRmCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("engine rm", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var af apiFlags
	af.bind(fs)
	pos, err := parseAll(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pos) != 2 {
		fmt.Fprintln(stderr, "usage: llm-scheduler engine rm <engine> <build> [--url URL] [--key KEY]")
		return 2
	}
	code, b, err := af.call("DELETE", "/api/engines/"+url.PathEscape(pos[0])+"/"+url.PathEscape(pos[1]), nil, -1, "", 60*time.Second)
	if err != nil || code != 200 {
		return apiFail(stderr, "engine rm", code, b, err)
	}
	var r struct {
		EngineRemoved bool   `json:"engine_removed"`
		LastBuild     bool   `json:"last_build"`
		Warning       string `json:"warning"` // removed, but something is not as it should be
	}
	json.Unmarshal(b, &r) // an older scheduler answers neither field: the plain line below
	if r.Warning != "" {
		fmt.Fprintf(stderr, "warning: %s\n", r.Warning)
	}
	switch {
	case r.EngineRemoved:
		fmt.Fprintf(stdout, "removed %s/%s, the last build of engine %s: the engine is no longer in the store\n", pos[0], pos[1], pos[0])
		return 0
	case r.LastBuild:
		fmt.Fprintf(stdout, "removed %s/%s, the last listed build of engine %s; folders of the engine that failed their check are still on disk (engine list shows them under problems)\n", pos[0], pos[1], pos[0])
		return 0
	}
	fmt.Fprintf(stdout, "removed %s/%s\n", pos[0], pos[1])
	return 0
}

func engineRescanCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("engine rescan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var af apiFlags
	af.bind(fs)
	if _, err := parseAll(fs, args); err != nil {
		return flagExit(err)
	}
	code, b, err := af.call("POST", "/api/engines/rescan", nil, -1, "", 10*time.Minute)
	if err != nil || code != 200 {
		return apiFail(stderr, "engine rescan", code, b, err)
	}
	var r struct {
		Packages       int
		Added, Removed []string
		Problems       []enginestore.Problem
	}
	json.Unmarshal(b, &r)
	fmt.Fprintf(stdout, "%d packages; added %s; removed %s\n", r.Packages, listOrNone(r.Added), listOrNone(r.Removed))
	for _, p := range r.Problems {
		fmt.Fprintf(stdout, "problem: %s: %s\n", p.Path, p.Reason)
	}
	return 0
}

func listOrNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

// engineEntryCmd prints the allowlist entry (LLM_SCHEDULER_LOCAL_ENGINES)
// that pins a package, computed offline from the operator's own package
// (a folder with engine.json, or an archive from engine pack): never from
// a scheduler's store or API, which keyless writes could have changed
// before the entry is taken. The package is verified as an import would
// verify it, in a temporary folder that is removed after.
func engineEntryCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("engine entry", flag.ContinueOnError)
	fs.SetOutput(stderr)
	plat := fs.String("platform", envOr(scheduler.EnvLocalPlatform, scheduler.DefaultLocalPlatform()), "the scheduler's platform key ("+scheduler.EnvLocalPlatform+"): the package must have files for it")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: llm-scheduler engine entry <package folder or archive> [--platform KEY]")
		fmt.Fprintln(stderr, "  the default KEY is this machine's scheduler-<tools platform>: on another OS than the scheduler's (Windows, macOS) pass --platform")
		fs.PrintDefaults()
	}
	pos, err := parseAll(fs, args)
	if err != nil {
		return flagExit(err)
	}
	if len(pos) != 1 {
		fs.Usage()
		return 2
	}
	tmp, err := os.MkdirTemp("", "potluck-engine-entry-")
	if err != nil {
		fmt.Fprintf(stderr, "engine entry: %v\n", err)
		return 1
	}
	defer os.RemoveAll(tmp)
	st := enginestore.Open(filepath.Join(tmp, "engines"))
	var ref enginestore.Ref
	if fi, err := os.Stat(pos[0]); err == nil && fi.IsDir() {
		ref, err = st.Import(pos[0])
		if err != nil {
			fmt.Fprintf(stderr, "engine entry: %s: %v\n", pos[0], err)
			return 1
		}
	} else {
		f, err := os.Open(pos[0])
		if err != nil {
			fmt.Fprintf(stderr, "engine entry: %v\n", err)
			return 1
		}
		res, err := st.ImportArchive(context.Background(), f, enginestore.ImportOptions{})
		f.Close()
		if err != nil {
			fmt.Fprintf(stderr, "engine entry: %s: %v\n", pos[0], err)
			return 1
		}
		ref = res.Ref
	}
	e, ok := scheduler.LocalEntry(st, ref, *plat)
	if !ok {
		fmt.Fprintf(stderr, "engine entry: %s has no files for the platform %s\n", ref, *plat)
		return 1
	}
	fmt.Fprintln(stdout, e)
	return 0
}
