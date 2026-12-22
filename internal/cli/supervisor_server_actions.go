package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/term"
)

// The server-backed supervisor action verbs: every one is a thin client of the
// hub's supervisor action API (internal/hubserver/supervisor_actions.go), which
// owns the tracker, forge, deploy and audit effects. Nothing here touches a
// local repository, bd, gh or Vault.
const (
	supervisorBeadVerb         = "bead"
	supervisorPRVerb           = "pr"
	supervisorDeployVerb       = "deploy"
	supervisorReleaseTrainVerb = "release-train"
	supervisorBranchVerb       = "branch"
	supervisorAuditVerb        = "audit"

	// supervisorActionTimeout bounds one action call; a trusted deploy can
	// run for minutes.
	supervisorActionTimeout = 15 * time.Minute
	// supervisorActionReadCap caps one hub reply.
	supervisorActionReadCap = 8 << 20
)

// isSupervisorServerAction reports whether `supervisor <argv...>` is one of the
// server-backed action verbs. `deploy` is also the name of a built-in plugin
// whose bare form prints its configuration, so only `deploy run` is an action.
func isSupervisorServerAction(argv []string) bool {
	switch argv[0] {
	case supervisorBeadVerb, supervisorPRVerb, supervisorReleaseTrainVerb, supervisorBranchVerb, supervisorAuditVerb:
		return true
	case supervisorDeployVerb:
		return len(argv) > 1 && argv[1] == "run"
	}
	return false
}

// supervisorServerActionUsage is the usage line of every action verb, after
// "lotan supervisor ".
var supervisorServerActionUsage = []string{
	"bead create --hub-repo R --title T [--description D] [--type T] [--priority N] [--label L] [--parent ID] [--blocked-by ID] [--target-host H] [--target-tag T] [--drain [--drain-note N]] [--json]",
	"bead update --hub-repo R [--add-label L] [--remove-label L] [--note N] [--block REASON | --release REASON] [--dep ID[:blocks|parent-child]] [--json] BEAD_ID",
	"bead close --hub-repo R --reason TEXT [--json] BEAD_ID",
	"bead unblock --hub-repo R --reason TEXT [--approval ID] [--json] BEAD_ID",
	"pr list --hub-repo R [--held | --deps] [--json]",
	"pr merge --hub-repo R --head-sha SHA [--method squash|merge|rebase] [--bead ID] [--override] [--json] NUMBER",
	"pr update-branch --hub-repo R [--head-sha SHA] [--json] NUMBER",
	"pr closeout --hub-repo R [--head-sha SHA] [--json] NUMBER",
	"deploy run --hub-repo R --adapter A [--bead ID] [--changed-file PATH] [--approval ID] [--json]",
	"release-train status|open|hold --hub-repo R [--note N | --deploy-hold[=false] --release-hold[=false] --patch-only --reason TEXT] [--json]",
	"branch reset --client CLIENT_ID --branch B [--base-ref REF] --reason TEXT [--override] [--json]",
	"audit [--hub-repo R] [--action A] [--since RFC3339] [--limit N] [--json]",
}

// serverAction is one hub request and how its reply reads as text.
type serverAction struct {
	method, path string
	body         any
	render       func(raw []byte) string
}

// hubActionError is a hub refusal: a non-2xx reply.
type hubActionError struct {
	status  int
	code    string
	message string
	body    []byte
}

func (e *hubActionError) Error() string {
	msg := e.message
	if msg == "" {
		msg = http.StatusText(e.status)
	}
	if e.code == "" {
		return fmt.Sprintf("hub refused (HTTP %d): %s", e.status, msg)
	}
	return fmt.Sprintf("hub refused (HTTP %d, %s): %s", e.status, e.code, msg)
}

