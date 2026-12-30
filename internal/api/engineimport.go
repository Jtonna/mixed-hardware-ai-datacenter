package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/access"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/audit"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/config"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/diskstat"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/scheduler"
)

// Changing the engine store while Potluck runs (docs/engine-packages.md):
//
//	POST   /api/engines/import[?merge=platform]   body: one package archive (tar or tar.gz)
//	POST   /api/engines/rescan                    read the store's folder again
//	DELETE /api/engines/{engine}/{build}          remove a build nothing uses (the active one only as its engine's last build)
//
// All three need the settings permission (like every other configuration
// write; a request without a key is the default user, as everywhere) and
// answer 403 while the engine_import switch is off. None of them changes
// which build of an engine is active: that stays POST /api/engines/{engine}/active.

// EngineImport is the engine_import switch (LLM_SCHEDULER_ENGINE_IMPORT,
// set on the scheduler's machine, never through the API) and the limits of
// one import. The zero value is on, with the default limits.
type EngineImport struct {
	Off    bool
	Limits enginestore.Limits
	// Timeout bounds a whole upload, IdleTimeout the wait for its next
	// bytes (LLM_SCHEDULER_ENGINE_IMPORT_TIMEOUT, _IDLE_TIMEOUT); zero means
	// the default. A slow or stalled client is cut off with 408 and its
	// staging folder removed.
	Timeout, IdleTimeout time.Duration
}

// Default upload deadlines: 16 GiB at 11 MB/s (the slowest link) takes
// about 26 minutes.
const (
	DefaultEngineImportTimeout = 60 * time.Minute
	DefaultEngineImportIdle    = 2 * time.Minute
	// EngineImportVerifyAllowance is the time past the upload's whole
	// timeout an import may take to verify (hash) what it received: 16 GiB
	// hashes in well under a minute on the store's disk.
	EngineImportVerifyAllowance = 15 * time.Minute
)

// WithDefaults fills the zero deadlines and limits.
func (e EngineImport) WithDefaults() EngineImport {
	if e.Timeout <= 0 {
		e.Timeout = DefaultEngineImportTimeout
	}
	if e.IdleTimeout <= 0 {
		e.IdleTimeout = DefaultEngineImportIdle
	}
	e.Limits = e.Limits.WithDefaults()
	return e
}

// errUploadTimeout: the client did not send the archive in time.
var errUploadTimeout = errors.New("the upload took too long")

// deadlineReader reads the request body under the upload deadlines: before
// a read it moves the connection's read deadline to now+idle, never past
// the end of the whole upload, at most once a second.
type deadlineReader struct {
	r             io.ReadCloser
	rc            *http.ResponseController
	end           time.Time
	idle, timeout time.Duration
	set           time.Time // the deadline last set
	noDeadline    bool      // the connection takes no deadline
}

func (d *deadlineReader) Read(p []byte) (int, error) {
	if !d.noDeadline {
		dl := time.Now().Add(d.idle)
		if dl.After(d.end) {
			dl = d.end
		}
		if !dl.Equal(d.set) && (dl.Sub(d.set) >= min(time.Second, d.idle/4) || dl.Equal(d.end)) {
			if err := d.rc.SetReadDeadline(dl); err != nil {
				d.noDeadline = true
			}
			d.set = dl
		}
	}
	n, err := d.r.Read(p)
	if err != nil && isTimeout(err) {
		if !time.Now().Before(d.end) {
			return n, fmt.Errorf("%w: the whole upload may take %s (LLM_SCHEDULER_ENGINE_IMPORT_TIMEOUT)", errUploadTimeout, d.timeout)
		}
		return n, fmt.Errorf("%w: no bytes for %s (LLM_SCHEDULER_ENGINE_IMPORT_IDLE_TIMEOUT)", errUploadTimeout, d.idle)
	}
	return n, err
}

func (d *deadlineReader) Close() error { return d.r.Close() }

func isTimeout(err error) bool {
	var ne interface{ Timeout() bool }
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.As(err, &ne) && ne.Timeout()
}

