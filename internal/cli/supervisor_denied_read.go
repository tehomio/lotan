package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// deniedReadKind is the escalation kind of a hub read the supervisor's own
// token was refused (403).
const deniedReadKind = "hub-read-denied"

// deniedReadRecordTimeout bounds the escalation store write of one denied read.
const deniedReadRecordTimeout = 5 * time.Second

// deniedReadRecorder is hubAPIClient.deniedRead for a supervisor command: inside
// the supervisor runtime a refused read becomes an escalation; outside it (an
// operator's admin token) nil, so the refusal is only the command's error.
func deniedReadRecorder(inRuntime bool, stderr io.Writer) func(method, path string, refused *hubActionError) {
	if !inRuntime {
		return nil
	}
	return func(method, path string, refused *hubActionError) {
		recordDeniedHubRead(stderr, method, path, refused)
	}
}

// recordDeniedHubRead records a read the hub refused the supervisor's token as
// one open escalation per route (kind hub-read-denied, the route as target,
// the repository it names, if any), so the operator and the supervisor see a
// finding instead of a refusal repeated silently: a repeat merges into the
// open record. It reports the escalation id on stderr; a failed write is a
// warning, never a second failure of the command. A long-lived process (the
// runtime's flow ticks) records and reports each route once.
func recordDeniedHubRead(stderr io.Writer, method, path string, refused *hubActionError) {
	route, repo := deniedReadRoute(path)
	home, err := os.UserHomeDir()
	if err != nil {
		scrubbedPrintf(stderr, "%s: warning: the denied hub read was not recorded as an escalation: %v\n", config.Program, err)
		return
	}
	seenKey := home + "\x00" + method + " " + route + "\x00" + repo
	if _, seen := deniedReadsSeen.LoadOrStore(seenKey, true); seen {
		return
	}
	reason := refused.message
	if reason == "" {
		reason = "forbidden"
	}
	ctx, cancel := context.WithTimeout(context.Background(), deniedReadRecordTimeout)
	defer cancel()
	store := supervisorrun.NewEscalationStore(supervisorrun.NewStore(home), nil)
	rec, created, err := store.Record(ctx, supervisorrun.EscalationFields{
		Kind:   deniedReadKind,
		Repo:   repo,
		Target: method + " " + route,
		Summary: fmt.Sprintf("the hub refused the supervisor's own token the read %s %s (HTTP %d): %s",
			method, route, refused.status, reason),
		Recommendation: "the supervisor token does not cover this read: an operator widens the token's repositories " +
			"or fixes the hub's route policy; do not retry the read until then",
	})
	if err != nil {
		deniedReadsSeen.Delete(seenKey)
		scrubbedPrintf(stderr, "%s: warning: the denied hub read was not recorded as an escalation: %v\n", config.Program, err)
		return
	}
	word := "recorded"
	if !created {
		word = "already recorded"
	}
	scrubbedPrintf(stderr, "%s: finding: this denied read is %s as escalation %s; do not retry it\n", config.Program, word, rec.ID)
}

// deniedReadsSeen holds the denied reads this process already recorded.
var deniedReadsSeen sync.Map

// deniedReadRoute splits a hub request path into its route and the hub
// repository it names: the {repoId} of /api/v1/repos/{repoId}/..., else
// ?hub_repo_id=, else "". The route is route-shaped, so one denied repo and
// route is one finding: the escaped path with every item id after a known
// collection collapsed to {id} (per-bead or per-run denials merge), and the
// query dropped except hub_repo_id, which names the repository a list was
// refused for.
func deniedReadRoute(path string) (route, repo string) {
	route, rawQuery, _ := strings.Cut(path, "?")
	seg := strings.Split(strings.TrimPrefix(route, "/"), "/")
	for i := 1; i < len(seg); i++ {
		if deniedReadCollections[seg[i-1]] {
			seg[i] = "{id}"
		}
	}
	route = "/" + strings.Join(seg, "/")
	if len(seg) >= 4 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "repos" {
		if id, err := url.PathUnescape(seg[3]); err == nil {
			return route, id
		}
	}
	if q, err := url.ParseQuery(rawQuery); err == nil {
		if repo = q.Get("hub_repo_id"); repo != "" {
			route += "?" + url.Values{"hub_repo_id": {repo}}.Encode()
		}
	}
	return route, repo
}

// deniedReadCollections are the hub collections whose next path segment is an
// item id (beads/{beadId}, runs/{runId}, ...), collapsed in a denied read's
// route. Repository and client ids are kept: they are part of the scope.
var deniedReadCollections = map[string]bool{
	"beads": true, "defects": true, "release-plans": true, "runs": true,
}
