package scheduler

import "testing"

// localEnvKnownDangerous are variable names known to make a program load,
// run or read other code or configuration. Every one must be refused in a
// role's env on the scheduler's machine (localEnvRefusal): a name missing
// from the deny list fails here. Sources: glibc's UNSECURE_ENVVARS
// (sysdeps/generic/unsecvars.h, the list the loader clears for setuid
// programs), the dynamic loader's LD_* variables (ld.so(8)), and the
// interpreter, shell and GPU-runtime variables the threat model names.
var localEnvKnownDangerous = []string{
	// glibc unsecvars.h
	"GCONV_PATH", "GETCONF_DIR", "GLIBC_TUNABLES", "HOSTALIASES", "LD_AUDIT", "LD_BIND_NOT",
	"LD_BIND_NOW", "LD_DEBUG", "LD_DEBUG_OUTPUT", "LD_DYNAMIC_WEAK", "LD_HWCAP_MASK",
	"LD_LIBRARY_PATH", "LD_ORIGIN_PATH", "LD_PRELOAD", "LD_PROFILE", "LD_SHOW_AUXV",
	"LD_USE_LOAD_BIAS", "LOCALDOMAIN", "LOCPATH", "MALLOC_ARENA_MAX", "MALLOC_ARENA_TEST",
	"MALLOC_MMAP_MAX_", "MALLOC_MMAP_THRESHOLD_", "MALLOC_PERTURB_", "MALLOC_TOP_PAD_",
	"MALLOC_TRACE", "MALLOC_TRIM_THRESHOLD_", "NIS_PATH", "NLSPATH", "RESOLV_HOST_CONF",
	"RES_OPTIONS", "TMPDIR", "TZDIR",
	// ld.so(8), the rest of LD_*
	"LD_ASSUME_KERNEL", "LD_PREFER_MAP_32BIT_EXEC", "LD_TRACE_LOADED_OBJECTS", "LD_WARN",
	"LD_VERBOSE", "LD_POINTER_GUARD", "LD_DEBUG_APP", "LD_LIBRARY_PATH_64",
	// libc otherwise
	"TZ", "LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_MESSAGES",
	// shells
	"PATH", "HOME", "IFS", "ENV", "BASH_ENV", "CDPATH", "SHELLOPTS", "BASHOPTS", "PS4", "PS0",
	"BASH_FUNC_x%%",
	// interpreters
	"PYTHONPATH", "PYTHONHOME", "PYTHONSTARTUP", "PYTHONINSPECT", "PYTHONUSERBASE",
	"PERL5LIB", "PERL5OPT", "PERLLIB", "RUBYLIB", "RUBYOPT", "NODE_OPTIONS", "NODE_PATH",
	"LUA_PATH", "LUA_CPATH", "LUA_INIT", "CLASSPATH", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS",
	"JDK_JAVA_OPTIONS", "GI_TYPELIB_PATH", "GIO_MODULE_DIR", "GST_PLUGIN_PATH", "QT_PLUGIN_PATH",
	"XDG_DATA_DIRS", "XDG_CONFIG_DIRS",
	// GPU and other runtimes that load what they name
	"VK_ICD_FILENAMES", "VK_DRIVER_FILES", "VK_ADD_DRIVER_FILES", "VK_LAYER_PATH",
	"VK_ADD_LAYER_PATH", "VK_INSTANCE_LAYERS", "OCL_ICD_VENDORS", "OCL_ICD_FILENAMES",
	"__EGL_VENDOR_LIBRARY_FILENAMES", "__EGL_VENDOR_LIBRARY_DIRS", "__GLX_VENDOR_LIBRARY_NAME",
	"LIBGL_DRIVERS_PATH", "LIBVA_DRIVERS_PATH", "GBM_BACKENDS_PATH",
	"CUDA_INJECTION64_PATH", "CUDA_INJECTION32_PATH",
	"OPENSSL_CONF", "OPENSSL_ENGINES", "OPENSSL_MODULES", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"DYLD_INSERT_LIBRARIES", "DYLD_LIBRARY_PATH",
}

func TestLocalEnv_KnownDangerousNamesRefused(t *testing.T) {
	for _, k := range localEnvKnownDangerous {
		if localEnvRefusal(k) == "" {
			t.Errorf("%s is allowed in a local role's env", k)
		}
	}
	// what a role is meant to set still passes
	for _, k := range []string{"CUDA_VISIBLE_DEVICES", "OMP_NUM_THREADS", "LLAMA_ARG_THREADS", "HF_HUB_OFFLINE"} {
		if why := localEnvRefusal(k); why != "" {
			t.Errorf("%s refused: %s", k, why)
		}
	}
}
