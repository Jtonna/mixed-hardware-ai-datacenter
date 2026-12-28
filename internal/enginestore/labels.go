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
// folder and reads the store as before. They are kept by a merge, a
// rescan and a restart, and removed with the build; a new build imported
// under the name of one removed (by any scheduler) starts with none.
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
	}
	return nil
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

type labelsFile struct {
	Schema int `json:"schema"`
	Labels
}

func (d *Dir) labelsPath(ref Ref) string {
	return filepath.Join(d.root, labelsDir, ref.Engine, ref.Build+".json")
}

// Labels returns the labels of ref (none when it has none, or when its
// file is unreadable: labels never stop a build from being listed).
func (d *Dir) Labels(ref Ref) Labels {
	none := Labels{Tags: []string{}}
	if d.root == "" || !ValidName(ref.Engine) || !ValidName(ref.Build) {
		return none
	}
	b, err := readLimited(d.labelsPath(ref), maxManifestBytes)
	if err != nil {
		return none
	}
	var f labelsFile
	if json.Unmarshal(b, &f) != nil || f.Schema != labelsSchema {
		return none
	}
	// a file edited by hand is shown only as far as it is valid
	l, err := (LabelEdit{Tags: &f.Tags, Note: &f.Note}).apply(none)
	if err != nil {
		return none
	}
	return l
}

// EditLabels applies e to the labels of a loaded build and saves them;
// before and after are the labels either side of the change. ErrNotFound
// for a build the store does not list, ErrLabel for an invalid edit
// (nothing changes).
func (d *Dir) EditLabels(ref Ref, e LabelEdit) (before, after Labels, err error) {
	if d.root == "" {
		return before, after, ErrNoRoot
	}
	d.labelMu.Lock()
	defer d.labelMu.Unlock()
	if _, ok := d.Get(ref); !ok {
		return before, after, fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	before = d.Labels(ref)
	if after, err = e.apply(before); err != nil {
		return before, before, err
	}
	if len(after.Tags) == 0 && after.Note == "" {
		d.removeLabelsFile(ref)
		return before, after, nil
	}
	b, err := json.MarshalIndent(labelsFile{Schema: labelsSchema, Labels: after}, "", " ")
	if err != nil {
		return before, before, err
	}
	if err := writeFileAtomic(d.labelsPath(ref), append(b, '\n'), ".labels-*.tmp"); err != nil {
		return before, before, err
	}
	return before, after, nil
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
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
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