func init() {
	routeScopes["POST /api/engines/import"] = access.Settings
	routeScopes["POST /api/engines/rescan"] = access.Settings
	routeScopes["DELETE /api/engines/{engine}/{build}"] = access.Settings
}

func (s *Server) engineWriteRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /api/engines/import", s.handleEngineImport)
	m.HandleFunc("POST /api/engines/rescan", s.handleEngineRescan)
	m.HandleFunc("DELETE /api/engines/{engine}/{build}", s.handleEngineDelete)
}

// engineManager is the part of the store (enginestore.Dir) these routes use.
type engineManager interface {
	ImportArchive(ctx context.Context, r io.Reader, o enginestore.ImportOptions) (enginestore.ImportResult, error)
	Rescan() []enginestore.Problem
	RemoveBuildResult(ref enginestore.Ref, inUse func(ref enginestore.Ref, last bool) []string) (enginestore.RemoveResult, error)
}

func (s *Server) engineImportState() string {
	if s.opts.EngineImport.Off {
		return "off"
	}
	return "on"
}

// engineWritable answers the request (and returns false) unless the store
// can be changed now.
func (s *Server) engineWritable(w http.ResponseWriter) (engineManager, bool) {
	if !s.enginesOn(w) {
		return nil, false
	}
	if s.opts.EngineImport.Off {
		apiErr(w, http.StatusForbidden, "engine_import is off on this scheduler (LLM_SCHEDULER_ENGINE_IMPORT=off): engine packages cannot be imported, rescanned or removed through the API")
		return nil, false
	}
	mgr, ok := s.opts.Engines.(engineManager)
	if !ok {
		apiErr(w, http.StatusNotImplemented, "this engine store cannot be changed while Potluck runs")
		return nil, false
	}
	if s.shutting.Load() {
		apiErr(w, http.StatusServiceUnavailable, "the scheduler is shutting down")
		return nil, false
	}
	return mgr, true
}

// storeFree reads the free space of the engine store's disk (Linux; nil
// elsewhere or for a store without a folder).
func (s *Server) storeFree() func() (uint64, bool) {
	rd, ok := s.opts.Engines.(interface{ Root() string })
	if !ok || rd.Root() == "" {
		return nil
	}
	stat := s.opts.diskStat
	if stat == nil {
		stat = diskstat.Stat
	}
	root := rd.Root()
	return func() (uint64, bool) {
		fs, err := stat(root)
		if err != nil {
			return 0, false
		}
		return fs.Free, true
	}
}

// engineSystem is /api/system's engines object.
func (s *Server) engineSystem() map[string]any {
	set := s.opts.EngineImport.WithDefaults()
	lim := set.Limits
	out := map[string]any{"dir": s.opts.System.EnginesDir, "engine_import": s.engineImportState(),
		"limits": map[string]any{"max_bytes": lim.MaxBytes, "max_files": lim.MaxFiles, "max_file_bytes": lim.MaxFileBytes, "max_archive_bytes": lim.ArchiveCap(),
			"min_free_bytes": lim.MinFreeBytes, "timeout_s": int64(set.Timeout / time.Second), "idle_timeout_s": int64(set.IdleTimeout / time.Second)}}
	if st := s.opts.Engines; st != nil {
		out["packages"] = len(st.List())
		if pr, ok := st.(interface{ Problems() []enginestore.Problem }); ok {
			out["problems"] = len(pr.Problems())
		}
	}
	return out
}