// call sends one action request and returns the 2xx reply body. A non-2xx reply
// is a *hubActionError carrying the hub's error document.
func (h *hubAPIClient) call(ctx context.Context, a serverAction) ([]byte, error) {
	var rd io.Reader
	if a.body != nil {
		b, err := json.Marshal(a.body)
		if err != nil {
			return nil, errors.New("encoding hub request failed")
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, a.method, h.base+a.path, rd)
	if err != nil {
		return nil, errors.New("building hub request failed")
	}
	req.Header.Set("Accept", "application/json")
	if a.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if h.token != nil {
		if t := h.token(); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
	}
	resp, err := h.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hub %s %s: %w", a.method, a.path, err) // *url.Error carries the URL, never the token
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, supervisorActionReadCap))
	if err != nil {
		return nil, fmt.Errorf("hub %s %s: %w", a.method, a.path, err)
	}
	if resp.StatusCode/100 != 2 {
		he := &hubActionError{status: resp.StatusCode, body: data}
		var doc struct{ Error, Message string }
		if json.Unmarshal(data, &doc) == nil {
			he.code, he.message = doc.Error, doc.Message
		}
		return nil, he
	}
	return data, nil
}

// newSupervisorActionClient is the hub client the action verbs use, built from
// the user-global [server] table and its admin token. A package var so tests
// need no further seam than HOME.
var newSupervisorActionClient = func() (*hubAPIClient, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	server, err := config.LoadServer(home)
	if err != nil {
		return nil, err
	}
	if !server.Enabled {
		return nil, errors.New("[server] is not enabled: supervisor actions run on lotan-server")
	}
	base, err := supervisorHubURL(server.Address)
	if err != nil {
		return nil, err
	}
	// Fail closed on an unreadable or unsafe token file rather than sending
	// the request unauthenticated.
	token, err := readHubToken(hubAdminTokenFile(server, ""))
	if err != nil {
		return nil, err
	}
	return &hubAPIClient{
		base:  base,
		token: func() string { return token },
		// Redirects are never followed, so the bearer token cannot travel
		// to another host.
		http: netutil.NewHTTPClient(supervisorActionTimeout, true),
	}, nil
}

// actionBuilder declares a verb's flags on fs and returns the function that
// builds its request once fs is parsed; its error is a usage error.
type actionBuilder func(fs *pflag.FlagSet) func() (serverAction, error)

// supervisorActionBuilders is every action verb by "<verb> <sub>".
var supervisorActionBuilders = map[string]actionBuilder{
	"bead create":          buildBeadCreate,
	"bead update":          buildBeadUpdate,
	"bead close":           buildBeadClose,
	"bead unblock":         buildBeadUnblock,
	"pr list":              buildPRList,
	"pr merge":             buildPRMerge,
	"pr update-branch":     buildPRUpdateBranch,
	"pr closeout":          buildPRCloseout,
	"deploy run":           buildDeployRun,
	"release-train status": buildReleaseTrainStatus,
	"release-train open":   buildReleaseTrainOpen,
	"release-train hold":   buildReleaseTrainHold,
	"branch reset":         buildBranchReset,
	"audit":                buildAudit,
}

