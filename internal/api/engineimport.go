package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/access"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/audit"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/diskstat"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// Changing the engine store while Potluck runs (docs/engine-packages.md):
//
//	POST   /api/engines/import[?merge=platform]   body: one package archive (tar or tar.gz)
//	POST   /api/engines/rescan                    read the store's folder again
//	DELETE /api/engines/{engine}/{build}          remove a build that is not active and not in use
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
	Remove(ref enginestore.Ref, inUse func(enginestore.Ref) []string) ([]string, bool, error)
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
	lim := s.opts.EngineImport.Limits.WithDefaults()
	out := map[string]any{"dir": s.opts.System.EnginesDir, "engine_import": s.engineImportState(),
		"limits": map[string]any{"max_bytes": lim.MaxBytes, "max_files": lim.MaxFiles, "max_file_bytes": lim.MaxFileBytes, "max_archive_bytes": lim.ArchiveCap(),
			"min_free_bytes": lim.MinFreeBytes}}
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
	lim := s.opts.EngineImport.Limits.WithDefaults()
	if r.ContentLength > lim.ArchiveCap() {
		apiErr(w, http.StatusRequestEntityTooLarge, "the archive is %d bytes; this scheduler takes at most %d (LLM_SCHEDULER_ENGINE_IMPORT_MAX_BYTES)", r.ContentLength, lim.ArchiveCap())
		return
	}
	comment := r.URL.Query().Get("comment")
	if comment == "" {
		comment = audit.FromRequest(r).Comment
	}
	start := time.Now()
	body := http.MaxBytesReader(w, r.Body, lim.ArchiveCap()+1)
	res, err := mgr.ImportArchive(r.Context(), body, enginestore.ImportOptions{Merge: merge, Limits: lim, FreeBytes: s.storeFree()})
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
		apiErr(w, status, "%v", err)
		return
	}
	after := map[string]any{"engine": res.Engine, "build": res.Build, "platforms": res.Platforms, "tools": res.Tools, "added": res.Added,
		"files": res.Files, "bytes": res.Bytes, "archive_bytes": res.Archive, "archive_sha256": res.SHA256, "manifest_sha256": res.Manifest,
		"merge": merge, "created": res.Created, "unchanged": res.Unchanged}
	id := s.recordAuditWith(r, comment, audit.ActionImport, SectionEngines, "engine:"+res.Ref.String(), nil, after)
	if !res.Unchanged {
		s.announce(r, SectionEngines, res.Engine, id)
	}
	s.log.Info("engine package imported", "engine", res.Engine, "build", res.Build, "created", res.Created, "unchanged", res.Unchanged,
		"added", strings.Join(res.Added, ","), "files", res.Files, "bytes", res.Bytes, "archive_sha256", res.SHA256, "took", time.Since(start).Round(time.Millisecond))
	out := map[string]any{"engine": res.Engine, "build": res.Build, "created": res.Created, "unchanged": res.Unchanged, "added": nonNil(res.Added),
		"platforms": res.Platforms, "tools": nonNil(res.Tools), "files": res.Files, "bytes": res.Bytes, "archive_bytes": res.Archive,
		"archive_sha256": res.SHA256, "manifest_sha256": res.Manifest, "activated": false, "took_ms": time.Since(start).Milliseconds()}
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
	case errors.As(err, &mbe), errors.Is(err, enginestore.ErrTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, enginestore.ErrExists), errors.Is(err, enginestore.ErrBusy), errors.Is(err, enginestore.ErrMergeConflict):
		return http.StatusConflict
	case errors.Is(err, enginestore.ErrNoSpace):
		return http.StatusInsufficientStorage
	case errors.Is(err, enginestore.ErrUnsafeArchive), errors.Is(err, enginestore.ErrInvalid), errors.Is(err, enginestore.ErrVerify):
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
	var before any
	if p, ok := s.opts.Engines.Get(ref); ok {
		before = map[string]any{"runtime": p.Runtime, "platforms": sortedPlatforms(p.Platforms), "tools": sortedPlatforms(p.Tools)}
	}
	uses, droppedActive, err := mgr.Remove(ref, func(ref enginestore.Ref) []string { return s.engineUses(r.Context(), ref) })
	switch {
	case errors.Is(err, enginestore.ErrNotFound):
		apiErr(w, http.StatusNotFound, "no engine build %s in the store", ref)
		return
	case errors.Is(err, enginestore.ErrActive):
		apiErr(w, http.StatusConflict, "%v (POST /api/engines/%s/active)", err, ref.Engine)
		return
	case errors.Is(err, enginestore.ErrInUse):
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"message": err.Error(), "type": "conflict"}, "uses": uses})
		return
	case err != nil:
		apiErr(w, http.StatusInternalServerError, "%v", err)
		return
	}
	after := map[string]any{"removed": true, "dropped_active": droppedActive}
	id := s.recordAuditWith(r, audit.FromRequest(r).Comment, audit.ActionDelete, SectionEngines, "engine:"+ref.String(), before, after)
	s.announce(r, SectionEngines, ref.Engine, id)
	writeJSON(w, http.StatusOK, map[string]any{"engine": ref.Engine, "build": ref.Build, "removed": true, "dropped_active": droppedActive})
}

// engineUses names what uses ref: the scheduler's instances and queued
// plans, then the nodes that hold its engine set or may (EngineHolders;
// pool EngineSetHolders says which count). When the scheduler does not
// answer, the answer is a use: removal fails closed.
func (s *Server) engineUses(ctx context.Context, ref enginestore.Ref) []string {
	out := s.schedulerEngineUses(ctx, ref)
	holders := s.opts.EngineHolders
	if holders == nil && s.opts.Pool != nil {
		holders = s.opts.Pool.EngineSetHolders
	}
	if holders != nil {
		out = append(out, holders(ref.Engine, ref.Build)...)
	}
	return out
}

func (s *Server) schedulerEngineUses(ctx context.Context, ref enginestore.Ref) []string {
	if s.sched == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	all, err := s.sched.EngineUses(ctx)
	if err != nil {
		return []string{fmt.Sprintf("the scheduler did not say whether it is in use (%v); try again", err)}
	}
	var out []string
	for _, u := range all {
		if u.Engine == ref.Engine && u.Build == ref.Build {
			out = append(out, fmt.Sprintf("profile %s (%s)", u.Profile, u.What))
		}
	}
	return out
}