func (s *Server) handleEngineImport(w http.ResponseWriter, r *http.Request) {
	mgr, ok := s.engineWritable(w)
	if !ok {
		return
	}
	merge := false
	switch q := r.URL.Query().Get("merge"); q {
	case "":
	case "platform":
		merge = true
	default:
		apiErr(w, http.StatusBadRequest, "merge=%q: the only merge is merge=platform (add platforms to an existing build)", q)
		return
	}
	set := s.opts.EngineImport.WithDefaults()
	lim := set.Limits
	if r.ContentLength > lim.ArchiveCap() {
		apiErr(w, http.StatusRequestEntityTooLarge, "the archive is %d bytes; this scheduler takes at most %d (LLM_SCHEDULER_ENGINE_IMPORT_MAX_BYTES)", r.ContentLength, lim.ArchiveCap())
		return
	}
	comment := r.URL.Query().Get("comment")
	if comment == "" {
		comment = audit.FromRequest(r).Comment
	}
	start := time.Now()
	dr := &deadlineReader{r: r.Body, rc: http.NewResponseController(w), end: start.Add(set.Timeout), idle: set.IdleTimeout, timeout: set.Timeout}
	defer dr.rc.SetReadDeadline(time.Time{}) // the answer and the next request on the connection
	body := http.MaxBytesReader(w, dr, lim.ArchiveCap()+1)
	// the reads have the upload's deadlines; verifying what was read (every
	// file hashed) has VerifyAllowance more, and stops if the client goes
	ictx, cancel := context.WithDeadline(r.Context(), start.Add(set.Timeout+EngineImportVerifyAllowance))
	defer cancel()
	res, err := mgr.ImportArchive(ictx, body, enginestore.ImportOptions{Merge: merge, Limits: lim, FreeBytes: s.storeFree()})
	if err != nil {
		status := importErrStatus(err)
		who := audit.FromRequest(r)
		s.log.Warn("engine import refused", "actor", who.Actor, "remote", r.RemoteAddr, "engine", res.Engine, "build", res.Build, "merge", merge,
			"archive_bytes", res.Archive, "status", status, "err", err)
		if r.Context().Err() == nil { // a client that went away is not an import attempt worth an entry
			after := map[string]any{"reason": err.Error(), "status": status, "merge": merge, "archive_bytes": res.Archive}
			if res.SHA256 != "" {
				after["archive_sha256"] = res.SHA256
			}
			target := "engine:?"
			if res.Engine != "" {
				target = "engine:" + res.Ref.String()
			}
			s.recordAuditWith(r, comment, audit.ActionImportRefused, SectionEngines, target, nil, after)
		}
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "30")
		}
		apiErr(w, status, "%v", err)
		return
	}
	after := map[string]any{"engine": res.Engine, "build": res.Build, "platforms": res.Platforms, "tools": res.Tools, "added": res.Added,
		"files": res.Files, "bytes": res.Bytes, "archive_bytes": res.Archive, "archive_sha256": res.SHA256, "manifest_sha256": res.Manifest,
		"merge": merge, "created": res.Created, "unchanged": res.Unchanged}
	digests := s.engineDigests(res.Ref)
	maps.Copy(after, digests)
	if res.LabelsCarried != nil {
		after["labels_carried"] = res.LabelsCarried // the merge moved them to the new digest
	}
	id := s.recordAuditWith(r, comment, audit.ActionImport, SectionEngines, "engine:"+res.Ref.String(), nil, after)
	if !res.Unchanged {
		s.announce(r, SectionEngines, res.Engine, id)
	}
	s.log.Info("engine package imported", "engine", res.Engine, "build", res.Build, "created", res.Created, "unchanged", res.Unchanged,
		"added", strings.Join(res.Added, ","), "files", res.Files, "bytes", res.Bytes, "archive_sha256", res.SHA256, "took", time.Since(start).Round(time.Millisecond))
	out := map[string]any{"engine": res.Engine, "build": res.Build, "created": res.Created, "unchanged": res.Unchanged, "added": nonNil(res.Added),
		"platforms": res.Platforms, "tools": nonNil(res.Tools), "files": res.Files, "bytes": res.Bytes, "archive_bytes": res.Archive,
		"archive_sha256": res.SHA256, "manifest_sha256": res.Manifest, "activated": false, "took_ms": time.Since(start).Milliseconds()}
	maps.Copy(out, digests)
	if a, ok := s.opts.Engines.Active(res.Engine); ok {
		out["active"] = a.Build
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	writeJSON(w, status, out)
}

