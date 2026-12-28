#!/bin/sh
# capture-proc.sh: print one JSON document describing running processes,
# for the twin tool's node capture (README.md, "Node captures").
#
# For each process it prints the argv (/proc/<pid>/cmdline), the
# environment (/proc/<pid>/environ), the sha256 of the program
# (/proc/<pid>/exe) and of every shared library file the process maps
# (/proc/<pid>/maps), and the path and size of every model file (*.gguf)
# it maps. A value that may be a secret is replaced by
# "hmac:<hex>", its HMAC-SHA256 under the batch's salt, so two captures
# made with the same salt can still be compared, and a short secret cannot
# be found by hashing guesses without the salt:
#   - every environment value, but for the names in clear (PATH,
#     LD_LIBRARY_PATH, HOME and the like, LC_*, and the GPU and engine
#     families GGML_*, CUDA_*, HIP_*, HSA_*, ROCR_*, VK_*, LLAMA_*, OMP_*,
#     MESA_*, RADV_*, NVIDIA_*, MALLOC_*), and an empty value;
#   - even in clear, a name containing key, token, secret, pass, auth or
#     credential (any case), and a value holding URL credentials
#     (scheme://user:password@...); of a URL in a value in clear, its query
#     and fragment (from the "?" or "#" on: ?token=..., a presigned
#     ?X-Amz-Signature=...);
#   - in argv, the value of a flag whose name contains token, key, secret
#     or pass (not one ending in -file, which names a file), as the next
#     argument or after "=", and -hft's; any argument holding URL
#     credentials (after "=" for --flag=value); and of any other URL, its
#     query and fragment.
# The salt is never printed: the document carries only salt_id, the first
# 16 hex digits of the salt's sha256, so compare can tell that two
# captures used the same salt.
#
# The salt: one per batch, 32 random bytes as 64 hex digits, made on the
# operator's machine, readable by the operator only, and kept out of the
# captures and out of git:
#   (umask 077; od -An -N32 -tx1 /dev/urandom | tr -d ' \n' > batch.salt)
# Give the same salt to every node capture of the batch, P's and its
# twin's: -s - reads it from stdin, so it need not be copied to the node,
# with the script installed on the node:
#   ssh <node> /path/to/capture-proc.sh -s - -l <node id> <pid>... < batch.salt
#
# Read-only: it reads /proc and hashes files, writes only to stdout, and
# starts or changes nothing. POSIX sh and awk: dash, bash and busybox sh
# run it, with mawk, gawk or busybox awk (od, awk, sed, sha256sum,
# readlink, sort, cat, tr, ls and date are the only commands it uses). Run
# it as the processes' user or as root, or the environment, the program
# and the maps cannot be read (the document then says so).
#
# Strings in the document are bytes: printable ASCII as itself, every other
# byte as \u00XX (so a byte above 0x7f is \u0080 to \u00ff, never UTF-8).
#
# Usage: capture-proc.sh -s salt [-l label] pid...
#        capture-proc.sh -s salt [-l label] -n pattern
#   -s salt     the batch's salt file, or - for stdin (required)
#   -n pattern  every process whose program name (the file name of its
#               executable, else of argv[0]) matches the shell pattern,
#               such as 'llama-server' or '*-server'
#   -l label    the node's name in the document: give the scheduler's node
#               id (twin capture requires it)
#   -r dir      read dir instead of /proc (for tests)
set -eu
LC_ALL=C
export LC_ALL

usage() {
	echo "usage: capture-proc.sh -s saltfile|- [-l label] [-r procdir] (-n pattern | pid...)" >&2
	exit 2
}

label=""
pattern=""
proc=/proc
saltfile=""
while getopts "l:n:r:s:h" opt; do
	case $opt in
	l) label=$OPTARG ;;
	s) saltfile=$OPTARG ;;
	n) pattern=$OPTARG ;;
	r) proc=$OPTARG ;;
	*) usage ;;
	esac
