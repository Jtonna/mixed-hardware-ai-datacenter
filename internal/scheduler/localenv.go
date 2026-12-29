package scheduler

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// What a role on the scheduler's machine may say in its env and args
// (docs/script-profiles.md "Roles on the scheduler's machine"). Its program
// is one of an allowed build's (the allowlist pins the whole build), but
// the env and args come from the plan: a variable that makes the dynamic
// loader, libc or an interpreter load other code would run a file the
// allowlist never saw, as the roles' user (the R4 pre-review's bypass:
// LD_PRELOAD={engine_dir}/../<other platform>/hook.so).
//
// Core knows no engine, so it cannot list the names every engine's program
// reads; it refuses, by name, every variable that names code to load or
// changes how the process finds it, and the few it sets itself (the base
// environment, localBaseEnv). A deny list cannot know every runtime a
// program might embed: the boundary is still the allowlist of builds (a
// listed build is arbitrary code as the roles' user, by design).
var (
	// localEnvDenied are names a role may not set.
	localEnvDenied = map[string]string{
		// set by core (localBaseEnv)
		"PATH": "core sets it", "HOME": "core sets it", "LANG": "core sets it", "TMPDIR": "core sets it",
		// libc: other files it loads or reads as configuration
		"GCONV_PATH": "glibc loads iconv modules from it", "LOCPATH": "glibc reads locale files from it",
		"NLSPATH": "glibc reads message catalogs from it", "HOSTALIASES": "glibc reads a hosts file from it",
		"RESOLV_HOST_CONF": "glibc reads a resolver file from it", "RES_OPTIONS": "glibc resolver options",
		"LOCALDOMAIN": "glibc resolver search list", "TZ": "glibc reads a zone file it names", "TZDIR": "glibc reads zone files from it",
		"LANGUAGE": "core sets the locale", "TMP": "temporary folder", "TEMP": "temporary folder",
		// shells and interpreters a program may start
		"IFS": "shell word splitting", "ENV": "a shell runs the file it names", "BASH_ENV": "bash runs the file it names",
		"CDPATH": "shell", "SHELLOPTS": "bash", "BASHOPTS": "bash",
		"PERL5LIB": "perl loads modules from it", "PERL5OPT": "perl options", "PERLLIB": "perl loads modules from it",
		"RUBYLIB": "ruby loads modules from it", "RUBYOPT": "ruby options",
		"NODE_OPTIONS": "node options (preloads modules)", "CLASSPATH": "java loads classes from it",
		"JAVA_TOOL_OPTIONS": "java loads agents from it", "_JAVA_OPTIONS": "java loads agents from it", "JDK_JAVA_OPTIONS": "java options",
		// GPU runtimes that load libraries they name
		"CUDA_INJECTION64_PATH": "the CUDA runtime loads the library it names", "CUDA_INJECTION32_PATH": "the CUDA runtime loads the library it names",
		"OPENSSL_CONF": "openssl loads engines named in it", "OPENSSL_ENGINES": "openssl loads engines from it",
		"OPENSSL_MODULES": "openssl loads providers from it", "SSL_CERT_FILE": "trust store", "SSL_CERT_DIR": "trust store",
	}
	// localEnvDeniedPrefix are name prefixes a role may not set.
	localEnvDeniedPrefix = map[string]string{
		"LD_":       "the dynamic loader (LD_PRELOAD, LD_LIBRARY_PATH, LD_AUDIT, ...)",
		"GLIBC_":    "glibc tunables",
		"MALLOC_":   "glibc malloc settings",
		"LC_":       "core sets the locale",
		"PYTHON":    "python loads modules and runs files they name",
		"LUA_":      "lua loads modules from them",
		"VK_":       "the Vulkan loader loads drivers and layers they name",
		"OCL_ICD_":  "the OpenCL loader loads drivers they name",
		"__":        "loader and driver internals (__EGL_VENDOR_LIBRARY_FILENAMES, __GLX_VENDOR_LIBRARY_NAME, ...)",
		"GIO_":      "glib loads modules they name",
		"GST_":      "gstreamer loads plugins they name",
		"QT_":       "qt loads plugins they name",
		"XDG_":      "desktop search paths",
		"DYLD_":     "the macOS loader",
		"BASH_FUNC": "bash imports functions from them",
	}
)

// localEnvDevice are the device-visibility names: which GPUs a runtime
// shows the process. The list is by variable name, not by engine. A role
// on the scheduler's machine has no device memory (needs.device_mib above
// 0 is refused there, localRoleRefusal), so it may not make a device
// visible: any value is refused, and the empty one only where the vendor
// documents that an empty value hides every device (for some runtimes
// empty or unset means all devices). Any other name ending in
// _VISIBLE_DEVICES is refused at any value too.
var localEnvDevice = map[string]localDeviceVar{
	"CUDA_VISIBLE_DEVICES":   {true, "NVIDIA CUDA Programming Guide, CUDA Environment Variables, CUDA_VISIBLE_DEVICES: \"If the variable is set to an empty string, no GPU devices are visible.\" (docs.nvidia.com/cuda/cuda-programming-guide/05-appendices/environment-variables.html)"},
	"HIP_VISIBLE_DEVICES":    {false, "no vendor source found that empty hides every device"},
	"ROCR_VISIBLE_DEVICES":   {false, "no vendor source found that empty hides every device"},
	"GPU_DEVICE_ORDINAL":     {false, "no vendor source found that empty hides every device"},
	"NVIDIA_VISIBLE_DEVICES": {false, "container runtime variable; empty and unset differ by runtime version"},
	"ZE_AFFINITY_MASK":       {false, "no vendor source found that empty hides every device (empty reads as no mask)"},
	"ONEAPI_DEVICE_SELECTOR": {false, "no vendor source found that empty hides every device"},
	"SYCL_DEVICE_FILTER":     {false, "no vendor source found that empty hides every device"},
}