// importErrStatus maps an import error to its HTTP status.
func importErrStatus(err error) int {
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, errUploadTimeout):
		return http.StatusRequestTimeout
	case errors.Is(err, enginestore.ErrImportRunning):
		return http.StatusTooManyRequests
	case errors.As(err, &mbe), errors.Is(err, enginestore.ErrTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, enginestore.ErrExists), errors.Is(err, enginestore.ErrBusy), errors.Is(err, enginestore.ErrMergeConflict), errors.Is(err, enginestore.ErrStoreChanged):
		return http.StatusConflict
	case errors.Is(err, enginestore.ErrNoSpace):
		return http.StatusInsufficientStorage
	case errors.Is(err, enginestore.ErrStream), errors.Is(err, enginestore.ErrUnsafeArchive), errors.Is(err, enginestore.ErrInvalid), errors.Is(err, enginestore.ErrVerify):
		return http.StatusBadRequest
	case errors.Is(err, enginestore.ErrNoRoot):
		return http.StatusServiceUnavailable
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return http.StatusRequestTimeout
	}
	return http.StatusInternalServerError
}

func (s *Server) handleEngineRescan(w http.ResponseWriter, r *http.Request) {
	mgr, ok := s.engineWritable(w)
	if !ok {
		return
	}
	before := map[string]bool{}
	for _, p := range s.opts.Engines.List() {
		before[p.Ref.String()] = true
	}
	problems := mgr.Rescan()
	added, removed := []string{}, []string{}
	now := s.opts.Engines.List()
	for _, p := range now {
		if !before[p.Ref.String()] {
			added = append(added, p.Ref.String())
		}
		delete(before, p.Ref.String())
	}
	for ref := range before {
		removed = append(removed, ref)
	}
	sort.Strings(removed)
	if problems == nil {
		problems = []enginestore.Problem{}
	}
	if len(added)+len(removed) > 0 {
		id := s.recordAuditWith(r, audit.FromRequest(r).Comment, audit.ActionUpdate, SectionEngines, "engines:rescan", nil,
			map[string]any{"added": added, "removed": removed, "problems": len(problems)})
		s.announce(r, SectionEngines, "rescan", id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"packages": len(now), "added": added, "removed": removed, "problems": problems})
}

