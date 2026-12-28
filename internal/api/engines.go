package api

import (
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/access"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/audit"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// Engine packages (docs/engine-packages.md). The store itself is
// Options.Engines; nil answers 503 on every route.
//
//	GET  /api/engines[?tag=T]                                      what the store holds and which build is active
//	POST /api/engines/{engine}/active                              {"build": "..."} makes a build active
//	GET  /api/engines/{engine}/{build}                             one build: files, digests, labels, pins (enginebuild.go)
//	PATCH /api/engines/{engine}/{build}                            its tags and note (enginebuild.go)
//	GET  /api/pool/engines/{engine}/{build}/manifest               what an agent needs to fetch a build
//	GET  /api/pool/engines/{engine}/{build}/files/{platform}/{path...}  one verified file

// SectionEngines is the audit section of the engine actions.
const SectionEngines = "engines"

func init() {
	// what a key needs for each route (scopes.go is the table everything else reads)
	routeScopes["GET /api/engines"] = access.Observe
	routeScopes["POST /api/engines/{engine}/active"] = access.Settings
	routeScopes["GET /api/pool/engines/{engine}/{build}/manifest"] = access.Agents
	routeScopes["GET /api/pool/engines/{engine}/{build}/files/{platform}/{path...}"] = access.Agents
}

func (s *Server) engineRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/engines", s.handleEngines)
	m.HandleFunc("POST /api/engines/{engine}/active", s.handleEngineActive)
	m.HandleFunc("GET /api/pool/engines/{engine}/{build}/manifest", s.agentEngineManifest)
	m.HandleFunc("GET /api/pool/engines/{engine}/{build}/files/{platform}/{path...}", s.agentEngineFile)
	s.engineBuildRoutes(m) // one build: read, labels (enginebuild.go)
}

func (s *Server) enginesOn(w http.ResponseWriter) bool {
	if s.opts.Engines == nil {
		apiErr(w, http.StatusServiceUnavailable, "no engine store is configured (LLM_SCHEDULER_ENGINES_DIR)")
		return false
	}
	return true
}

type engineBuildView struct {
	Build     string   `json:"build"`
	Runtime   string   `json:"runtime"`
	Active    bool     `json:"active"`
	Platforms []string `json:"platforms"`
	Image     string   `json:"image,omitempty"`
	Tools     []string `json:"tools,omitempty"`
	Lib       []string `json:"lib,omitempty"`
	// Digest is the build's content digest (enginestore.BuildDigest);
	// PlatformDigests each platform's (enginestore.PlatformDigest).
	Digest          string            `json:"digest"`
	PlatformDigests map[string]string `json:"platform_digests"`
	// Tags and Note are labels for people (enginestore.Labels): nothing
	// resolves a build from them.
	Tags []string `json:"tags"`
	Note string   `json:"note,omitempty"`
}

type engineView struct {
	Engine string            `json:"engine"`
	Active string            `json:"active,omitempty"`
	Builds []engineBuildView `json:"builds"`
}

func sortedPlatforms[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *Server) handleEngines(w http.ResponseWriter, r *http.Request) {
	if !s.enginesOn(w) {
		return
	}
	st := s.opts.Engines
	tag := r.URL.Query().Get("tag")
	if tag != "" && !enginestore.ValidTag(tag) {
		apiErr(w, http.StatusBadRequest, "tag=%q is not a valid tag (1 to 32 of a-z 0-9 . _ -, starting with a letter or digit)", tag)
		return
	}
	engines := []engineView{}
	for _, p := range st.List() { // sorted by engine, then build
		labels := s.engineLabels(p.Ref)
		if tag != "" && !labels.HasTag(tag) {
			continue
		}
		if len(engines) == 0 || engines[len(engines)-1].Engine != p.Engine {
			v := engineView{Engine: p.Engine, Builds: []engineBuildView{}}
			if a, ok := st.Active(p.Engine); ok {
				v.Active = a.Build
			}
			engines = append(engines, v)
		}
		v := &engines[len(engines)-1]
		bv := engineBuildView{Build: p.Build, Runtime: p.Runtime, Active: v.Active == p.Build, Platforms: sortedPlatforms(p.Platforms),
			Image: p.Image, Tools: sortedPlatforms(p.Tools), Digest: enginestore.BuildDigest(p), PlatformDigests: enginestore.PlatformDigests(p),
			Tags: labels.Tags, Note: labels.Note}
		for _, name := range sortedPlatforms(p.Lib) {
			bv.Lib = append(bv.Lib, name)
		}
		v.Builds = append(v.Builds, bv)
	}
	problems := []enginestore.Problem{}
	if pr, ok := st.(interface{ Problems() []enginestore.Problem }); ok {
		problems = append(problems, pr.Problems()...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"engines": engines, "problems": problems, "engine_import": s.engineImportState()})
}