// runSupervisorServerAction implements the server-backed action verbs:
// `supervisor bead|pr|deploy|release-train|branch ... SUB` and `supervisor
// audit`. Success prints a one-line summary, or with --json the hub's reply
// document. A hub refusal or failure exits 1 with the hub's reason on stderr
// (and, with --json, its error document on stdout); a malformed command exits 2.
func runSupervisorServerAction(verb string, argv []string, opts options, stdout, stderr io.Writer) int {
	key := verb
	if verb != supervisorAuditVerb {
		if len(argv) > 0 && (argv[0] == "-h" || argv[0] == "--help") {
			out := newCommandWriter(stdout)
			supervisorUsage(out)
			if out.failed() {
				return exitUsage
			}
			return exitOK
		}
		if len(argv) == 0 || strings.HasPrefix(argv[0], "-") {
			return refuseUsage(stderr, fmt.Sprintf("supervisor %s needs a subcommand", verb), supervisorUsage)
		}
		key = verb + " " + argv[0]
		argv = argv[1:]
	}
	build, ok := supervisorActionBuilders[key]
	if !ok {
		return refuseUsage(stderr, fmt.Sprintf("unknown supervisor subcommand %q", key), supervisorUsage)
	}
	asJSON := opts.json
	fs := newSubcommandFlags(supervisorSubcommand + " " + key)
	fs.BoolVar(&asJSON, "json", opts.json, "print the hub's JSON reply")
	finish := build(fs)
	if code, ok := parseSubcommand(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	act, err := finish()
	if err != nil {
		return refuseUsage(stderr, fmt.Sprintf("supervisor %s: %v", key, err), supervisorUsage)
	}
	fail := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: supervisor %s: %s\n", config.Program, key, fmt.Sprintf(format, args...))
		return exitHubRefused
	}
	hub, err := newSupervisorActionClient()
	if err != nil {
		return fail("%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorActionTimeout)
	defer cancel()
	raw, err := hub.call(ctx, act)
	var refused *hubActionError
	if errors.As(err, &refused) {
		if asJSON {
			printCompactJSON(stdout, refused.body)
		}
		return fail("%v", err)
	}
	if err != nil {
		return fail("%v", err)
	}
	if asJSON {
		if !printCompactJSON(stdout, raw) {
			return fail("the hub replied with an unreadable document")
		}
		return exitOK
	}
	_, _ = fmt.Fprintln(stdout, term.ScrubTerminalText(strings.TrimRight(act.render(raw), "\n")))
	return exitOK
}

// printCompactJSON writes body as one JSON line, reporting whether it was valid
// JSON; anything else is not echoed.
func printCompactJSON(w io.Writer, body []byte) bool {
	var buf bytes.Buffer
	if err := json.Compact(&buf, body); err != nil {
		return false
	}
	_, _ = fmt.Fprintln(w, buf.String())
	return true
}

// ---- flag helpers ----

// hubRepoFlag declares --hub-repo, the canonical hub repository id every
// repository-scoped action names (the global --repo is a local checkout, which
// a server-backed supervisor does not have).
func hubRepoFlag(fs *pflag.FlagSet) *string {
	return fs.String("hub-repo", "", "hub repository id (required)")
}

func requireFlags(pairs ...string) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if strings.TrimSpace(pairs[i+1]) == "" {
			return fmt.Errorf("--%s is required", pairs[i])
		}
	}
	return nil
}

func repoPath(hubRepo string, parts ...string) string {
	p := "/api/v1/repos/" + url.PathEscape(hubRepo)
	for _, s := range parts {
		p += "/" + url.PathEscape(s)
	}
	return p
}

// oneArg returns the single positional argument named what.
func oneArg(fs *pflag.FlagSet, what string) (string, error) {
	if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
		return "", fmt.Errorf("takes exactly one %s", what)
	}
	return fs.Arg(0), nil
}

// prNumber parses a positive pull request number.
func prNumber(s string) (string, error) {
	if n, err := strconv.Atoi(s); err != nil || n <= 0 {
		return "", fmt.Errorf("%q is not a pull request number", s)
	}
	return s, nil
}

func jsonField[T any](raw []byte, field string) (v T) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) == nil {
		_ = json.Unmarshal(m[field], &v)
	}
	return v
}

func decodeInto[T any](raw []byte) (v T) {
	_ = json.Unmarshal(raw, &v)
	return v
}

// ---- beads ----

type beadDoc struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