func (s *Server) handleEngineDelete(w http.ResponseWriter, r *http.Request) {
	mgr, ok := s.engineWritable(w)
	if !ok {
		return
	}
	ref := enginestore.Ref{Engine: r.PathValue("engine"), Build: r.PathValue("build")}
	// The audit's before: the build as the removal finds it, read at the
	// store's first question (under its import lock, so no merge into the
	// build can land between this and the removal).
	var before any
	snapshot := func() {
		if p, ok := s.opts.Engines.Get(ref); ok {
			b := map[string]any{"runtime": p.Runtime, "platforms": sortedPlatforms(p.Platforms), "tools": sortedPlatforms(p.Tools)}
			maps.Copy(b, s.engineDigests(ref))
			if l := s.engineLabels(ref); len(l.Tags) > 0 || l.Note != "" {
				b["tags"], b["note"] = l.Tags, l.Note // the labels go with the build
			}
			before = b
		}
	}
	retry, wasLast := false, false
	var rev int64
	asked := 0
	var detail []engineUse // the answer the removal acted on, as uses_detail
	res, err := mgr.RemoveBuildResult(ref, func(ref enginestore.Ref, last bool) []string {
		asked++
		if asked == 1 {
			snapshot()
		}
		out, passing := s.engineUses(r.Context(), ref)
		retry = passing // the answer the removal acts on
		wasLast = last
		detail = out
		if !last {
			if named := s.scriptsNamingBuild(ref); len(named) > 0 {
				retry = false // a profile does not pass by itself
				detail = append(detail, named...)
			}
			return useMessages(detail)
		}
		// The engine's last build: the engine goes with it. The configuration
		// is the configuration service's COMMITTED one (a write is committed
		// before the scheduler applies it), read at one revision for both
		// answers (before and after the build is unlisted): a write committed
		// in between is a reason to ask again. A write committed after the
		// second answer comes after the removal.
		cfg, now := s.committedConfig()
		if asked == 1 { // the first answer
			rev = now
		}
		if now != rev || cfg.Revision != now {
			retry = len(out) == 0 || passing
			detail = append(detail, engineUse{Kind: useConfigChanged,
				Message: fmt.Sprintf("the configuration changed while the engine's last build was being removed (revision %d, now %d); try again", rev, now)})
			return useMessages(detail)
		}
		cfgUses := lastBuildUses(cfg.Profiles, ref, s.opts.Engines.List())
		if len(cfgUses) > 0 {
			retry = false // a profile or a built-in engine does not pass by itself
		}
		detail = append(detail, cfgUses...)
		return useMessages(detail)
	})
	uses, droppedActive := res.Uses, res.DroppedActive
	// The removal is done but .active.json still names the build (a disk
	// error): the store treats that as no active build and the next write
	// cleans it; the answer, the audit and the log say so.
	var notSaved error
	if errors.Is(err, enginestore.ErrActiveNotSaved) {
		notSaved, err = err, nil
		s.log.Error("engine build removed, but the stored active choice was not written", "engine", ref.Engine, "build", ref.Build, "err", notSaved)
	}
	switch {
	case errors.Is(err, enginestore.ErrNotFound):
		apiErr(w, http.StatusNotFound, "no engine build %s in the store", ref)
		return
	case errors.Is(err, enginestore.ErrActive):
		// every reason in one answer: active first, then the uses
		active := fmt.Sprintf("%v (POST /api/engines/%s/active)", err, ref.Engine)
		msg := active
		if len(uses) > 0 {
			msg += "; it is also in use: " + strings.Join(uses, "; ")
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"message": msg, "type": "conflict"},
			"uses": nonNil(uses), "reasons": append([]string{active}, uses...),
			"uses_detail": append([]engineUse{{Kind: useActive, Message: active}}, detail...)})
		return
	case errors.Is(err, enginestore.ErrStoreChanged):
		apiErr(w, http.StatusConflict, "%v", err)
		return
	case errors.Is(err, enginestore.ErrInUse):
		if retry {
			// Every use passes by itself (a script that has not planned yet,
			// a scheduler that did not answer): worth asking again soon.
			w.Header().Set("Retry-After", engineDeleteRetryAfter)
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"message": err.Error(), "type": "conflict"}, "uses": uses, "reasons": uses,
			"uses_detail": detail})
		return
	case err != nil:
		apiErr(w, http.StatusInternalServerError, "%v", err)
		return
	}
	// The engine's last listed build: the engine is gone from the store
	// unless a folder of it that failed its check is still on disk (listed
	// nowhere, resolved by nothing; engine list shows it under problems).
	// Read by the store under its import lock (RemoveResult), so an import
	// of the engine right after cannot make it false.
	engineRemoved := res.EngineRemoved
	after := map[string]any{"removed": true, "dropped_active": droppedActive}
	if wasLast {
		after["last_build"] = true
	}
	if engineRemoved {
		after["engine_removed"] = true
	}
	answer := map[string]any{"engine": ref.Engine, "build": ref.Build, "removed": true, "dropped_active": droppedActive,
		"last_build": wasLast, "engine_removed": engineRemoved}
	if notSaved != nil {
		warning := fmt.Sprintf("the build is removed, but .active.json could not be written (%v): it still names the removed build; the store treats that as no active build, and the next write of the active choice cleans it", notSaved)
		after["active_not_saved"], answer["warning"] = notSaved.Error(), warning
	}
	id := s.recordAuditWith(r, audit.FromRequest(r).Comment, audit.ActionDelete, SectionEngines, "engine:"+ref.String(), before, after)
	s.announce(r, SectionEngines, ref.Engine, id)
	writeJSON(w, http.StatusOK, answer)
}

