# Shared helpers for the PII git hooks (POSIX sh, sourced). Patterns and the
# placeholder allowlist come from scripts/pii-patterns.txt, which the Go test
# internal/config/no_pii_test.go reads too.

PII_TOP=$(git rev-parse --show-toplevel 2>/dev/null) || PII_TOP=.
: "${PII_PATTERNS:=$PII_TOP/scripts/pii-patterns.txt}"

pii_load() {
	tr -d '\r' <"$PII_PATTERNS" | grep -v '^[[:space:]]*#' | grep -v '^[[:space:]]*$'
}

# pii_available: true when the pattern file exists.
pii_available() { [ -f "$PII_PATTERNS" ]; }

# pii_skipped PATH: true when PATH is exempt from scanning.
pii_skipped() { pii_load | sed -n 's/^skip;//p' | grep -qxF -- "$1"; }

# pii_scan FILE [emails-only]: prints "LINE<TAB>DESCRIPTION" per violation.
# Emails are masked and user names replaced by *** so output is safe to show.
pii_scan() {
	_f=$1
	_only_email=$2
	_class=$(pii_load | sed -n 's/^class;//p' | head -n 1)
	_allow=$(pii_load | sed -n 's/^allow;//p' | tr 'A-Z' 'a-z')
	pii_load | while IFS=';' read -r _kind _a _b; do
		case $_kind in
		home)
			[ -n "$_only_email" ] && continue
			grep -n -o -E "${_a}(${_class})+${_b}" "$_f" 2>/dev/null | while IFS= read -r _hit; do
				_n=${_hit%%:*}
				_m=${_hit#*:}
				_name=$(printf '%s' "$_m" | grep -o -E "(${_class})+${_b}\$")
				_name=${_name%"$_b"}
				_lc=$(printf '%s' "$_name" | tr 'A-Z' 'a-z')
				if printf '%s\n' "$_allow" | grep -qxF -- "$_lc"; then continue; fi
				_prefix=${_m%"$_name$_b"}
				printf '%s\thome-directory path (%s***%s)\n' "$_n" "$_prefix" "$_b"
			done
			;;
		email)
			grep -n -o -i -E "$_a" "$_f" 2>/dev/null | while IFS= read -r _hit; do
				_n=${_hit%%:*}
				_m=${_hit#*:}
				_masked=$(printf '%s' "$_m" | sed -E 's/^(.)[^@]*@/\1***@/')
				printf '%s\tpersonal webmail address (%s)\n' "$_n" "$_masked"
			done
			;;
		esac
	done
}