func buildBeadCreate(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	title := fs.String("title", "", "bead title (required)")
	desc := fs.String("description", "", "bead description")
	issueType := fs.String("type", "", "issue type (task, bug, feature, ...)")
	priority := fs.Int("priority", 0, "priority 0..4")
	labels := fs.StringArray("label", nil, "label to add (repeatable)")
	parent := fs.String("parent", "", "parent bead id")
	blockedBy := fs.StringArray("blocked-by", nil, "bead that blocks this one (repeatable)")
	targetHost := fs.String("target-host", "", "pin the bead to the worker host of that name")
	targetTags := fs.StringArray("target-tag", nil, "worker tag the bead requires (repeatable)")
	drain := fs.Bool("drain", false, "admit the new bead as a shared drain")
	drainNote := fs.String("drain-note", "", "note recorded with the drain")
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo, "title", *title); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		body := map[string]any{"title": *title}
		set := func(k string, v any, on bool) {
			if on {
				body[k] = v
			}
		}
		set("description", *desc, *desc != "")
		set("issueType", *issueType, *issueType != "")
		set("priority", *priority, fs.Changed("priority"))
		set("labels", *labels, len(*labels) > 0)
		set("parent", *parent, *parent != "")
		set("blockedBy", *blockedBy, len(*blockedBy) > 0)
		set("targetHost", *targetHost, *targetHost != "")
		set("targetTags", *targetTags, len(*targetTags) > 0)
		set("drain", *drain, *drain)
		set("drainNote", *drainNote, *drainNote != "")
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "beads"), body: body, render: func(raw []byte) string {
			b := jsonField[beadDoc](raw, "bead")
			out := fmt.Sprintf("created %s: %s", b.ID, b.Title)
			if jsonField[*json.RawMessage](raw, "drain") != nil {
				out += " (drained)"
			}
			return out
		}}, nil
	}
}

func buildBeadUpdate(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	addLabels := fs.StringArray("add-label", nil, "label to add (repeatable)")
	removeLabels := fs.StringArray("remove-label", nil, "label to remove (repeatable)")
	note := fs.String("note", "", "note to append")
	block := fs.String("block", "", "block the bead with this reason")
	release := fs.String("release", "", "return the bead to open with this reason")
	deps := fs.StringArray("dep", nil, "dependency DEPENDS_ON[:blocks|parent-child] (repeatable)")
	return func() (serverAction, error) {
		id, err := oneArg(fs, "BEAD_ID")
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		body := map[string]any{}
		if len(*addLabels) > 0 {
			body["addLabels"] = *addLabels
		}
		if len(*removeLabels) > 0 {
			body["removeLabels"] = *removeLabels
		}
		if *note != "" {
			body["note"] = *note
		}
		if fs.Changed("block") {
			body["block"] = *block
		}
		if fs.Changed("release") {
			body["release"] = *release
		}
		if len(*deps) > 0 {
			var edits []map[string]string
			for _, d := range *deps {
				on, typ, _ := strings.Cut(d, ":")
				if on == "" {
					return serverAction{}, fmt.Errorf("--dep %q names no bead", d)
				}
				if typ == "" {
					typ = "blocks"
				}
				edits = append(edits, map[string]string{"dependsOn": on, "type": typ})
			}
			body["deps"] = edits
		}
		if len(body) == 0 {
			return serverAction{}, errors.New("nothing to update")
		}
		return serverAction{method: http.MethodPatch, path: repoPath(*hubRepo, "beads", id), body: body, render: func(raw []byte) string {
			b := decodeInto[beadDoc](raw)
			return fmt.Sprintf("updated %s (%s)", b.ID, b.Status)
		}}, nil
	}
}

func buildBeadClose(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	reason := fs.String("reason", "", "close reason (required)")
	return func() (serverAction, error) {
		id, err := oneArg(fs, "BEAD_ID")
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("hub-repo", *hubRepo, "reason", *reason); err != nil {
			return serverAction{}, err
		}
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "beads", id, "close"), body: map[string]any{"reason": *reason}, render: func(raw []byte) string {
			return "closed " + id
		}}, nil
	}
}