// committedConfig is the configuration service's committed configuration
// and revision: a write is committed (both set, under the service's lock)
// before the scheduler applies it, so a write that is committed and not yet
// applied is seen here. The revision is read first: it waits for a commit
// under way, so the configuration read after it is at least that new; a
// configuration whose own revision differs was committed in between. With
// no configuration service (tests), the scheduler's copy.
func (s *Server) committedConfig() (*config.Config, int64) {
	if s.opts.Config == nil {
		c := s.conf()
		return c, c.Revision
	}
	rev := s.opts.Config.Revision()
	return s.opts.Config.Config(), rev
}

// engineDeleteRetryAfter is the Retry-After of a removal refused only for
// a while: a profile script plans in seconds.
const engineDeleteRetryAfter = "5"

// engineUses names what uses ref: the scheduler's instances and queued
// plans, then the nodes that hold its engine set or may (EngineHolders;
// pool EngineSetHolders says which count). When the scheduler does not
// answer, the answer is a use: removal fails closed. passing says every
// use is one that ends by itself (a running script, no answer), so that a
// retry alone can succeed.
func (s *Server) engineUses(ctx context.Context, ref enginestore.Ref) (out []engineUse, passing bool) {
	out, nPassing := s.schedulerEngineUses(ctx, ref)
	holders := s.opts.EngineHolders
	if holders == nil && s.opts.Pool != nil {
		holders = s.opts.Pool.EngineSetHolders
	}
	if holders != nil {
		for _, h := range holders(ref.Engine, ref.Build) {
			out = append(out, engineUse{Kind: useNode, Node: holderNode(h), Message: h})
		}
	}
	// The scheduler machine's allowlist pins the build's content for local
	// roles: while an entry names it, a local launch may start from it at
	// any plan. Set at start, so the first answer holds for the second.
	if s.opts.LocalAllowlist != nil {
		if e, ok := s.opts.LocalAllowlist(ref); ok {
			out = append(out, engineUse{Kind: useLocalAllowlist, Entry: e,
				Message: fmt.Sprintf("the scheduler machine's allowlist (%s) names it: %s; remove that entry and restart the scheduler, then remove the build", scheduler.EnvLocalEngines, e)})
		}
	}
	return out, len(out) > 0 && nPassing == len(out)
}

// schedulerEngineUses names the scheduler's uses of ref; passing is how
// many of them end by themselves.
func (s *Server) schedulerEngineUses(ctx context.Context, ref enginestore.Ref) (out []engineUse, passing int) {
	list := s.opts.SchedulerEngineUses
	if list == nil {
		if s.sched == nil {
			return nil, 0
		}
		list = s.sched.EngineUses
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	all, err := list(ctx)
	if err != nil {
		return []engineUse{{Kind: useSchedulerUnknown, Message: fmt.Sprintf("the scheduler did not say whether it is in use (%v); try again", err)}}, 1
	}
	for _, u := range all {
		switch {
		case u.Unknown:
			passing++
			out = append(out, engineUse{Kind: useScriptRunning, Profile: u.Profile,
				Message: fmt.Sprintf("profile %s (its script is running and may name this build; try again when it has planned)", u.Profile)})
		case u.Engine == ref.Engine && u.Build == ref.Build:
			out = append(out, engineUse{Kind: schedulerUseKind(u.What), Profile: u.Profile, Message: fmt.Sprintf("profile %s (%s)", u.Profile, u.What)})
		}
	}
	return out, passing
}

// schedulerUseKind is the engineUse kind of a scheduler.EngineUse's What.
func schedulerUseKind(what string) string {
	switch {
	case strings.HasPrefix(what, "instance"):
		return useInstance
	case what == "queued plan":
		return useQueuedPlan
	case what == "pinned by its engines field":
		return usePin
	case what == "script running":
		return useScriptRunning
	}
	return useInstance // a use the scheduler names with a new word: still a use of the build
}

// holderNode is the node an EngineHolders line names: "node <name> (...)"
// (pool.EngineSetHolders).
func holderNode(line string) string {
	name, ok := strings.CutPrefix(line, "node ")
	if !ok {
		return ""
	}
	name, _, _ = strings.Cut(name, " (")
	return name
}
