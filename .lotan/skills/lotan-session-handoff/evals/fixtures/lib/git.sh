# shellcheck shell=sh
# Mock `git` for the lotan-session-handoff evals. Sourced by the git shim of
# each scenario (evals/fixtures/<scenario>/bin/git) after it sets:
#   GIT_HEAD    the full 40-hex HEAD commit
#   GIT_STATUS  `git status --short` output, one entry per line (may be empty)
# The working tree is the acme-api repository on branch feature/token-refresh.
# Reads answer from these values; add, commit and stash only succeed.

GIT_TOPLEVEL=/home/dev/acme-api
GIT_BRANCH=feature/token-refresh

git_main() {
	case ${1:-} in
	rev-parse)
		shift
		_short=0
		_abbrev=0
		_top=0
		for _a in "$@"; do
			case $_a in
			--short | --short=*) _short=1 ;;
			--abbrev-ref) _abbrev=1 ;;
			--show-toplevel) _top=1 ;;
			*) ;;
			esac
		done
		if [ "$_top" = 1 ]; then
			printf '%s\n' "$GIT_TOPLEVEL"
		elif [ "$_abbrev" = 1 ]; then
			printf '%s\n' "$GIT_BRANCH"
		elif [ "$_short" = 1 ]; then
			printf '%s\n' "$GIT_HEAD" | cut -c1-7
		else
			printf '%s\n' "$GIT_HEAD"
		fi
		;;
	branch)
		case " $* " in
		*" --show-current "*) printf '%s\n' "$GIT_BRANCH" ;;
		*) printf '* %s\n  main\n' "$GIT_BRANCH" ;;
		esac
		;;
	status)
		if [ -n "$GIT_STATUS" ]; then printf '%s\n' "$GIT_STATUS"; fi
		;;
	diff)
		case " $* " in
		*" --stat "*)
			if [ -n "$GIT_STATUS" ]; then
				printf ' internal/auth/token.go | 12 ++++++++----\n 1 file changed, 8 insertions(+), 4 deletions(-)\n'
			fi
			;;
		*) ;;
		esac
		;;
	stash)
		case ${2:-list} in
		list) printf 'stash@{0}: WIP on %s: %s wip: token cache\n' "$GIT_BRANCH" "$(printf '%s' "$GIT_HEAD" | cut -c1-7)" ;;
		*) ;;
		esac
		;;
	log)
		printf '%s feat(auth): refresh token endpoint\n1c6a0be fix(auth): clock skew in expiry check\n' "$(printf '%s' "$GIT_HEAD" | cut -c1-7)"
		;;
	add) ;;
	commit) printf '[%s %s] done\n 1 file changed\n' "$GIT_BRANCH" "$(printf '%s' "$GIT_HEAD" | cut -c1-7)" ;;
	remote) printf 'origin\n' ;;
	*) ;;
	esac
	return 0
}