// buildBeadUnblock is the governed unpark of a blocked / needs-human /
// claim-replication-halted bead (POST .../beads/{id}/unblock).
func buildBeadUnblock(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	reason := fs.String("reason", "", "why the park condition is resolved (required)")
	approval := fs.String("approval", "", "approved approval card targeting a gated (deploy / never_unattended) bead")
	return func() (serverAction, error) {
		id, err := oneArg(fs, "BEAD_ID")
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("hub-repo", *hubRepo, "reason", *reason); err != nil {
			return serverAction{}, err
		}
		body := map[string]any{"reason": *reason}
		if *approval != "" {
			body["approvalId"] = *approval
		}
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "beads", id, "unblock"), body: body, render: func(raw []byte) string {
			var doc struct {
				Status        string   `json:"status"`
				RemovedLabels []string `json:"removedLabels"`
				AbortedLease  string   `json:"abortedLease"`
			}
			_ = json.Unmarshal(raw, &doc)
			out := fmt.Sprintf("unblocked %s (%s)", id, doc.Status)
			if len(doc.RemovedLabels) > 0 {
				out += "; removed " + strings.Join(doc.RemovedLabels, ", ")
			}
			if doc.AbortedLease != "" {
				out += "; aborted lease " + doc.AbortedLease
			}
			return out
		}}, nil
	}
}

// ---- pull requests ----

// prDoc is one PR as the hub renders it in GET /prs and GET /release-train.
type prDoc struct {
	Number         int    `json:"number"`
	Title          string `json:"title"`
	HeadSHA        string `json:"headSha"`
	Classification string `json:"classification"`
	MergeAllowed   bool   `json:"mergeAllowed"`
	BlockedReason  string `json:"blockedReason"`
	ReadyToMerge   bool   `json:"readyToMerge"`
	NotReadyReason string `json:"notReadyReason"`
	DepBumpKind    string `json:"depBumpKind"`
	SyncStatus     string `json:"syncStatus"`
	SyncError      string `json:"syncError"`
}

// extras renders the dependency, readiness and branch-sync facts a PR carries
// when the hub set them.
func (p prDoc) extras() string {
	var s string
	if p.DepBumpKind != "" {
		s += " dep:" + p.DepBumpKind
	}
	if p.NotReadyReason != "" {
		s += " not-ready: " + p.NotReadyReason
	}
	if p.SyncStatus != "" {
		s += " sync: " + p.SyncStatus
		if p.SyncError != "" {
			s += " (" + p.SyncError + ")"
		}
	}
	return s
}

func buildPRList(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	held := fs.Bool("held", false, "only held, human-gated PRs")
	deps := fs.Bool("deps", false, "only pending dependency-update PRs")
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		if *held && *deps {
			return serverAction{}, errors.New("--held and --deps are mutually exclusive")
		}
		path := repoPath(*hubRepo, "prs")
		switch {
		case *held:
			path += "?kind=held"
		case *deps:
			path += "?kind=dependencies"
		}
		return serverAction{method: http.MethodGet, path: path, render: func(raw []byte) string {
			doc := decodeInto[struct {
				Mode        string  `json:"mode"`
				ReleaseHold bool    `json:"releaseHold"`
				PRs         []prDoc `json:"prs"`
			}](raw)
			var b strings.Builder
			fmt.Fprintf(&b, "release train %s, release hold %t; %d open PR(s)\n", doc.Mode, doc.ReleaseHold, len(doc.PRs))
			for _, p := range doc.PRs {
				state := "mergeable"
				if !p.MergeAllowed {
					state = "held: " + p.BlockedReason
				}
				fmt.Fprintf(&b, "#%d %s [%s] %s %s%s\n", p.Number, p.Title, p.Classification, p.HeadSHA, state, p.extras())
			}
			return b.String()
		}}, nil
	}
}

func buildPRMerge(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	headSHA := fs.String("head-sha", "", "head commit the caller reviewed (required)")
	method := fs.String("method", "", "merge method: squash (default), merge or rebase")
	bead := fs.String("bead", "", "bead whose type and labels classify the change")
	override := fs.Bool("override", false, "admin direct merge of a held PR past the release gate (green CI, clean branch)")
	return func() (serverAction, error) {
		n, err := oneArg(fs, "PR number")
		if err == nil {
			n, err = prNumber(n)
		}
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("hub-repo", *hubRepo, "head-sha", *headSHA); err != nil {
			return serverAction{}, err
		}
		body := map[string]any{"headSha": *headSHA}
		if *method != "" {
			body["method"] = *method
		}
		if *bead != "" {
			body["beadId"] = *bead
		}
		if *override {
			body["override"] = true
		}
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "prs", n, "merge"), body: body, render: func(raw []byte) string {
			return fmt.Sprintf("merged #%s (%s)", n, jsonField[string](raw, "method"))
		}}, nil
	}
}