done
shift $((OPTIND - 1))
if [ -n "$pattern" ] && [ $# -gt 0 ]; then usage; fi
if [ -z "$pattern" ] && [ $# -eq 0 ]; then usage; fi
if [ -z "$saltfile" ]; then
	printf '%s\n' "capture-proc.sh: give -s <the batch's salt file> (or -s - to read it from stdin); make one per batch with: od -An -N32 -tx1 /dev/urandom | tr -d ' \n' > batch.salt" >&2
	exit 2
fi
if [ "$saltfile" = - ]; then
	salt=$(cat)
else
	salt=$(cat "$saltfile") || exit 2
fi
salt=$(printf '%s' "$salt" | tr -d ' \t\r\n' | tr 'A-F' 'a-f')
case $salt in
*[!0-9a-f]* | '') salt=bad ;;
esac
if [ ${#salt} -ne 64 ]; then
	echo "capture-proc.sh: the salt must be 64 hex digits (32 bytes)" >&2
	exit 2
fi
# The HMAC pads (the salt, zero-padded to 64 bytes, xor 0x36 and 0x5c) and
# the salt's bytes, as printf %b octal escapes. The function is bxor, not
# xor: gawk and busybox awk have a built-in xor and refuse to redefine it.
# shellcheck disable=SC2016
pads=$(printf '%s' "$salt" | awk -v hexd=0123456789abcdef '
function bxor(a, b,   r, bit, k) {
	r = 0; bit = 1
	for (k = 0; k < 8; k++) {
		if (a % 2 != b % 2) r += bit
		a = int(a / 2); b = int(b / 2); bit *= 2
	}
	return r
}
{
	for (k = 1; k <= 64; k++) {
		v = 0
		if (k <= 32) {
			v = (index(hexd, substr($0, 2 * k - 1, 1)) - 1) * 16 + index(hexd, substr($0, 2 * k, 1)) - 1
			key = key sprintf("\\0%03o", v)
		}
		ip = ip sprintf("\\0%03o", bxor(v, 54))
		op = op sprintf("\\0%03o", bxor(v, 92))
	}
	print ip; print op; print key
}')
ipad=$(printf '%s\n' "$pads" | sed -n 1p)
opad=$(printf '%s\n' "$pads" | sed -n 2p)
saltid=$(printf '%b' "$(printf '%s\n' "$pads" | sed -n 3p)" | sha256sum)
saltid=$(printf '%.16s' "$saltid")
unset salt pads

tab=$(printf '\t')

# The awk program turns od's hex bytes into JSON. mode=str: the input is
# one string. mode=argv or mode=env: NUL-separated strings, one output line
# each: "P" and the escaped string, or, for a value to hash (the rules at
# the top), "S", the escaped part kept, a tab and the value's bytes as
# printf %b octal escapes.
# shellcheck disable=SC2016
awkprog='
function byte(t) { return (index(hexd, substr(t, 1, 1)) - 1) * 16 + index(hexd, substr(t, 2, 1)) - 1 }
function esc(b) {
	if (b == 34) return "\\\""
	if (b == 92) return "\\\\"
	if (b < 32 || b > 126) return sprintf("\\u%04x", b)
	return sprintf("%c", b)
}
function clear(name) {
	return name ~ /^(PATH|LD_LIBRARY_PATH|HOME|USER|LOGNAME|SHELL|PWD|LANG|LANGUAGE|TERM|TZ|SHLVL|TMPDIR|XDG_RUNTIME_DIR|INVOCATION_ID|JOURNAL_STREAM|SYSTEMD_EXEC_PID|LC_[A-Z_]+|(GGML|CUDA|HIP|HSA|ROCR|VK|LLAMA|OMP|MESA|RADV|NVIDIA|MALLOC)_[A-Za-z0-9_]+)$/
}
function secretname(name) { return tolower(name) ~ /key|token|secret|pass|auth|credential/ }
function secretflag(f) {
	f = tolower(f)
	return f == "-hft" || (f ~ /^-/ && f ~ /token|key|secret|pass/ && f !~ /-file$/)
}
function urlcred(v) { return v ~ /[A-Za-z][A-Za-z0-9+.-]*:\/\/[^\/?#@]*@/ }
# urlquery is the number of bytes of v before the "?" or "#" of a URL in
# it, -1 when v holds no URL with a query or fragment.
function urlquery(v) {
	if (match(v, /[A-Za-z][A-Za-z0-9+.-]*:\/\/[^?#]*[?#]/)) return RSTART + RLENGTH - 2
	return -1
}
# put prints the string: keep < 0 all in clear, else its first keep bytes
# in clear and the rest to hash.
function put(keep,   k, s, o) {
	s = ""; o = ""
	for (k = 1; k <= n; k++) {
		if (keep < 0 || k <= keep) s = s E[k]
		else o = o O[k]
	}
	if (keep < 0) print "P" s
	else print "S" s "\t" o
}
function flush(   eq, name, f) {
	eq = index(plain, "=")
	if (mode == "env") {
		name = substr(plain, 1, eq - 1)
		if (eq == 0 || eq == n) put(-1)
		else if (!clear(name) || secretname(name) || urlcred(substr(plain, eq + 1))) put(eq)
		else if (urlquery(plain) >= 0) put(urlquery(plain))
		else put(-1)
	} else {
		f = (eq > 0) ? substr(plain, 1, eq - 1) : plain
		if (hashnext) { hashnext = 0; put(0) }
		else if (substr(plain, 1, 1) == "-" && secretflag(f)) {
			if (eq > 0) put(eq)
			else { hashnext = 1; put(-1) }
		}
		else if (urlcred(plain)) put((substr(plain, 1, 1) == "-" && eq > 0) ? eq : 0)
		else if (urlquery(plain) >= 0) put(urlquery(plain))
		else put(-1)
	}
	n = 0; plain = ""
}
BEGIN { hexd = "0123456789abcdef"; n = 0; plain = ""; hashnext = 0; any = 0 }
{
	for (i = 1; i <= NF; i++) {
		b = byte($i)
		if (mode != "str" && b == 0) { flush(); any = 0; continue }
		any = 1
		n++
		E[n] = esc(b)
		O[n] = sprintf("\\0%03o", b)
		plain = plain ((b >= 32 && b <= 126) ? sprintf("%c", b) : "?")
	}
}
END {
	if (mode == "str") { for (k = 1; k <= n; k++) printf "%s", E[k]; print ""; exit }
	if (any) flush()
}'

# hmac prints the HMAC-SHA256 under the salt of the bytes given as printf
# %b octal escapes.
hmac() {
	h=$({
		printf '%b' "$ipad"
		printf '%b' "$1"
	} | sha256sum)
	h=$(printf '%s' "${h%% *}" | awk -v hexd=0123456789abcdef '{
		for (k = 1; k < length($0); k += 2) printf "\\0%03o", (index(hexd, substr($0, k, 1)) - 1) * 16 + index(hexd, substr($0, k + 1, 1)) - 1
	}')
	h=$({
		printf '%b' "$opad"
		printf '%b' "$h"
	} | sha256sum)
	printf '%s' "${h%% *}"
}

# hexof prints the bytes of a file as od hex; "" when it cannot be read.
hexof() {
	od -An -v -tx1 "$1" 2>/dev/null
}

# jstr prints its argument as a JSON string.
jstr() {
	printf '"%s"' "$(printf '%s' "$1" | od -An -v -tx1 | awk -v mode=str "$awkprog")"
}

# sha prints the sha256 of a file, "" when it cannot be read.
sha() {
	s=$(sha256sum "$1" 2>/dev/null) || s=""
	printf '%s' "${s%% *}"
}

# nulstrings prints the NUL-separated strings of a /proc file as JSON
# array members (mode argv or env), hashing what flush marked.
nulstrings() {
	first=1
	hexof "$2" | awk -v mode="$1" "$awkprog" | while IFS= read -r line; do
		kind=${line%"${line#?}"}
		rest=${line#?}
		if [ "$kind" = S ]; then
			kept=${rest%%"$tab"*}
			oct=${rest#*"$tab"}
			rest="${kept}hmac:$(hmac "$oct")"
		fi
		if [ $first = 1 ]; then first=0; else printf ','; fi
		printf '"%s"' "$rest"
	done
}

# progname prints the program name of pid: its executable's file name, else
# argv[0]'s.
progname() {
	x=$(readlink "$proc/$1/exe" 2>/dev/null) || x=""
	if [ -z "$x" ]; then
		x=$(od -An -v -tx1 "$proc/$1/cmdline" 2>/dev/null | awk -v mode=argv "$awkprog" | sed -n '1s/^P//p') || x=""
	fi
	x=${x% (deleted)}
	printf '%s' "${x##*/}"
}

# libs prints the shared library files pid maps, as JSON array members.
libs() {
	exe=$1
	first=1
	awk '$6 ~ /^\// { p = $6; for (i = 7; i <= NF; i++) p = p " " $i; print p }' "$proc/$2/maps" 2>/dev/null | sort -u | while IFS= read -r p; do
		f=${p% (deleted)}
		case ${f##*/} in
		*.so | *.so.*) ;;
		*) continue ;;
		esac
		[ "$f" = "$exe" ] && continue
		if [ $first = 1 ]; then first=0; else printf ','; fi
		if [ "$f" != "$p" ]; then
			printf '{"path":%s,"sha256":null,"deleted":true}' "$(jstr "$f")"
			continue
		fi
		h=$(sha "$f")
		if [ -n "$h" ]; then
			printf '{"path":%s,"sha256":"%s"}' "$(jstr "$f")" "$h"
		else
			printf '{"path":%s,"sha256":null,"error":"cannot read the file"}' "$(jstr "$f")"
		fi
	done
}

# files prints the model files (*.gguf) pid maps, with their sizes, as JSON
# array members.
files() {
	first=1
	awk '$6 ~ /^\// { p = $6; for (i = 7; i <= NF; i++) p = p " " $i; print p }' "$proc/$1/maps" 2>/dev/null | sort -u | while IFS= read -r f; do
		case $f in
		*.gguf) ;;
		*) continue ;;
		esac
		if [ $first = 1 ]; then first=0; else printf ','; fi
		# the size is ls's fifth field, before the name, so the name's
		# characters do not matter; wc -c would read a model of many GB
		# shellcheck disable=SC2012
		size=$(ls -lLn -- "$f" 2>/dev/null | awk '{ print $5 }')
		case $size in
		'' | *[!0-9]*) size=null ;;
		esac
		printf '{"path":%s,"size":%s}' "$(jstr "$f")" "$size"
	done
}

# one prints the JSON object of pid.
one() {
	pid=$1
	exe=$(readlink "$proc/$pid/exe" 2>/dev/null) || exe=""
	exe=${exe% (deleted)}
	printf '{"pid":%s,"exe":%s,' "$pid" "$(jstr "$exe")"
	h=$(sha "$proc/$pid/exe")
	if [ -n "$h" ]; then
		printf '"exe_sha256":"%s",' "$h"
	else
		printf '"exe_sha256":null,"exe_error":"cannot read %s/%s/exe (run as the process user or root)",' "$proc" "$pid"
	fi
	printf '"argv":[%s],' "$(nulstrings argv "$proc/$pid/cmdline")"
	if [ -r "$proc/$pid/environ" ] && od -An -tx1 "$proc/$pid/environ" >/dev/null 2>&1; then
		printf '"env":[%s],' "$(nulstrings env "$proc/$pid/environ")"
	else
		printf '"env":null,"env_error":"cannot read %s/%s/environ (run as the process user or root)",' "$proc" "$pid"
	fi
	if cat "$proc/$pid/maps" >/dev/null 2>&1; then
		printf '"libs":[%s],' "$(libs "$exe" "$pid")"
		printf '"files":[%s]}' "$(files "$pid")"
	else
		# not an empty list: two empty lists would compare equal
		printf '"libs":null,"files":null,"maps_error":"cannot read %s/%s/maps (run as the process user or root)"}' "$proc" "$pid"
	fi
}

if [ -n "$pattern" ]; then
	set --
	for d in "$proc"/[0-9]*; do
		p=${d##*/}
		[ "$p" = "$$" ] && continue
		# /proc files have size 0: read a byte to tell a kernel thread
		[ -n "$(od -An -tx1 -N1 "$d/cmdline" 2>/dev/null)" ] || continue
		# shellcheck disable=SC2254
		case $(progname "$p") in
		$pattern) set -- "$@" "$p" ;;
		esac
	done
fi
for p in "$@"; do
	case $p in
	'' | *[!0-9]*)
		echo "capture-proc.sh: $p is not a process id" >&2
		exit 2
		;;
	esac
	if [ ! -d "$proc/$p" ]; then
		echo "capture-proc.sh: no process $p" >&2
		exit 1
	fi
done

printf '{"format":"twin-node-capture/1","label":%s,"salt_id":"%s","captured_at":"%s","processes":[' "$(jstr "$label")" "$saltid" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
first=1
for p in "$@"; do
	if [ $first = 1 ]; then first=0; else printf ','; fi
	one "$p"
done
printf ']}\n'