func (s *Server) handleEngineActive(w http.ResponseWriter, r *http.Request) {
	if !s.enginesOn(w) {
		return
	}
	obj, comment, ok := bodyObject(w, r)
	if !ok {
		return
	}
	build, _ := obj["build"].(string)
	if build == "" {
		apiErr(w, http.StatusBadRequest, `the body must be {"build": "<build>"}`)
		return
	}
	if comment == "" {
		comment = audit.FromRequest(r).Comment
	}
	ref := enginestore.Ref{Engine: r.PathValue("engine"), Build: build}
	var before any
	if a, ok := s.opts.Engines.Active(ref.Engine); ok {
		before = map[string]string{"build": a.Build, "digest": s.engineDigest(a)}
	}
	if err := s.opts.Engines.SetActive(ref); err != nil {
		if errors.Is(err, enginestore.ErrNotFound) {
			apiErr(w, http.StatusNotFound, "%v", err)
			return
		}
		apiErr(w, http.StatusInternalServerError, "the active build could not be saved: %v", err)
		return
	}
	id := s.recordAuditWith(r, comment, audit.ActionUpdate, SectionEngines, "engine:"+ref.Engine, before,
		map[string]string{"build": ref.Build, "digest": s.engineDigest(ref)})
	s.announce(r, SectionEngines, ref.Engine, id)
	writeJSON(w, http.StatusOK, map[string]any{"engine": ref.Engine, "active": ref.Build})
}

// agentEngineManifest is what an agent fetches first: the runtime, image and
// the files of its platform folders with their checksums (not the tools or
// the script library, which stay with the scheduler).
func (s *Server) agentEngineManifest(w http.ResponseWriter, r *http.Request) {
	if !s.enginesOn(w) {
		return
	}
	ref := enginestore.Ref{Engine: r.PathValue("engine"), Build: r.PathValue("build")}
	p, ok := s.opts.Engines.Get(ref)
	if !ok {
		apiErr(w, http.StatusNotFound, "no engine build %s", ref)
		return
	}
	platforms := map[string]any{}
	for name, files := range p.Platforms {
		platforms[name] = map[string]any{"files": files}
	}
	out := map[string]any{"schema": 1, "engine": p.Engine, "build": p.Build, "runtime": p.Runtime, "platforms": platforms}
	if p.Image != "" {
		out["image"] = map[string]string{"ref": p.Image}
	}
	writeJSON(w, http.StatusOK, out)
}

// agentEngineFile serves one verified file. The store checks the file against
// its listed size and sha256 as it opens it; a mismatch is a 409, as for programs.
func (s *Server) agentEngineFile(w http.ResponseWriter, r *http.Request) {
	if !s.enginesOn(w) {
		return
	}
	ref := enginestore.Ref{Engine: r.PathValue("engine"), Build: r.PathValue("build")}
	rc, f, err := s.opts.Engines.Open(ref, r.PathValue("platform"), r.PathValue("path"))
	switch {
	case errors.Is(err, enginestore.ErrNotFound), errors.Is(err, enginestore.ErrNoPlatform), errors.Is(err, enginestore.ErrNoFile):
		apiErr(w, http.StatusNotFound, "%v", err)
		return
	case errors.Is(err, enginestore.ErrVerify):
		apiErr(w, http.StatusConflict, "%v; import the build again or restart Potluck to verify it", err)
		return
	case err != nil:
		apiErr(w, http.StatusInternalServerError, "%v", err)
		return
	}
	defer rc.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
	w.Header().Set("X-Checksum-Sha256", f.SHA256)
	io.Copy(w, rc)
}