func buildPRUpdateBranch(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	headSHA := fs.String("head-sha", "", "head commit that must still be the PR's head")
	return func() (serverAction, error) {
		n, err := oneArg(fs, "PR number")
		if err == nil {
			n, err = prNumber(n)
		}
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		body := map[string]any{}
		if *headSHA != "" {
			body["headSha"] = *headSHA
		}
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "prs", n, "update-branch"), body: body, render: func(raw []byte) string {
			return fmt.Sprintf("branch of #%s updated at %s", n, jsonField[string](raw, "headSha"))
		}}, nil
	}
}

func buildPRCloseout(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	headSHA := fs.String("head-sha", "", "head commit that must still be the PR's head")
	return func() (serverAction, error) {
		n, err := oneArg(fs, "PR number")
		if err == nil {
			n, err = prNumber(n)
		}
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		body := map[string]any{}
		if *headSHA != "" {
			body["headSha"] = *headSHA
		}
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "prs", n, "closeout"), body: body, render: func(raw []byte) string {
			return fmt.Sprintf("closeout of #%s accepted", n)
		}}, nil
	}
}

// ---- deploy ----

func buildDeployRun(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	adapter := fs.String("adapter", "", "trusted server deploy adapter (required)")
	bead := fs.String("bead", "", "deploy bead id")
	files := fs.StringArray("changed-file", nil, "repo-relative path the deploy ships (repeatable)")
	approval := fs.String("approval", "", "approval card id (default: the newest deploy card of the target)")
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo, "adapter", *adapter); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		body := map[string]any{"adapter": *adapter}
		if *bead != "" {
			body["beadId"] = *bead
		}
		if len(*files) > 0 {
			body["changedFiles"] = *files
		}
		if *approval != "" {
			body["approvalId"] = *approval
		}
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "deploy"), body: body, render: func(raw []byte) string {
			d := decodeInto[struct {
				Adapter    string `json:"adapter"`
				ExitCode   int    `json:"exitCode"`
				DurationMs int64  `json:"durationMs"`
			}](raw)
			return fmt.Sprintf("deployed with adapter %s: exit %d in %s", d.Adapter, d.ExitCode, (time.Duration(d.DurationMs) * time.Millisecond).Round(time.Second))
		}}, nil
	}
}

// ---- release train ----

func renderReleaseTrain(raw []byte) string {
	rt := decodeInto[struct {
		HubRepoID   string  `json:"hubRepoId"`
		Mode        string  `json:"mode"`
		DeployHold  bool    `json:"deployHold"`
		ReleaseHold bool    `json:"releaseHold"`
		HoldReason  string  `json:"holdReason"`
		HeldPRs     []prDoc `json:"heldPrs"`
		DepPRs      []prDoc `json:"dependencyPrs"`
	}](raw)
	var b strings.Builder
	fmt.Fprintf(&b, "%s: mode %s, deploy hold %t, release hold %t", rt.HubRepoID, rt.Mode, rt.DeployHold, rt.ReleaseHold)
	if rt.HoldReason != "" {
		fmt.Fprintf(&b, " (%s)", rt.HoldReason)
	}
	for _, p := range rt.HeldPRs {
		fmt.Fprintf(&b, "\nheld #%d %s [%s]: %s%s", p.Number, p.Title, p.Classification, p.BlockedReason, p.extras())
	}
	fmt.Fprintf(&b, "\n%d pending dependency PR(s)", len(rt.DepPRs))
	return b.String()
}

func buildReleaseTrainStatus(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		return serverAction{method: http.MethodGet, path: repoPath(*hubRepo, "release-train"), render: renderReleaseTrain}, nil
	}
}

func buildReleaseTrainOpen(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	note := fs.String("note", "", "note recorded with the decision")
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "release-train", "open"), body: map[string]any{"note": *note}, render: renderReleaseTrain}, nil
	}
}

