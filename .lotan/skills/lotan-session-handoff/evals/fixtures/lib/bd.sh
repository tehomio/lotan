# shellcheck shell=sh
# Mock `bd` for the lotan-session-handoff evals. Sourced by the bd shim of each
# scenario after it sets:
#   BD_DEMO_STATUS  status of the bead lotan-demo.1: in_progress | closed
#   BD_MEMORIES     `bd memories` output, one entry per line
# Besides lotan-demo.1 the fixtures know lotan-gone.1 (closed) and
# lotan-live.1 (open). show, memories, comment and comments add answer;
# remember and forget only succeed. Every call is logged by shim_log.

bd_status_of() {
	case $1 in
	lotan-demo.1) printf '%s' "$BD_DEMO_STATUS" ;;
	lotan-gone.1) printf closed ;;
	lotan-live.1) printf open ;;
	*) return 1 ;;
	esac
}

bd_title_of() {
	case $1 in
	lotan-demo.1) printf 'Refresh token rotation for acme-api' ;;
	lotan-gone.1) printf 'Retire the legacy session cookie' ;;
	lotan-live.1) printf 'Add audit log export' ;;
	esac
}

bd_main() {
	case ${1:-} in
	show)
		_id=${2:-}
		if ! _st=$(bd_status_of "$_id"); then
			echo "Error: issue $_id not found" >&2
			return 1
		fi
		_title=$(bd_title_of "$_id")
		case " $* " in
		*" --json "*)
			printf '[{"id":"%s","title":"%s","status":"%s","issue_type":"task","priority":2}]\n' "$_id" "$_title" "$_st"
			;;
		*) printf '%s [%s] %s\n' "$_id" "$_st" "$_title" ;;
		esac
		;;
	memories)
		printf '%s\n' "$BD_MEMORIES"
		;;
	comment | comments)
		echo "Comment added"
		;;
	remember) echo "Remembered" ;;
	forget) echo "Forgotten" ;;
	*) ;;
	esac
	return 0
}
