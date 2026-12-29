package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"

	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/access"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/audit"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/core"
	"github.com/Jtonna/mixed-hardware-ai-datacenter/internal/enginestore"
)

// One engine build (docs/engine-packages.md#engine-builds-api):
//
//	GET   /api/engines/{engine}/{build}   its platforms and files, digests, labels, active or not, the profiles that pin it
//	PATCH /api/engines/{engine}/{build}   {"tags": [...], "add": [...], "remove": [...], "note": "..."} changes its labels
//
// Labels (tags and a note) are for people. Nothing resolves a build from a
// tag: a profile's pin, a script's engine() and every plan name an exact
// build (enginestore.Labels). A label change is audited and works with
// engine_import off, as activation does: it changes nothing that runs.

func init() {
	routeScopes["GET /api/engines/{engine}/{build}"] = access.Observe
	routeScopes["PATCH /api/engines/{engine}/{build}"] = access.Settings
}

func (s *Server) engineBuildRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/engines/{engine}/{build}", s.handleEngineBuild)
	m.HandleFunc("PATCH /api/engines/{engine}/{build}", s.handleEngineLabels)
}

// engineLabeler is the part of the store (enginestore.Dir) that keeps labels.
type engineLabeler interface {
	Labels(ref enginestore.Ref) enginestore.Labels
	EditLabels(ref enginestore.Ref, e enginestore.LabelEdit) (before, after enginestore.Labels, err error)
}

// engineLabels are ref's labels; none for a store that keeps none.
func (s *Server) engineLabels(ref enginestore.Ref) enginestore.Labels {
	if l, ok := s.opts.Engines.(engineLabeler); ok {
		return l.Labels(ref)
	}
	return enginestore.Labels{Tags: []string{}}
}

// buildDigests are p's digests: the store's, computed when it listed the
// build (enginestore.Dir), or computed now for a store that keeps none.
func (s *Server) buildDigests(p enginestore.Package) enginestore.Digests {
	if c, ok := s.opts.Engines.(interface {
		Digests(enginestore.Ref) (enginestore.Digests, bool)
	}); ok {
		if dg, ok := c.Digests(p.Ref); ok {
			return dg
		}
	}
	return enginestore.DigestsOf(p)
}

// engineDigest is ref's content digest, "" for a build the store does not list.
func (s *Server) engineDigest(ref enginestore.Ref) string {
	p, ok := s.opts.Engines.Get(ref)
	if !ok {
		return ""
	}
	return s.buildDigests(p).Build
}

// engineDigests are the digest fields of an audit entry: the build's and
// each platform's; empty for a build the store does not list.
func (s *Server) engineDigests(ref enginestore.Ref) map[string]any {
	p, ok := s.opts.Engines.Get(ref)
	if !ok {
		return map[string]any{}
	}
	dg := s.buildDigests(p)
	return map[string]any{"digest": dg.Build, "platform_digests": dg.Platforms}
}

type engineFilesView struct {
	Platform string             `json:"platform"`
	Digest   string             `json:"digest"`
	Files    []enginestore.File `json:"files"`
}

type engineLibView struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

type engineBuildDetail struct {
	Engine    string            `json:"engine"`
	Build     string            `json:"build"`
	Runtime   string            `json:"runtime"`
	Active    bool              `json:"active"`
	Image     string            `json:"image,omitempty"`
	Digest    string            `json:"digest"`
	Platforms []engineFilesView `json:"platforms"`
	Tools     []engineFilesView `json:"tools"`
	Lib       []engineLibView   `json:"lib"`
	Tags      []string          `json:"tags"`
	Note      string            `json:"note,omitempty"`
	// PinnedBy are the script profiles whose engines field names this
	// build (as the store's removal counts them: loaded or not).
	PinnedBy []string `json:"pinned_by"`
}

func filesViews(m map[string][]enginestore.File, digests map[string]string) []engineFilesView {
	out := []engineFilesView{}
	for _, plat := range sortedPlatforms(m) {
		files := append([]enginestore.File(nil), m[plat]...)
		sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
		out = append(out, engineFilesView{Platform: plat, Digest: digests[plat], Files: files})
	}
	return out
}