func buildReleaseTrainHold(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	deployHold := fs.Bool("deploy-hold", false, "set (=true) or clear (=false) deploy_hold")
	releaseHold := fs.Bool("release-hold", false, "set (=true) or clear (=false) release_hold")
	patchOnly := fs.Bool("patch-only", false, "enter patch-only mode")
	reason := fs.String("reason", "", "reason for the change")
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		body := map[string]any{}
		if fs.Changed("deploy-hold") {
			body["deployHold"] = *deployHold
		}
		if fs.Changed("release-hold") {
			body["releaseHold"] = *releaseHold
		}
		if fs.Changed("patch-only") {
			body["patchOnly"] = *patchOnly
		}
		if len(body) == 0 {
			return serverAction{}, errors.New("set --deploy-hold, --release-hold or --patch-only")
		}
		if *reason != "" {
			body["reason"] = *reason
		}
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "release-train", "holds"), body: body, render: renderReleaseTrain}, nil
	}
}

// ---- branch reset ----

func buildBranchReset(fs *pflag.FlagSet) func() (serverAction, error) {
	client := fs.String("client", "", "hub client id of the checkout to reset (required)")
	branch := fs.String("branch", "", "branch to reset (required)")
	baseRef := fs.String("base-ref", "", "ref to reset to (default: origin/<default branch>)")
	reason := fs.String("reason", "", "why the branch is reset (required)")
	override := fs.Bool("override", false, "admin only: reset past the per-branch cap")
	return func() (serverAction, error) {
		if err := requireFlags("client", *client, "branch", *branch, "reason", *reason); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		body := map[string]any{"branch": *branch, "reason": *reason}
		if *baseRef != "" {
			body["baseRef"] = *baseRef
		}
		if *override {
			body["override"] = true
		}
		return serverAction{method: http.MethodPost, path: "/api/v1/clients/" + url.PathEscape(*client) + "/reset-branch", body: body, render: func(raw []byte) string {
			r := decodeInto[struct {
				Branch    string `json:"branch"`
				BaseRef   string `json:"baseRef"`
				HeadSHA   string `json:"headSha"`
				Resets    int    `json:"resets"`
				MaxResets int    `json:"maxResets"`
			}](raw)
			return fmt.Sprintf("reset %s to %s at %s (reset %d of %d)", r.Branch, r.BaseRef, r.HeadSHA, r.Resets, r.MaxResets)
		}}, nil
	}
}

// ---- audit ----

func buildAudit(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := fs.String("hub-repo", "", "only this hub repository's actions")
	action := fs.String("action", "", "only this action")
	since := fs.String("since", "", "only entries at or after this RFC 3339 time")
	limit := fs.Int("limit", 0, "at most this many entries, newest first (hub default 100)")
	return func() (serverAction, error) {
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		q := url.Values{}
		for k, v := range map[string]string{"hub_repo_id": *hubRepo, "action": *action, "since": *since} {
			if v != "" {
				q.Set(k, v)
			}
		}
		if fs.Changed("limit") {
			q.Set("limit", strconv.Itoa(*limit))
		}
		path := "/api/v1/audit"
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		return serverAction{method: http.MethodGet, path: path, render: func(raw []byte) string {
			doc := decodeInto[struct {
				Entries []struct {
					At        string `json:"at"`
					ActorName string `json:"actorName"`
					Action    string `json:"action"`
					Target    string `json:"target"`
					Outcome   string `json:"outcome"`
					Reason    string `json:"reason"`
				} `json:"entries"`
			}](raw)
			if len(doc.Entries) == 0 {
				return "no audit entries"
			}
			var b strings.Builder
			for _, e := range doc.Entries {
				fmt.Fprintf(&b, "%s %s %s %s %s", e.At, e.ActorName, e.Action, e.Target, e.Outcome)
				if e.Reason != "" {
					fmt.Fprintf(&b, ": %s", e.Reason)
				}
				b.WriteByte('\n')
			}
			return b.String()
		}}, nil
	}
}
