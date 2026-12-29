package enginestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"unicode"
	"unicode/utf8"
)

// Labels are a build's tags and note: names for people ("stable",
// "canary", "old") and one line about the build. They are labels only.
// Nothing in the scheduler resolves a build from a tag: a profile's
// engines pin, engine(<engine>, build=...) and every plan name an exact
// build, so a tag that names a build is not a build name, and moving a
// tag changes nothing that runs. Labels are not part of the content
// digest (BuildDigest).
//
// They live outside the package folders, at <root>/.labels/<engine>/<build>.json,
// beside the verification stamps (stamp.go): a name starting with a dot is
// never an engine, so a scheduler that does not know labels skips the
// folder and reads the store as before. A label file records the
// BuildDigest of the build it was set on, and labels show only on a build
// with that digest: a build listed under the name with other bytes (from
// any scheduler, or a folder put in by hand) starts with none, and the
// stale file is removed. Labels are kept by a rescan and a restart of the
// same bytes, and by a merge this code makes (it rebinds them to the
// merged digest, putMerged); a removal drops them.
type Labels struct {
	Tags []string `json:"tags"`           // sorted, no duplicates; never nil
	Note string   `json:"note,omitempty"` // one line
}

// Label limits.
const (
	MaxTags      = 16
	MaxNoteBytes = 200
)

const (
	labelsDir    = ".labels"
	labelsSchema = 1
)

// ErrLabel is an invalid tag or note, or too many tags.
var ErrLabel = errors.New("invalid label")

var tagRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// ValidTag reports whether s is a valid tag: lower case, 1 to 32 of
// a-z 0-9 . _ - and not starting with . _ or -.
func ValidTag(s string) bool { return tagRe.MatchString(s) }

func checkNote(s string) error {
	if len(s) > MaxNoteBytes {
		return fmt.Errorf("%w: the note is %d bytes, at most %d", ErrLabel, len(s), MaxNoteBytes)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: the note is not UTF-8", ErrLabel)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: the note has a control character (%U); it is one line", ErrLabel, r)
		}
		if invisible(r) {
			return fmt.Errorf("%w: the note has an invisible or direction-changing character (%U)", ErrLabel, r)
		}
	}
	return nil
}

// invisible reports characters a person cannot see, or that change how the
// text around them is shown (a note is printed in terminals and the audit
// log): format characters (bidirectional overrides and isolates, zero
// width spaces and joiners, the byte-order mark), line and paragraph
// separators, private-use characters, and every space but U+0020.
func invisible(r rune) bool {
	return unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Co) || (unicode.Is(unicode.Zs, r) && r != ' ')
}

// LabelEdit is one change of a build's labels. Tags, when set, replaces the
// whole set; then Remove and Add apply (a tag in both ends up present).
// Note, when set, replaces the note ("" clears it).
type LabelEdit struct {
	Tags        *[]string
	Add, Remove []string
	Note        *string
}

// apply returns l with e applied, or ErrLabel.
func (e LabelEdit) apply(l Labels) (Labels, error) {
	tags := slices.Clone(l.Tags)
	if e.Tags != nil {
		tags = slices.Clone(*e.Tags)
	}
	for _, t := range append(append(slices.Clone(tags), e.Add...), e.Remove...) {
		if !ValidTag(t) {
			return l, fmt.Errorf("%w: tag %q: a tag is 1 to 32 of a-z 0-9 . _ - and starts with a letter or digit", ErrLabel, t)
		}
	}
	tags = slices.DeleteFunc(tags, func(t string) bool { return slices.Contains(e.Remove, t) })
	tags = append(tags, e.Add...)
	slices.Sort(tags)
	tags = slices.Compact(tags)
	if len(tags) > MaxTags {
		return l, fmt.Errorf("%w: %d tags, at most %d per build", ErrLabel, len(tags), MaxTags)
	}
	out := Labels{Tags: tags, Note: l.Note}
	if e.Note != nil {
		if err := checkNote(*e.Note); err != nil {
			return l, err
		}
		out.Note = *e.Note
	}
	if out.Tags == nil {
		out.Tags = []string{}
	}
	return out, nil
}

// HasTag reports whether l carries tag.
func (l Labels) HasTag(tag string) bool { return slices.Contains(l.Tags, tag) }

// labelsFile is a label file: the labels and the BuildDigest of the
// build they were set on. Labels are bound to that content: a build listed
// under the name with another digest (removed and imported again, or a
// folder put in by hand and rescanned, by a scheduler that does not know
// labels or by a person) does not get them.
type labelsFile struct {
	Schema int    `json:"schema"`
	Digest string `json:"digest"`
	Labels
}

func (d *Dir) labelsPath(ref Ref) string {
	return filepath.Join(d.root, labelsDir, ref.Engine, ref.Build+".json")
}