func (s *Server) handleEngineBuild(w http.ResponseWriter, r *http.Request) {
	if !s.enginesOn(w) {
		return
	}
	ref := enginestore.Ref{Engine: r.PathValue("engine"), Build: r.PathValue("build")}
	p, ok := s.opts.Engines.Get(ref)
	if !ok {
		apiErr(w, http.StatusNotFound, "no engine build %s in the store", ref)
		return
	}
	a, _ := s.opts.Engines.Active(ref.Engine)
	labels := s.engineLabels(ref)
	dg := s.buildDigests(p)
	out := engineBuildDetail{Engine: p.Engine, Build: p.Build, Runtime: p.Runtime, Active: a == ref, Image: p.Image,
		Digest: dg.Build, Platforms: filesViews(p.Platforms, dg.Platforms),
		Tools: filesViews(p.Tools, dg.Tools), Lib: []engineLibView{},
		Tags: labels.Tags, Note: labels.Note, PinnedBy: s.profilesPinning(ref)}
	for _, name := range sortedPlatforms(p.Lib) {
		sum := sha256.Sum256(p.Lib[name])
		out.Lib = append(out.Lib, engineLibView{Path: name, SHA256: hex.EncodeToString(sum[:]), Size: len(p.Lib[name])})
	}
	writeJSON(w, http.StatusOK, out)
}

// profilesPinning names the script profiles whose engines field pins ref,
// sorted (the configuration's view, as scheduler.EngineUses reads it).
func (s *Server) profilesPinning(ref enginestore.Ref) []string {
	out := []string{}
	for name, p := range s.conf().Profiles {
		if p != nil && p.Kind == core.KindScript && p.Engines[ref.Engine] == ref.Build {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// labelPatch is the body of PATCH /api/engines/{engine}/{build}.
type labelPatch struct {
	Tags    *[]string `json:"tags"`
	Add     []string  `json:"add"`
	Remove  []string  `json:"remove"`
	Note    *string   `json:"note"`
	Comment string    `json:"comment"`
}

func (s *Server) handleEngineLabels(w http.ResponseWriter, r *http.Request) {
	if !s.enginesOn(w) {
		return
	}
	lab, ok := s.opts.Engines.(engineLabeler)
	if !ok {
		apiErr(w, http.StatusNotImplemented, "this engine store keeps no tags")
		return
	}
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	var body labelPatch
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		apiErr(w, http.StatusBadRequest, `the body must be {"tags": [...], "add": [...], "remove": [...], "note": "..."} (each optional): %v`, err)
		return
	}
	if body.Tags == nil && body.Add == nil && body.Remove == nil && body.Note == nil {
		apiErr(w, http.StatusBadRequest, `nothing to change: give "tags", "add", "remove" or "note"`)
		return
	}
	comment := body.Comment
	if comment == "" {
		comment = audit.FromRequest(r).Comment
	}
	ref := enginestore.Ref{Engine: r.PathValue("engine"), Build: r.PathValue("build")}
	before, after, err := lab.EditLabels(ref, enginestore.LabelEdit{Tags: body.Tags, Add: body.Add, Remove: body.Remove, Note: body.Note})
	switch {
	case errors.Is(err, enginestore.ErrNotFound):
		apiErr(w, http.StatusNotFound, "no engine build %s in the store", ref)
		return
	case errors.Is(err, enginestore.ErrLabel):
		apiErr(w, http.StatusBadRequest, "%v", err)
		return
	case err != nil:
		apiErr(w, http.StatusInternalServerError, "the labels could not be saved: %v", err)
		return
	}
	digest := s.engineDigest(ref)
	changed := !slices.Equal(before.Tags, after.Tags) || before.Note != after.Note
	if changed { // an edit that changes nothing is answered, not audited or announced
		id := s.recordAuditWith(r, comment, audit.ActionUpdate, SectionEngines, "engine:"+ref.String(),
			map[string]any{"tags": before.Tags, "note": before.Note}, map[string]any{"tags": after.Tags, "note": after.Note, "digest": digest})
		s.announce(r, SectionEngines, ref.Engine, id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"engine": ref.Engine, "build": ref.Build, "tags": after.Tags, "note": after.Note, "digest": digest, "changed": changed})
}
