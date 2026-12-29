package enginestore

import (
	"errors"
	"io"
	"io/fs"
	"regexp"
	"strconv"
)

// Ref names one build of one engine.
type Ref struct {
	Engine string `json:"engine"`
	Build  string `json:"build"`
}

func (r Ref) String() string { return r.Engine + "/" + r.Build }

// File is one listed, verified file of a package. Path is relative to its
// platform (or tools platform) folder and uses forward slashes.
type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Mode   string `json:"mode"` // octal, e.g. "0755"; "0644" when engine.json leaves it out
}

// Perm is the file mode as a fs.FileMode.
func (f File) Perm() fs.FileMode {
	n, err := strconv.ParseUint(f.Mode, 8, 32)
	if err != nil {
		return 0o644
	}
	return fs.FileMode(n)
}

// Runtime values of engine.json.
const (
	RuntimeProgram   = "program"
	RuntimeContainer = "container"
)

// Package is one loaded, verified engine package. Lib maps a script file name
// (relative to lib/, e.g. "split.star") to its source.
type Package struct {
	Ref
	Runtime   string
	Platforms map[string][]File // runtime program: files per platform key
	Image     string            // runtime container: image reference with a digest
	Lib       map[string][]byte
	Tools     map[string][]File // programs the scheduler may run, per tools platform
}

// Store is what the rest of Potluck uses.
type Store interface {
	// List returns every loaded package, sorted by engine then build.
	List() []Package
	Get(ref Ref) (Package, bool)
	// Active is the build chosen for an engine, if one is set and loaded.
	Active(engine string) (Ref, bool)
	// SetActive makes ref the active build of its engine; the choice survives a restart.
	SetActive(ref Ref) error
	// Open returns a verified file of a program package for a node platform.
	Open(ref Ref, platform, path string) (io.ReadCloser, File, error)
	// ToolPath returns the on-disk path of a verified tool, for the scheduler to run.
	ToolPath(ref Ref, platform, name string) (string, error)
	// ProgramPath returns the on-disk path of a verified program file for
	// platform and its platform folder, for the scheduler to run on its own
	// machine (a script role there): nothing is fetched or copied.
	ProgramPath(ref Ref, platform, path string) (file, dir string, err error)
}

// Problem is a package (or part of the store) that was skipped, with why.
type Problem struct {
	Engine string `json:"engine,omitempty"`
	Build  string `json:"build,omitempty"`
	Path   string `json:"path"` // relative to the store root
	Reason string `json:"reason"`
}

// Errors the store returns; test with errors.Is.
var (
	ErrNotFound   = errors.New("no such engine build")
	ErrNoPlatform = errors.New("the package has no files for that platform")
	ErrNoFile     = errors.New("the package lists no such file")
	ErrVerify     = errors.New("a file does not match its listed sha256 or size")
	ErrExists     = errors.New("that engine build is already in the store")
	ErrNoRoot     = errors.New("no engine store directory is configured")
	ErrInvalid    = errors.New("invalid engine package")
)

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidName reports whether s is a valid engine, build or platform name.
func ValidName(s string) bool { return nameRe.MatchString(s) }