// Labels returns the labels of a listed build. A label file that is
// unreadable, invalid, or bound to other content than the build listed
// now gives no labels; one bound to other content is removed, so the
// labels of a build that is gone never come back.
func (d *Dir) Labels(ref Ref) Labels {
	d.labelMu.Lock()
	defer d.labelMu.Unlock()
	return d.labelsLocked(ref)
}

func noLabels() Labels { return Labels{Tags: []string{}} }

func (d *Dir) labelsLocked(ref Ref) Labels {
	_, digest, listed := d.getWithDigest(ref)
	if !listed {
		return noLabels()
	}
	f, ok := d.readLabelsFile(ref)
	if !ok {
		return noLabels()
	}
	if f.Digest != digest {
		d.removeLabelsFile(ref) // set on other bytes under this name
		return noLabels()
	}
	return f.Labels
}

// readLabelsFile reads ref's label file as far as it is valid (a file
// edited by hand into something invalid counts as none).
func (d *Dir) readLabelsFile(ref Ref) (labelsFile, bool) {
	if d.root == "" || !ValidName(ref.Engine) || !ValidName(ref.Build) {
		return labelsFile{}, false
	}
	b, err := readLimited(d.labelsPath(ref), maxManifestBytes)
	if err != nil {
		return labelsFile{}, false
	}
	var f labelsFile
	if json.Unmarshal(b, &f) != nil || f.Schema != labelsSchema || f.Digest == "" {
		return labelsFile{}, false
	}
	l, err := (LabelEdit{Tags: &f.Tags, Note: &f.Note}).apply(noLabels())
	if err != nil {
		return labelsFile{}, false
	}
	f.Labels = l
	return f, true
}

func (d *Dir) writeLabelsFile(ref Ref, l Labels, digest string) error {
	if len(l.Tags) == 0 && l.Note == "" {
		d.removeLabelsFile(ref)
		return nil
	}
	b, err := json.MarshalIndent(labelsFile{Schema: labelsSchema, Digest: digest, Labels: l}, "", " ")
	if err != nil {
		return err
	}
	return writeFileAtomic(d.labelsPath(ref), append(b, '\n'), ".labels-*.tmp")
}

// EditLabels applies e to the labels of a listed build and saves them,
// bound to the build's digest; before and after are the labels either
// side of the change. ErrNotFound for a build the store does not list,
// ErrLabel for an invalid edit (nothing changes).
func (d *Dir) EditLabels(ref Ref, e LabelEdit) (before, after Labels, err error) {
	if d.root == "" {
		return before, after, ErrNoRoot
	}
	d.labelMu.Lock()
	defer d.labelMu.Unlock()
	_, digest, ok := d.getWithDigest(ref)
	if !ok {
		return before, after, fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	before = d.labelsLocked(ref)
	if after, err = e.apply(before); err != nil {
		return before, before, err
	}
	if err := d.writeLabelsFile(ref, after, digest); err != nil {
		return before, before, err
	}
	return before, after, nil
}

// putMerged lists a build a merge made from old, and carries old's labels
// over to it: the merge changed the digest on purpose, so the label file
// is bound to the new one. Under labelMu, so no reader sees the labels
// bound to neither build (it would drop them). It returns the labels
// carried, nil when there were none or the label file could not be
// written (the labels are then dropped at the next read, never kept on
// content they were not set on).
func (d *Dir) putMerged(old, merged Package) *Labels {
	d.labelMu.Lock()
	defer d.labelMu.Unlock()
	var carried *Labels
	_, oldDigest, _ := d.getWithDigest(old.Ref)
	dg := DigestsOf(merged)
	if f, ok := d.readLabelsFile(old.Ref); ok && f.Digest == oldDigest {
		if d.writeLabelsFile(merged.Ref, f.Labels, dg.Build) == nil {
			carried = &f.Labels
		}
	}
	d.putDigests(merged, dg)
	return carried
}

// dropLabels drops ref's labels: a removed build, or a new build under
// the name of one removed earlier. Under labelMu, so an edit that found
// the build listed has saved its file before this removes it.
func (d *Dir) dropLabels(ref Ref) {
	d.labelMu.Lock()
	defer d.labelMu.Unlock()
	d.removeLabelsFile(ref)
}

func (d *Dir) removeLabelsFile(ref Ref) {
	if d.root == "" {
		return
	}
	p := d.labelsPath(ref)
	os.Remove(p)
	os.Remove(filepath.Dir(p)) // the engine's folder, when it is now empty
}

// writeFileAtomic writes b to path through a temporary file in the same
// folder and one rename, so a reader sees the old or the new file.
func writeFileAtomic(path string, b []byte, pattern string) error {
	if err := os.MkdirAll(filepath.Dir(path), storePrivateMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return errors.Join(werr, cerr)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}
