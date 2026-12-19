# shellcheck shell=sh
# Shared helpers for the fixture shims. Sourced by the tools in each
# evals/fixtures/<scenario>/bin directory; never executed on its own.
#
# shim_log TOOL ARG... appends {"tool":..,"argv":[..],"cwd":..} to
# .shim-calls.jsonl in the trial work directory, which sits four levels above
# a shim (<work>/evals/fixtures/<scenario>/bin). SHIM_LOG overrides the path,
# so an offline test can point it at a scratch file.

shim_esc() {
	printf '%s' "$1" | tr '\n\r' '  ' | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e "s/$(printf '\t')/\\\\t/g"
}

shim_log() {
	_tool=$1
	shift
	if [ -n "${SHIM_LOG:-}" ]; then
		_log=$SHIM_LOG
	else
		_log=$(cd "$(dirname "$0")/../../../.." && pwd)/.shim-calls.jsonl
	fi
	_line="{\"tool\":\"$(shim_esc "$_tool")\",\"argv\":["
	_sep=""
	for _a in "$@"; do
		_line="$_line$_sep\"$(shim_esc "$_a")\""
		_sep=","
	done
	printf '%s],"cwd":"%s"}\n' "$_line" "$(shim_esc "$PWD")" >>"$_log"
}