// localDeviceVar is one row of localEnvDevice.
type localDeviceVar struct {
	emptyHidesAll bool   // the vendor documents that an empty value shows no device
	source        string // where that is documented, or why it is not assumed
}

// localDeviceRefusal says why a role there may not set env k to v ("" when
// it may).
func localDeviceRefusal(k, v string) string {
	u := strings.ToUpper(k)
	d, listed := localEnvDevice[u]
	if !listed && !strings.HasSuffix(u, "_VISIBLE_DEVICES") {
		return ""
	}
	if v == "" && d.emptyHidesAll {
		return ""
	}
	if v == "" {
		return fmt.Sprintf("env %s: a role on the scheduler's machine has no device memory (needs.device_mib 0), and an empty %s is not documented to hide every device; leave it unset", k, k)
	}
	return fmt.Sprintf("env %s: a role on the scheduler's machine has no device memory (needs.device_mib 0), so it may not make a device visible; leave it unset", k)
}

// localEnvSuffixRE: a name ending in PATH, LIB, LIBS, DIR or DIRS or holding
// PRELOAD, PLUGIN, MODULE or LIBRARY names files a program looks things up
// in (GCONV_PATH, PYTHONPATH, GI_TYPELIB_PATH, LIBGL_DRIVERS_PATH,
// PERL5LIB, ...): refused whatever its prefix.
var localEnvSuffixRE = regexp.MustCompile(`(PATH|LIB|LIBS|DIR|DIRS)$|PRELOAD|PLUGIN|MODULE|LIBRARY|LIBRARIES|AUDIT|INJECT`)

// localEnvPromptRE: the shell prompts PS0 to PS9 (bash expands commands in
// its xtrace prompt).
var localEnvPromptRE = regexp.MustCompile(`^PS[0-9]$`)

// localBaseEnv is the whole environment a role on the scheduler's machine
// starts with, before its own env (as a probe tool's, probeEnv): nothing of
// the scheduler's environment is inherited, so neither its settings nor
// anything an operator put there reaches a role. CUDA_VISIBLE_DEVICES is
// empty because a role there has no device memory (needs.device_mib 0);
// a script may set it only to the empty value (localDeviceRefusal, by
// the vendor's documentation).
func localBaseEnv() []string {
	return []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/nonexistent",
		"LANG=C.UTF-8",
		"TMPDIR=/tmp",
		"CUDA_VISIBLE_DEVICES=",
	}
}

// localEnvRefusal says why a role on the scheduler's machine may not set
// env name k ("" when it may). Names compare upper-cased.
func localEnvRefusal(k string) string {
	if !envNameRE.MatchString(k) {
		return fmt.Sprintf("env name %q is not a variable name", k)
	}
	u := strings.ToUpper(k)
	if why, ok := localEnvDenied[u]; ok {
		return fmt.Sprintf("env %s: a role on the scheduler's machine may not set it (%s)", k, why)
	}
	prefixes := make([]string, 0, len(localEnvDeniedPrefix))
	for p := range localEnvDeniedPrefix {
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)
	for _, p := range prefixes {
		if strings.HasPrefix(u, p) {
			return fmt.Sprintf("env %s: a role on the scheduler's machine may not set %s* (%s)", k, p, localEnvDeniedPrefix[p])
		}
	}
	if localEnvPromptRE.MatchString(u) {
		return fmt.Sprintf("env %s: a role on the scheduler's machine may not set a shell prompt (bash runs commands in it)", k)
	}
	if localEnvSuffixRE.MatchString(u) {
		return fmt.Sprintf("env %s: a role on the scheduler's machine may not set a variable that names where code or files are looked up (*PATH, *LIB, *DIR, *PRELOAD*, *PLUGIN*, *MODULE*, *LIBRARY*)", k)
	}
	return ""
}

// localValueRefusal says why value v (an arg or an env value, before its
// placeholders are expanded) of a role on the scheduler's machine is
// refused ("" when it is not): a path from {engine_dir} must stay in the
// build's folder for this platform, so no ".." segment may follow it, and
// no value may name a path in the engine store (storeRoot) itself: every
// file of the build is reached through {engine_dir}.
func localValueRefusal(where, v, storeRoot string) string {
	if i := strings.Index(v, "{engine_dir}"); i >= 0 {
		rest := v[i+len("{engine_dir}"):]
		for _, seg := range strings.FieldsFunc(rest, func(r rune) bool { return r == '/' || r == '\\' }) {
			if seg == ".." {
				return fmt.Sprintf("%s: a path from {engine_dir} may not leave the build's folder for this platform (\"..\")", where)
			}
		}
	}
	if storeRoot != "" {
		root := filepath.ToSlash(filepath.Clean(storeRoot))
		if strings.Contains(filepath.ToSlash(v), root) {
			return fmt.Sprintf("%s: names a path in the engine store; a role reaches its build's files through {engine_dir} only", where)
		}
	}
	return ""
}

// localSpecRefusal is the first refusal of localEnvRefusal and
// localValueRefusal over a role's env and args, in a fixed order.
func localSpecRefusal(args []string, env map[string]string, storeRoot string) string {
	names := make([]string, 0, len(env))
	for k := range env {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if why := localEnvRefusal(k); why != "" {
			return why
		}
		if why := localDeviceRefusal(k, env[k]); why != "" {
			return why
		}
		if why := localValueRefusal("env "+k, env[k], storeRoot); why != "" {
			return why
		}
	}
	for i, a := range args {
		if why := localValueRefusal(fmt.Sprintf("args[%d]", i), a, storeRoot); why != "" {
			return why
		}
	}
	return ""
}
