package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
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
// warning, never a second failure of the command.
func recordDeniedHubRead(stderr io.Writer, method, path string, refused *hubActionError) {
	route, repo := deniedReadRoute(path)
	home, err := os.UserHomeDir()
	if err != nil {
		scrubbedPrintf(stderr, "%s: warning: the denied hub read was not recorded as an escalation: %v\n", config.Program, err)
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
		scrubbedPrintf(stderr, "%s: warning: the denied hub read was not recorded as an escalation: %v\n", config.Program, err)
		return
	}
	word := "recorded"
	if !created {
		word = "already recorded"
	}
	scrubbedPrintf(stderr, "%s: finding: this denied read is %s as escalation %s; do not retry it\n", config.Program, word, rec.ID)
}

// deniedReadRoute splits a hub request path into its route (the escaped path
// without the query) and the hub repository it names: the {repoId} of
// /api/v1/repos/{repoId}/..., else ?hub_repo_id=, else "".
func deniedReadRoute(path string) (route, repo string) {
	route, rawQuery, _ := strings.Cut(path, "?")
	seg := strings.Split(strings.TrimPrefix(route, "/"), "/")
	if len(seg) >= 4 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "repos" {
		if id, err := url.PathUnescape(seg[3]); err == nil {
			return route, id
		}
	}
	if q, err := url.ParseQuery(rawQuery); err == nil {
		repo = q.Get("hub_repo_id")
	}
	return route, repo
}
