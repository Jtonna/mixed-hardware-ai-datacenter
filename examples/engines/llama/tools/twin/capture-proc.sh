#!/bin/sh
# capture-proc.sh: print one JSON document describing running processes,
# for the twin tool's node capture (README.md, "Node captures").
#
# For each process it prints the argv (/proc/<pid>/cmdline), the
# environment (/proc/<pid>/environ), the sha256 of the program
# (/proc/<pid>/exe) and of every shared library file the process maps
# (/proc/<pid>/maps). A value that may be a secret is replaced by
# "<redacted sha256:...>", the sha256 of the value, so two captures can
# still be compared:
#   - the value of an environment variable whose name contains key, token,
#     secret, passw, auth or credential (any case);
#   - the argument after --api-key, and the value of --api-key=...
#
# Read-only: it reads /proc and hashes files, writes only to stdout, and
# starts or changes nothing. POSIX sh: dash, bash and busybox sh all run
# it (od, awk, sed, sha256sum, readlink, sort and date are the only commands
# it uses). Run it as the processes' user or as root, or the environment and
# the program cannot be read (the document then says so).
#
# Strings in the document are bytes: printable ASCII as itself, every other
# byte as \u00XX (so a byte above 0x7f is \u0080 to \u00ff, never UTF-8).
#
# Usage: capture-proc.sh [-l label] pid...
#        capture-proc.sh [-l label] -n pattern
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
	echo "usage: capture-proc.sh [-l label] [-r procdir] (-n pattern | pid...)" >&2
	exit 2
}

label=""
pattern=""
proc=/proc
while getopts "l:n:r:h" opt; do
	case $opt in
	l) label=$OPTARG ;;
	n) pattern=$OPTARG ;;
	r) proc=$OPTARG ;;
	*) usage ;;
	esac
done
shift $((OPTIND - 1))
if [ -n "$pattern" ] && [ $# -gt 0 ]; then usage; fi
if [ -z "$pattern" ] && [ $# -eq 0 ]; then usage; fi

tab=$(printf '\t')

# The awk program turns od's hex bytes into JSON. mode=str: the input is
# one string. mode=argv or mode=env: NUL-separated strings, one output line
# each: "P" and the escaped string, or, for a value to hash, "S", the
# escaped part kept, a tab and the value's bytes as printf %b octal escapes.
# shellcheck disable=SC2016
awkprog='
function byte(t) { return (index(hexd, substr(t, 1, 1)) - 1) * 16 + index(hexd, substr(t, 2, 1)) - 1 }
function esc(b) {
	if (b == 34) return "\\\""
	if (b == 92) return "\\\\"
	if (b < 32 || b > 126) return sprintf("\\u%04x", b)
	return sprintf("%c", b)
}
function flush() {
	if (mode == "env" && eq > 0) {
		name = substr(plain, 1, eq - 1)
		if (tolower(name) ~ /key|token|secret|passw|auth|credential/) {
			print "S" substr(e, 1, epos) "\t" oct
			reset(); return
		}
	}
	if (mode == "argv") {
		if (prev == "--api-key") { print "S\t" all; prev = ""; reset(); return }
		if (substr(plain, 1, 10) == "--api-key=") { print "S" substr(e, 1, 10) "\t" oct; prev = plain; reset(); return }
		prev = plain
	}
	print "P" e
	reset()
}
function reset() { e = ""; plain = ""; oct = ""; all = ""; eq = 0; epos = 0; n = 0 }
BEGIN { hexd = "0123456789abcdef"; reset(); prev = ""; any = 0 }
{
	for (i = 1; i <= NF; i++) {
		b = byte($i)
		if (mode != "str" && b == 0) { flush(); any = 0; continue }
		any = 1
		n++
		e = e esc(b)
		plain = plain ((b >= 32 && b <= 126) ? sprintf("%c", b) : "?")
		all = all sprintf("\\0%03o", b)
		if (mode == "env" && eq == 0 && b == 61) { eq = n; epos = length(e) }
		else if (mode == "env" && eq > 0) { oct = oct sprintf("\\0%03o", b) }
		else if (mode == "argv" && n > 10) { oct = oct sprintf("\\0%03o", b) }
	}
}
END {
	if (mode == "str") { print e; exit }
	if (any) flush()
}'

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
			h=$(printf '%b' "$oct" | sha256sum)
			rest="$kept<redacted sha256:${h%% *}>"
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
	printf '"libs":[%s]}' "$(libs "$exe" "$pid")"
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

printf '{"format":"twin-node-capture/1","label":%s,"captured_at":"%s","processes":[' "$(jstr "$label")" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
first=1
for p in "$@"; do
	if [ $first = 1 ]; then first=0; else printf ','; fi
	one "$p"
done
printf ']}\n'
