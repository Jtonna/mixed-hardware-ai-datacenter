package agentproto

import (
	"fmt"
	"regexp"
	"strings"
)

// Generic launches (agent contract 6.17, release 0.1.13). Additive: the
// worker and host launches are unchanged. A generic launch runs one process
// of an engine set (runtime "program") or one container image (runtime
// "container") with the arguments and environment the request carries; the
// agent knows nothing about the engine beyond the set's files.

// Capabilities of generic launches (4.2).
const (
	// CapGenericLaunch: the agent takes LaunchRequest.Generic with role
	// RoleEngine and runtime RuntimeProgram, fetching engine sets on demand.
	// Every agent of release 0.1.13 sends it.
	CapGenericLaunch = "generic_launch"
	// CapContainerLaunch: the agent also takes runtime RuntimeContainer. Sent
	// only when the node's configuration turns it on AND the container
	// engine's socket answered.
	CapContainerLaunch = "container_launch"
)

// Runtimes of a generic launch and of an engine package (engine.json).
const (
	RuntimeProgram   = "program"
	RuntimeContainer = "container"
)

// Refusal reasons of a generic launch (6.17), with their HTTP status in
// LaunchRefusalStatus.
const (
	// ReasonEngineNotHeld: the engine set could not be fetched or did not
	// verify (424).
	ReasonEngineNotHeld = "engine_not_held"
	// ReasonRuntimeUnsupported: the runtime is not one this agent takes
	// (container without container_launch, an unknown word), or the set has
	// no files for the node's platform (501).
	ReasonRuntimeUnsupported = "runtime_unsupported"
	// ReasonBadPlaceholder: an argument or environment value names a
	// placeholder the agent does not know, or one it cannot fill here (400).
	ReasonBadPlaceholder = "bad_placeholder"
	// ReasonFileOutsideSources: a model file (Files or {file:<rel>}) is not a
	// plain path inside the node's model sources, or the node has none (400).
	ReasonFileOutsideSources = "file_outside_sources"
)

// GenericSpec is the engine part of a launch request (role RoleEngine).
type GenericSpec struct {
	// Engine and Build name the engine set to run from (EngineNameRE).
	Engine string `json:"engine"`
	Build  string `json:"build"`
	// Runtime is RuntimeProgram or RuntimeContainer.
	Runtime string `json:"runtime"`
	// Program is a file of the set for the node's platform (runtime
	// program), relative to the platform folder.
	Program string `json:"program,omitempty"`
	// Image is the container image by digest, "<repo>@sha256:<64 hex>"
	// (runtime container). A tag is refused.
	Image string `json:"image,omitempty"`
	// Args and Env values may carry the placeholders of 6.17 ({port},
	// {bind}, {models}, {key}, {keyfile}, {file:<rel>}, {engine_dir}). The
	// scheduler expands {addr:<role>} before sending.
	Args []string          `json:"args,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
	// Port is the port the process serves on; 0: the agent picks one from
	// its engine port range and reports it in the launch state.
	Port int `json:"port,omitempty"`
	// HealthPath is the path the agent asks with GET for readiness (2xx is
	// ready); empty: a TCP connect to the port.
	HealthPath string `json:"health_path,omitempty"`
	// ExpectMiB is the device memory and ExpectRAMMiB the system memory the
	// launch is expected to take; the would_not_fit test of 6.2 uses them.
	// A container's memory limit is ExpectRAMMiB plus a margin.
	ExpectMiB    int64 `json:"expect_mib,omitempty"`
	ExpectRAMMiB int64 `json:"expect_ram_mib,omitempty"`
	// ShmMiB is the size of /dev/shm in a container (runtime container
	// only); 0: the engine's default of 64 MiB. It is carved out of the
	// container's memory limit, not added to it.
	ShmMiB int64 `json:"shm_mib,omitempty"`
	// APIKey is a per-launch key, delivered to the process only through
	// {key} and {keyfile}; never logged and never in the launch state. 16 to
	// 256 letters, digits, '.', '_' or '-'.
	APIKey string `json:"api_key,omitempty"`
	// Files are the model files (relative to the model sources) the launch
	// reads. The agent refuses a path outside its model sources.
	Files []string `json:"files,omitempty"`
}

// EngineSet is one engine set a node holds (heartbeat engine_sets).
type EngineSet struct {
	Engine string `json:"engine"`
	Build  string `json:"build"`
	Bytes  int64  `json:"bytes"`
}

// EngineNameRE is the rule for an engine and a build name (engine.json).
var EngineNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidEngineName reports whether s is a valid engine or build name. ".."
// and names that end in ".part" are refused too: they would be folders of
// their own meaning on the node.
func ValidEngineName(s string) bool {
	return EngineNameRE.MatchString(s) && s != ".." && !strings.HasSuffix(s, ".part")
}

// ImageDigestRE is a container image named by digest (tags are refused).
var ImageDigestRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*@sha256:[0-9a-f]{64}$`)

// Store routes of engine packages (agent from Potluck), same auth as the
// program routes.
const (
	PathEngineManifestFmt = "/api/pool/engines/%s/%s/manifest"    // engine, build
	PathEngineFileFmt     = "/api/pool/engines/%s/%s/files/%s/%s" // engine, build, platform, path
)

// EngineManifestPath is the manifest route of an engine set.
func EngineManifestPath(engine, build string) string {
	return fmt.Sprintf(PathEngineManifestFmt, engine, build)
}

// EngineFilePath is the route of one file of an engine set.
func EngineFilePath(engine, build, platform, path string) string {
	return fmt.Sprintf(PathEngineFileFmt, engine, build, platform, path)
}

// EngineManifest is engine.json, the answer of the manifest route.
type EngineManifest struct {
	Schema    int                      `json:"schema"`
	Engine    string                   `json:"engine"`
	Build     string                   `json:"build"`
	Runtime   string                   `json:"runtime"`
	Platforms map[string]EngineFileSet `json:"platforms,omitempty"`
	Image     *EngineImage             `json:"image,omitempty"`
	Tools     map[string]EngineFileSet `json:"tools,omitempty"`
	Lib       []EngineFile             `json:"lib,omitempty"`
}

// EngineFileSet is the files of one platform.
type EngineFileSet struct {
	Files []EngineFile `json:"files"`
}

// EngineFile is one file of an engine package.
type EngineFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size,omitempty"`
	Mode   string `json:"mode,omitempty"` // octal, e.g. "0755"
}

// EngineImage is a container package's image.
type EngineImage struct {
	Ref string `json:"ref"`
}

// CheckRelPath reports why p cannot be a file path inside an engine set or
// a model source: relative, forward slashes, no empty, "." or ".." part.
func CheckRelPath(p string) error {
	switch {
	case p == "":
		return fmt.Errorf("empty path")
	case strings.ContainsRune(p, 0):
		return fmt.Errorf("path has a NUL byte")
	case strings.Contains(p, `\`):
		return fmt.Errorf("path %q has a backslash", p)
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("path %q is absolute", p)
	case len(p) >= 2 && p[1] == ':':
		return fmt.Errorf("path %q names a drive", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("path %q has an empty, \".\" or \"..\" part", p)
		}
	}
	return nil
}
