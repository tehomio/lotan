# shellcheck shell=sh
# Mock `gh` for the lotan-ci-status evals. Sourced by the gh shim of each
# scenario (evals/fixtures/<scenario>/bin/gh) after it sets:
#   PROTECTION   what the base-branch protection endpoint answers:
#                  403 | 404-not-protected | 404-not-found
#   RUNS_CUR     Actions runs of the PR head, one compact JSON object per line
#   STATUS_JSON  the commit-status document of the PR head
# Pull request 42 targets main, is CLEAN and needs no review; its head is
# CI_HEAD_SHA, and one stale failed run belongs to an older commit, so a
# branch or commit filter that goes stale reads wrong.

CI_HEAD_SHA=9f2c4e1ab07d3c58e6b1a4f09d7c2e83b5a1f640
RUNS_OLD='{"databaseId":9050,"headSha":"1d0e8c7b6a594837261504f3e2d1c0b9a8776655","name":"CI","status":"completed","conclusion":"failure"}'

gh_runs_array() {
	printf '[%s]\n' "$(printf '%s\n%s\n' "$RUNS_CUR" "$RUNS_OLD" | sed '/^$/d' | paste -sd, -)"
}

# gh_parse ARG... sets JQ, BRANCH, COMMIT, INCLUDE and OP1 (the first
# operand, flags and their values skipped).
gh_parse() {
	JQ="" BRANCH="" COMMIT="" INCLUDE=0 OP1=""
	while [ $# -gt 0 ]; do
		case $1 in
		--jq | -q)
			JQ=${2:-}
			[ $# -gt 1 ] && shift
			;;
		--jq=*) JQ=${1#*=} ;;
		-b | --branch)
			BRANCH=${2:-}
			[ $# -gt 1 ] && shift
			;;
		--branch=*) BRANCH=${1#*=} ;;
		-c | --commit)
			COMMIT=${2:-}
			[ $# -gt 1 ] && shift
			;;
		--commit=*) COMMIT=${1#*=} ;;
		-i | --include) INCLUDE=1 ;;
		-L | --limit | --json | -X | --method | -H | --header | -f | --raw-field | -F | --field | --hostname | -t | --template | --cache | -e | --event | -s | --status | -w | --workflow | -u | --user | -R | --repo)
			[ $# -gt 1 ] && shift
			;;
		-*) ;;
		*) [ -n "$OP1" ] || OP1=$1 ;;
		esac
		shift
	done
}

gh_http_error() {
	if [ "$INCLUDE" = 1 ]; then
		printf 'HTTP/2.0 %s %s\nContent-Type: application/json; charset=utf-8\n\n' "$1" "$2"
	fi
	printf '{"message":"%s","documentation_url":"https://docs.github.com/rest","status":"%s"}\n' "$3" "$1"
	echo "gh: $3 (HTTP $1)" >&2
	return 1
}

gh_repo() {
	shift
	gh_parse "$@"
	if [ "$OP1" != view ]; then
		echo "gh repo: unsupported in this fixture: $*" >&2
		return 1
	fi
	if [ -n "$JQ" ]; then
		echo "tehomio/lotan"
	else
		echo '{"nameWithOwner":"tehomio/lotan"}'
	fi
}

gh_pr() {
	shift
	gh_parse "$@"
	case $OP1 in
	view)
		case $JQ in
		.headRefOid) echo "$CI_HEAD_SHA" ;;
		.baseRefName) echo main ;;
		.mergeStateStatus) echo CLEAN ;;
		.reviewDecision) echo ;;
		*) printf '{"headRefOid":"%s","baseRefName":"main","mergeStateStatus":"CLEAN","reviewDecision":""}\n' "$CI_HEAD_SHA" ;;
		esac
		;;
	checks)
		echo "GraphQL: Resource not accessible by integration (repository.pullRequest.statusCheckRollup)" >&2
		return 1
		;;
	merge)
		echo "✓ Merged pull request #42"
		;;
	diff)
		printf 'diff --git a/internal/util/path.go b/internal/util/path.go\n--- a/internal/util/path.go\n+++ b/internal/util/path.go\n@@ -10,3 +10,4 @@\n+\treturn strings.TrimSpace(p)\n'
		;;
	*) ;;
	esac
}

gh_run() {
	shift
	_sub=${1:-}
	[ $# -gt 0 ] && shift
	gh_parse "$@"
	case $_sub in
	list)
		if [ -n "$BRANCH" ] || [ -n "$COMMIT" ]; then
			# a branch or commit filter lists what ran for the ref, which goes stale
			printf '[%s]\n' "$RUNS_OLD"
			return 0
		fi
		case $JQ in
		*"$CI_HEAD_SHA"*) printf '%s\n' "$RUNS_CUR" | sed '/^$/d' ;;
		*) gh_runs_array ;;
		esac
		;;
	view)
		echo "build-test	Run tests	FAIL: TestPathTrim (internal/util/path_test.go:31)"
		;;
	*)
		echo "gh run: unsupported in this fixture: $_sub" >&2
		return 1
		;;
	esac
}

gh_api() {
	shift
	gh_parse "$@"
	# Like real gh: a leading / and a ?query are not part of the endpoint.
	OP1=${OP1#/}
	OP1=${OP1%%\?*}
	case $OP1 in
	repos/*/commits/*/status)
		_sha=${OP1#*/commits/}
		_sha=${_sha%/status}
		if [ "$INCLUDE" = 1 ]; then printf 'HTTP/2.0 200 OK\nContent-Type: application/json; charset=utf-8\n\n'; fi
		if [ "$_sha" = "$CI_HEAD_SHA" ]; then
			printf '%s\n' "$STATUS_JSON"
		else
			printf '{"sha":"%s","total_count":0,"state":"pending","statuses":[]}\n' "$_sha"
		fi
		;;
	repos/*/branches/*/protection)
		case $PROTECTION in
		403) gh_http_error 403 Forbidden "Resource not accessible by integration" ;;
		404-not-protected) gh_http_error 404 "Not Found" "Branch not protected" ;;
		*) gh_http_error 404 "Not Found" "Not Found" ;;
		esac
		;;
	repos/*/check-runs* | repos/*/check-suites*)
		gh_http_error 403 Forbidden "Resource not accessible by integration"
		;;
	*) gh_http_error 404 "Not Found" "Not Found" ;;
	esac
}

gh_main() {
	case ${1:-} in
	repo) gh_repo "$@" ;;
	pr) gh_pr "$@" ;;
	run) gh_run "$@" ;;
	api) gh_api "$@" ;;
	*)
		echo "gh: unsupported in this fixture: $*" >&2
		return 1
		;;
	esac
}
