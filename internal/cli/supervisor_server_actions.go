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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubvault"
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
	supervisorFleetVerb        = "fleet"
	supervisorReposVerb        = "repos"
	supervisorDrainsVerb       = "drains"
	supervisorLeasesVerb       = "leases"
	supervisorDrainVerb        = "drain"
	supervisorLeaseVerb        = "lease"
	supervisorClearExhausted   = "clear-exhausted"
	supervisorKillPaneVerb     = "kill-pane"
	supervisorVaultVerb        = "vault"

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
	case supervisorRunVerb:
		// Only `run pane|logs` is an action; a bare `run` is the runtime.
		return len(argv) > 1 && (argv[1] == "pane" || argv[1] == "logs")
	case supervisorBeadVerb, supervisorPRVerb, supervisorReleaseTrainVerb, supervisorBranchVerb,
		supervisorFleetVerb, supervisorReposVerb, supervisorDrainsVerb, supervisorLeasesVerb,
		supervisorDrainVerb, supervisorLeaseVerb, supervisorClearExhausted, supervisorKillPaneVerb, supervisorAuditVerb:
		return true
	case supervisorDeployVerb:
		return len(argv) > 1 && argv[1] == "run"
	case supervisorVaultVerb:
		return len(argv) > 1 && (argv[1] == "status" || argv[1] == "probe" || argv[1] == "seed")
	}
	return false
}

// supervisorServerActionUsage is the usage line of every action verb, after
// "lotan supervisor ".
var supervisorServerActionUsage = []string{
	"bead create --hub-repo R --title T [--description D] [--type T] [--priority N] [--label L] [--parent ID] [--blocked-by ID] [--caused-by ID] [--metadata JSON] [--due DATE] [--target-host H] [--target-tag T] [--drain [--drain-note N]] [--dedup-key K] [--fixes-bead ID] [--override] [--json]",
	"bead list --hub-repo R [--status S] [--label L] [--type T] [--parent ID] [--query Q] [--limit N] [--json]",
	"bead show --hub-repo R [--json] BEAD_ID",
	"bead update --hub-repo R [--add-label L] [--remove-label L] [--note N] [--block REASON | --release REASON] [--dep ID[:blocks|parent-child|caused-by]] [--caused-by ID] [--metadata JSON] [--json] BEAD_ID",
	"bead close --hub-repo R --reason TEXT [--json] BEAD_ID",
	"bead unblock --hub-repo R --reason TEXT [--approval ID] [--json] BEAD_ID",
	"pr list --hub-repo R [--held | --deps] [--json]",
	"pr merge --hub-repo R --head-sha SHA [--method squash|merge|rebase] [--bead ID] [--override] [--json] NUMBER",
	"pr update-branch --hub-repo R [--head-sha SHA] [--json] NUMBER",
	"pr closeout --hub-repo R [--head-sha SHA] [--json] NUMBER",
	"pr ready --hub-repo R --head-sha SHA --reason TEXT [--bead ID] [--approval ID] [--json] NUMBER",
	"epic waive (--hub-repo R | --local) --head-sha SHA --reason TEXT [--json] EPIC_ID",
	"deploy run --hub-repo R --adapter A [--bead ID] [--deploy-sha SHA] [--changed-file PATH] [--approval ID] [--preflight-secret ID]... [--preflight-auto-seed] [--json]",
	"vault status --hub-repo R [--json]",
	"vault probe --hub-repo R (--secret-id ID | [--mount M] --path P) [--check-keys] [--require-key K]... [--reader-policy P] [--reader-auth-role R] [--reader-auth-mount M] [--json]",
	"vault seed --hub-repo R (--secret-id ID | [--mount M] --path P --generator G [--encoding E] [--length N] [--bcrypt-cost C] [--comment C] [--key-spec NAME:GEN[:OPTS]]...) [--mode create-only|add-missing-keys] [--json]",
	"release-train status|open|hold --hub-repo R [--note N | --deploy-hold[=false] --release-hold[=false] --patch-only --reason TEXT] [--json]",
	"branch reset --client CLIENT_ID --branch B [--base-ref REF] --reason TEXT [--override] [--json]",
	"audit [--hub-repo R] [--action A] [--since RFC3339] [--limit N] [--json]",
	"fleet [--client CLIENT_ID] [--json]",
	"repos [--json]",
	"drains --hub-repo R [--json]",
	"leases [--hub-repo R] [--state S] [--json]",
	"run pane --client CLIENT_ID [--lines N] [--json] RUN_ID",
	"run logs --client CLIENT_ID [--limit N] [--json] RUN_ID",
	"drain add (--hub-repo R [--note N] [--max-priority N] [--if-absent] | --client CLIENT_ID --reason TEXT) [--json] BEAD_ID",
	"clear-exhausted --client CLIENT_ID --reason TEXT [--override] [--json] RUN_ID",
	"kill-pane --client CLIENT_ID [--pane PANE_ID] --reason TEXT [--override] [--json] RUN_ID",
	"lease abort --reason TEXT [--override] [--json] LEASE_ID",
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

// newHubActionError is the error of a non-2xx hub reply: its status, body,
// and the {error, message} of a JSON error body.
func newHubActionError(status int, data []byte) *hubActionError {
	he := &hubActionError{status: status, body: data}
	var doc struct{ Error, Message string }
	if json.Unmarshal(data, &doc) == nil {
		he.code, he.message = doc.Error, doc.Message
	}
	return he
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

// hint advises what to do about a refusal a supervisor can act on, or "".
func (e *hubActionError) hint() string {
	var doc struct {
		Action         string `json:"action"`
		Target         string `json:"target"`
		Used           int    `json:"used"`
		Limit          int    `json:"limit"`
		WindowHours    int    `json:"windowHours"`
		ExistingBeadID string `json:"existingBeadId"`
		ApprovalID     string `json:"approvalId"`
		Approval       string `json:"approval"`
	}
	_ = json.Unmarshal(e.body, &doc)
	switch {
	case e.status == http.StatusNotImplemented:
		return "the worker does not support this relay (an older lotan); update the worker, or inspect its terminal instead"
	case e.status == http.StatusConflict && e.code == "budget-exceeded":
		return fmt.Sprintf("the %s budget for %s is spent (%d of %d in %dh); do not retry, escalate to a human (only an admin may pass --override)",
			doc.Action, doc.Target, doc.Used, doc.Limit, doc.WindowHours)
	case e.status == http.StatusConflict && e.code == "guardrail-blocked":
		return "the bead is guarded (needs-human, needs-spec or never_unattended) and may not be drained unattended; escalate to a human instead"
	case e.status == http.StatusConflict && e.code == "duplicate-fix-bead":
		return fmt.Sprintf("bead %s is already open for this fix; depend on it (bead update --dep) instead of filing another", doc.ExistingBeadID)
	case e.status == http.StatusConflict && e.code == "release-owned-by-other":
		return "another actor owns the release for this repository; report to the operator and stop, do not retry"
	case e.status == http.StatusConflict && e.code == "commit-not-on-default-branch":
		return "deploys run only from commits already on the default branch; merge the branch first or defer to a post-merge bead"
	case e.status == http.StatusConflict && e.code == "approval-required":
		if doc.ApprovalID != "" {
			if doc.Approval == "rejected" || doc.Approval == "withdrawn" {
				return fmt.Sprintf("approval %s was %s; escalate to a human rather than retrying", doc.ApprovalID, doc.Approval)
			}
			return fmt.Sprintf("approval %s is pending a human decision (dashboard or POST /api/v1/approvals/%s/decide); wait for a person to approve it, then retry", doc.ApprovalID, doc.ApprovalID)
		}
		return "this action requires a human approval card; escalate to a human"
	}
	return ""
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
	if h.actor != "" {
		req.Header.Set(hubserver.HeaderLotanActor, h.actor)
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
		he := newHubActionError(resp.StatusCode, data)
		if he.status == http.StatusForbidden && (a.method == http.MethodGet || a.method == http.MethodHead) && h.deniedRead != nil {
			h.deniedRead(a.method, a.path, he)
		}
		return nil, he
	}
	return data, nil
}

// newSupervisorActionClient is the hub client the action verbs use, built from
// the user-global [server] table and its admin token. A package var so tests
// need no further seam than HOME.
var newSupervisorActionClient = func(stderr io.Writer) (*hubAPIClient, error) {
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
	// the request unauthenticated. Inside the supervisor runtime, a configured
	// supervisor token wins with no fallback; outside it, the admin order runs.
	inRuntime := isSupervisorRuntime()
	token, err := resolveSupervisorHubToken(server, inRuntime, stderr)
	if err != nil {
		return nil, err
	}
	return &hubAPIClient{
		base:  base,
		token: func() string { return token },
		actor: supervisorDeclaredActor(stderr, inRuntime, ""),
		// Redirects are never followed, so the bearer token cannot travel
		// to another host.
		http:       netutil.NewHTTPClient(supervisorActionTimeout, true),
		deniedRead: deniedReadRecorder(inRuntime, stderr),
	}, nil
}

// actionBuilder declares a verb's flags on fs and returns the function that
// builds its request once fs is parsed; its error is a usage error.
type actionBuilder func(fs *pflag.FlagSet) func() (serverAction, error)

// supervisorActionBuilders is every action verb by "<verb> <sub>".
var supervisorActionBuilders = map[string]actionBuilder{
	"bead create":          buildBeadCreate,
	"bead list":            buildBeadList,
	"bead show":            buildBeadShow,
	"bead update":          buildBeadUpdate,
	"bead close":           buildBeadClose,
	"bead unblock":         buildBeadUnblock,
	"pr list":              buildPRList,
	"pr merge":             buildPRMerge,
	"pr update-branch":     buildPRUpdateBranch,
	"pr closeout":          buildPRCloseout,
	"pr ready":             buildPRReady,
	"deploy run":           buildDeployRun,
	"vault status":         buildVaultStatus,
	"vault probe":          buildVaultProbe,
	"vault seed":           buildVaultSeed,
	"release-train status": buildReleaseTrainStatus,
	"release-train open":   buildReleaseTrainOpen,
	"release-train hold":   buildReleaseTrainHold,
	"branch reset":         buildBranchReset,
	"audit":                buildAudit,
	"fleet":                buildFleet,
	"repos":                buildRepos,
	"drains":               buildDrains,
	"leases":               buildLeases,
	"run pane":             buildRunPane,
	"run logs":             buildRunLogs,
	"drain add":            buildDrainAdd,
	"clear-exhausted":      buildClearExhausted,
	"kill-pane":            buildKillPane,
	"lease abort":          buildLeaseAbort,
}

// supervisorBareVerbs are the action verbs with no subcommand: the verb is the
// whole key.
var supervisorBareVerbs = map[string]bool{
	supervisorAuditVerb: true, supervisorFleetVerb: true, supervisorReposVerb: true, supervisorDrainsVerb: true,
	supervisorLeasesVerb: true, supervisorClearExhausted: true, supervisorKillPaneVerb: true,
}

// runSupervisorServerAction implements the server-backed action verbs:
// `supervisor bead|pr|deploy|release-train|branch|drain|lease|run ... SUB` and
// the bare verbs (`audit`, `fleet`, `repos`, `drains`, `leases`,
// `clear-exhausted`, `kill-pane`). Success prints a one-line summary, or with --json the hub's reply
// document. A hub refusal or failure exits 1 with the hub's reason on stderr
// (and, with --json, its error document on stdout); a malformed command exits 2.
func runSupervisorServerAction(verb string, argv []string, opts options, stdout, stderr io.Writer) int {
	key := verb
	if !supervisorBareVerbs[verb] {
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
	// refuse is fail for a hub refusal, plus the hint for the refusals a
	// supervisor can act on.
	refuse := func(e *hubActionError) int {
		code := fail("%v", e)
		if h := e.hint(); h != "" {
			scrubbedPrintf(stderr, "%s: hint: %s\n", config.Program, h)
		}
		return code
	}
	hub, err := newSupervisorActionClient(stderr)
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
		return refuse(refused)
	}
	if err != nil {
		return fail("%v", err)
	}
	printHubWarnings(stderr, raw)
	if asJSON {
		if !printCompactJSON(stdout, raw) {
			return fail("the hub replied with an unreadable document")
		}
		return exitOK
	}
	_, _ = fmt.Fprintln(stdout, term.ScrubTerminalText(strings.TrimRight(act.render(raw), "\n")))
	return exitOK
}

// printHubWarnings writes any advisory warnings returned in a 2xx hub action
// reply (such as release-owned-by:<name> for a non-owner admin) to stderr.
func printHubWarnings(stderr io.Writer, raw []byte) {
	var doc struct {
		Warnings []string `json:"warnings"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	for _, w := range doc.Warnings {
		if w = strings.TrimSpace(w); w != "" {
			scrubbedPrintf(stderr, "%s: warning: %s\n", config.Program, w)
		}
	}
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

// metadataArg validates a --metadata value: empty means none; anything else
// must be one JSON object, which is sent as is.
func metadataArg(v string) (json.RawMessage, error) {
	if strings.TrimSpace(v) == "" {
		return nil, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(v), &obj); err != nil || obj == nil {
		return nil, errors.New("--metadata must be a JSON object")
	}
	return json.RawMessage(v), nil
}

// humanChoreLabel marks a bead as a chore only a person can do; with
// metadata.due_at it is resurfaced once when overdue.
const humanChoreLabel = "human-chore"

// withDueAt returns the metadata object meta (nil means none) with due_at set
// to due, a date (YYYY-MM-DD, due through that UTC day, so stored as the next
// day's midnight UTC, as supervisorflows reads a bare date) or an RFC 3339
// time, rendered as RFC 3339 UTC. Any other due value is refused.
func withDueAt(meta json.RawMessage, due string) (json.RawMessage, error) {
	due = strings.TrimSpace(due)
	t, err := time.Parse(time.DateOnly, due)
	if err == nil {
		t = t.AddDate(0, 0, 1)
	} else {
		if t, err = time.Parse(time.RFC3339, due); err != nil {
			return nil, fmt.Errorf("--due %q is not a date (YYYY-MM-DD) or an RFC 3339 time", due)
		}
	}
	obj := map[string]json.RawMessage{}
	if meta != nil {
		if err := json.Unmarshal(meta, &obj); err != nil {
			return nil, errors.New("--metadata must be a JSON object")
		}
	}
	at, _ := json.Marshal(t.UTC().Format(time.RFC3339))
	obj["due_at"] = at
	return json.Marshal(obj)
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
	causedBy := fs.StringArray("caused-by", nil, "bead or epic that caused this one, a non-blocking edge (repeatable)")
	metadata := fs.String("metadata", "", "bead metadata as a JSON object")
	targetHost := fs.String("target-host", "", "pin the bead to the worker host of that name")
	targetTags := fs.StringArray("target-tag", nil, "worker tag the bead requires (repeatable)")
	drain := fs.Bool("drain", false, "admit the new bead as a shared drain")
	drainNote := fs.String("drain-note", "", "note recorded with the drain")
	dedupKey := fs.String("dedup-key", "", "refuse (409 duplicate-fix-bead) while an unfinished bead carries this key")
	fixesBead := fs.String("fixes-bead", "", "bead this one fixes; spends that bead's fix-bead budget")
	override := fs.Bool("override", false, "admin only: pass a spent fix-bead budget")
	due := fs.String("due", "", "due date of a chore only a person can do (YYYY-MM-DD or RFC 3339): sets metadata.due_at and the human-chore label")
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
		set("causedBy", *causedBy, len(*causedBy) > 0)
		meta, err := metadataArg(*metadata)
		if err != nil {
			return serverAction{}, err
		}
		if fs.Changed("due") {
			if meta, err = withDueAt(meta, *due); err != nil {
				return serverAction{}, err
			}
			if !slices.Contains(*labels, humanChoreLabel) {
				body["labels"] = append(slices.Clone(*labels), humanChoreLabel)
			}
		}
		set("metadata", meta, meta != nil)
		set("targetHost", *targetHost, *targetHost != "")
		set("targetTags", *targetTags, len(*targetTags) > 0)
		set("drain", *drain, *drain)
		set("drainNote", *drainNote, *drainNote != "")
		set("dedupKey", *dedupKey, *dedupKey != "")
		set("fixesBead", *fixesBead, *fixesBead != "")
		set("override", true, *override)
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
	deps := fs.StringArray("dep", nil, "dependency DEPENDS_ON[:blocks|parent-child|caused-by] (repeatable)")
	causedBy := fs.StringArray("caused-by", nil, "bead or epic that caused this one, a non-blocking edge (repeatable)")
	metadata := fs.String("metadata", "", "replace the bead's metadata with a JSON object")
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
		if len(*causedBy) > 0 {
			body["causedBy"] = *causedBy
		}
		meta, err := metadataArg(*metadata)
		if err != nil {
			return serverAction{}, err
		}
		if meta != nil {
			body["metadata"] = meta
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

func buildPRReady(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	headSHA := fs.String("head-sha", "", "head commit that must still be the PR's head (required)")
	reason := fs.String("reason", "", "audited reason for marking the PR ready (required)")
	bead := fs.String("bead", "", "bead id for this PR (optional; validated against branch)")
	approval := fs.String("approval", "", "human-approved pr-ready approval card id (optional)")
	return func() (serverAction, error) {
		n, err := oneArg(fs, "PR number")
		if err == nil {
			n, err = prNumber(n)
		}
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("hub-repo", *hubRepo, "head-sha", *headSHA, "reason", *reason); err != nil {
			return serverAction{}, err
		}
		body := map[string]any{
			"headSha": *headSHA,
			"reason":  *reason,
		}
		if *bead != "" {
			body["beadId"] = *bead
		}
		if *approval != "" {
			body["approvalId"] = *approval
		}
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "prs", n, "ready"), body: body, render: func(raw []byte) string {
			sha := jsonField[string](raw, "headSha")
			if jsonField[bool](raw, "alreadyReady") {
				return fmt.Sprintf("#%s was already ready at %s", n, sha)
			}
			return fmt.Sprintf("marked #%s ready at %s", n, sha)
		}}, nil
	}
}

// ---- deploy ----

func buildDeployRun(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	adapter := fs.String("adapter", "", "trusted server deploy adapter (required)")
	bead := fs.String("bead", "", "deploy bead id")
	deploySHA := fs.String("deploy-sha", "", "commit SHA on the default branch to deploy")
	files := fs.StringArray("changed-file", nil, "repo-relative path the deploy ships (repeatable)")
	approval := fs.String("approval", "", "approval card id (default: the newest deploy card of the target)")
	preflightSecrets := fs.StringArray("preflight-secret", nil, "vault secret id to pre-flight check before deploy (repeatable)")
	preflightAutoSeed := fs.Bool("preflight-auto-seed", false, "auto-seed missing mechanical pre-flight secrets")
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
		if *deploySHA != "" {
			body["deploySha"] = *deploySHA
		}
		if len(*files) > 0 {
			body["changedFiles"] = *files
		}
		if *approval != "" {
			body["approvalId"] = *approval
		}
		if len(*preflightSecrets) > 0 {
			checks := make([]map[string]any, 0, len(*preflightSecrets))
			for _, id := range *preflightSecrets {
				checks = append(checks, map[string]any{
					"secretId":           id,
					"autoSeedMechanical": *preflightAutoSeed,
				})
			}
			body["preflightVault"] = checks
		} else if *preflightAutoSeed {
			return serverAction{}, errors.New("--preflight-auto-seed requires at least one --preflight-secret")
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

// ---- read-only fleet, tracker and run inspection ----

// boundedFlag validates an optional --NAME integer against 1..maxN.
func boundedFlag(fs *pflag.FlagSet, name string, v, maxN int) error {
	if fs.Changed(name) && (v < 1 || v > maxN) {
		return fmt.Errorf("--%s must be 1..%d", name, maxN)
	}
	return nil
}

// withQuery appends the non-empty parameters of q to path.
func withQuery(path string, q url.Values) string {
	if len(q) > 0 {
		return path + "?" + q.Encode()
	}
	return path
}

func buildFleet(fs *pflag.FlagSet) func() (serverAction, error) {
	client := fs.String("client", "", "show this client's live board (runs, attention, questions) instead of the client list")
	return func() (serverAction, error) {
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		if *client != "" {
			return serverAction{method: http.MethodGet, path: "/api/v1/clients/" + url.PathEscape(*client) + "/state", render: renderFleetState}, nil
		}
		return serverAction{method: http.MethodGet, path: "/api/v1/clients", render: func(raw []byte) string {
			doc := decodeInto[struct {
				Clients []struct {
					ClientID     string `json:"clientId"`
					RepoName     string `json:"repoName"`
					Host         string `json:"host"`
					Status       string `json:"status"`
					Mode         string `json:"mode"`
					FreeSlots    int    `json:"freeSlots"`
					ActiveLeases int    `json:"activeLeases"`
					LastSeen     string `json:"lastSeen"`
				} `json:"clients"`
			}](raw)
			if len(doc.Clients) == 0 {
				return "no clients"
			}
			var b strings.Builder
			for _, c := range doc.Clients {
				fmt.Fprintf(&b, "%s %s host=%s %s mode=%s free-slots=%d leases=%d last-seen=%s\n",
					c.ClientID, c.RepoName, c.Host, strings.TrimPrefix(c.Status, "CLIENT_STATUS_"), c.Mode, c.FreeSlots, c.ActiveLeases, c.LastSeen)
			}
			return b.String()
		}}, nil
	}
}

// fleetRun is one run of a client's board.
type fleetRun struct {
	Run       string `json:"run"`
	Bead      string `json:"bead"`
	Title     string `json:"title"`
	Stage     string `json:"stage"`
	Lifecycle string `json:"lifecycle"`
	Pane      string `json:"pane"`
	NeedsIn   bool   `json:"needsInput"`
	Kind      string `json:"kind"`
	Reason    string `json:"reason"`
}

func renderFleetState(raw []byte) string {
	doc := decodeInto[struct {
		Board struct {
			Mode      string `json:"mode"`
			Scheduler struct {
				Failing bool   `json:"failing"`
				Error   string `json:"error"`
			} `json:"scheduler"`
			Fleet struct {
				InProgress []fleetRun `json:"inProgress"`
				Attention  []fleetRun `json:"attention"`
				Questions  []struct {
					Run        string `json:"run"`
					QuestionID string `json:"questionId"`
					Question   string `json:"question"`
					AskedBy    string `json:"askedBy"`
				} `json:"questions"`
			} `json:"fleet"`
		} `json:"board"`
	}](raw)
	var b strings.Builder
	fmt.Fprintf(&b, "mode %s", doc.Board.Mode)
	if doc.Board.Scheduler.Failing {
		fmt.Fprintf(&b, ", scheduler failing: %s", doc.Board.Scheduler.Error)
	}
	run := func(label string, r fleetRun) {
		fmt.Fprintf(&b, "\n%s %s bead=%s %s/%s pane=%s %s", label, r.Run, r.Bead, r.Stage, r.Lifecycle, r.Pane, r.Title)
		if r.Kind != "" || r.Reason != "" {
			fmt.Fprintf(&b, " [%s %s]", r.Kind, r.Reason)
		}
	}
	for _, r := range doc.Board.Fleet.InProgress {
		run("in-progress", r)
	}
	for _, r := range doc.Board.Fleet.Attention {
		run("attention", r)
	}
	for _, q := range doc.Board.Fleet.Questions {
		fmt.Fprintf(&b, "\nquestion %s run=%s asked-by=%s: %s", q.QuestionID, q.Run, q.AskedBy, q.Question)
	}
	return b.String()
}

func buildRepos(fs *pflag.FlagSet) func() (serverAction, error) {
	return func() (serverAction, error) {
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		return serverAction{method: http.MethodGet, path: "/api/v1/repos", render: func(raw []byte) string {
			doc := decodeInto[struct {
				Repos []struct {
					HubRepoID     string `json:"hubRepoId"`
					RepoName      string `json:"repoName"`
					DefaultBranch string `json:"defaultBranch"`
					Tracker       struct {
						OK    bool   `json:"ok"`
						Error string `json:"error"`
					} `json:"tracker"`
				} `json:"repos"`
			}](raw)
			if len(doc.Repos) == 0 {
				return "no hub repositories"
			}
			var b strings.Builder
			for _, r := range doc.Repos {
				tracker := "tracker ok"
				if !r.Tracker.OK {
					tracker = "tracker down: " + r.Tracker.Error
				}
				fmt.Fprintf(&b, "%s %s branch=%s %s\n", r.HubRepoID, r.RepoName, r.DefaultBranch, tracker)
			}
			return b.String()
		}}, nil
	}
}

func buildDrains(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		return serverAction{method: http.MethodGet, path: repoPath(*hubRepo, "drains"), render: func(raw []byte) string {
			doc := decodeInto[struct {
				Drains []struct {
					BeadID   string `json:"beadId"`
					Kind     string `json:"kind"`
					Rank     int    `json:"rank"`
					Note     string `json:"note"`
					SetBy    string `json:"setBy"`
					Progress struct {
						Title  string `json:"title"`
						Status string `json:"status"`
						Total  int    `json:"total"`
						Closed int    `json:"closed"`
					} `json:"progress"`
				} `json:"drains"`
			}](raw)
			if len(doc.Drains) == 0 {
				return "no drains"
			}
			var b strings.Builder
			for _, d := range doc.Drains {
				fmt.Fprintf(&b, "#%d %s [%s] %s", d.Rank, d.BeadID, d.Kind, d.Progress.Title)
				if d.Progress.Total > 0 {
					fmt.Fprintf(&b, " %d/%d closed", d.Progress.Closed, d.Progress.Total)
				}
				if d.Progress.Status != "" {
					fmt.Fprintf(&b, " (%s)", d.Progress.Status)
				}
				if d.Note != "" {
					fmt.Fprintf(&b, " note: %s", d.Note)
				}
				b.WriteByte('\n')
			}
			return b.String()
		}}, nil
	}
}

func buildLeases(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := fs.String("hub-repo", "", "only this hub repository's leases")
	states := fs.StringArray("state", nil, "lease state to list (repeatable, comma list or \"all\"; default the live states)")
	return func() (serverAction, error) {
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		q := url.Values{}
		if *hubRepo != "" {
			q.Set("hub_repo_id", *hubRepo)
		}
		for _, s := range *states {
			q.Add("state", s)
		}
		return serverAction{method: http.MethodGet, path: withQuery("/api/v1/leases", q), render: func(raw []byte) string {
			doc := decodeInto[struct {
				Leases []struct {
					LeaseID        string `json:"leaseId"`
					HubRepoID      string `json:"hubRepoId"`
					BeadID         string `json:"beadId"`
					WorkerClientID string `json:"workerClientId"`
					State          string `json:"state"`
					ExpiresAt      string `json:"expiresAt"`
				} `json:"leases"`
			}](raw)
			if len(doc.Leases) == 0 {
				return "no leases"
			}
			var b strings.Builder
			for _, l := range doc.Leases {
				fmt.Fprintf(&b, "%s repo=%s bead=%s worker=%s %s expires=%s\n", l.LeaseID, l.HubRepoID, l.BeadID, l.WorkerClientID, l.State, l.ExpiresAt)
			}
			return b.String()
		}}, nil
	}
}

func buildBeadList(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	status := fs.String("status", "", "status filter: a comma list or \"all\" (default unfinished)")
	label := fs.String("label", "", "only beads carrying this label")
	issueType := fs.String("type", "", "only this issue type")
	parent := fs.String("parent", "", "only children of this bead")
	query := fs.String("query", "", "case-insensitive substring of id, title or labels")
	limit := fs.Int("limit", 0, "at most this many beads (1..500, hub default 100)")
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		if err := boundedFlag(fs, "limit", *limit, 500); err != nil {
			return serverAction{}, err
		}
		q := url.Values{}
		for k, v := range map[string]string{"status": *status, "label": *label, "type": *issueType, "parent": *parent, "q": *query} {
			if v != "" {
				q.Set(k, v)
			}
		}
		if fs.Changed("limit") {
			q.Set("limit", strconv.Itoa(*limit))
		}
		return serverAction{method: http.MethodGet, path: withQuery(repoPath(*hubRepo, "beads"), q), render: func(raw []byte) string {
			doc := decodeInto[struct {
				Beads []struct {
					beadDoc
					IssueType string   `json:"issueType"`
					Priority  *int     `json:"priority"`
					Labels    []string `json:"labels"`
				} `json:"beads"`
			}](raw)
			if len(doc.Beads) == 0 {
				return "no beads"
			}
			var b strings.Builder
			for _, bd := range doc.Beads {
				pri := "-"
				if bd.Priority != nil {
					pri = "P" + strconv.Itoa(*bd.Priority)
				}
				fmt.Fprintf(&b, "%s [%s] %s %s %s", bd.ID, bd.Status, pri, bd.IssueType, bd.Title)
				if len(bd.Labels) > 0 {
					fmt.Fprintf(&b, " {%s}", strings.Join(bd.Labels, ","))
				}
				b.WriteByte('\n')
			}
			return b.String()
		}}, nil
	}
}

func buildBeadShow(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	return func() (serverAction, error) {
		id, err := oneArg(fs, "BEAD_ID")
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		return serverAction{method: http.MethodGet, path: repoPath(*hubRepo, "beads", id), render: func(raw []byte) string {
			d := decodeInto[struct {
				beadDoc
				IssueType    string   `json:"issueType"`
				Labels       []string `json:"labels"`
				Description  string   `json:"description"`
				Notes        string   `json:"notes"`
				Dependencies []struct {
					ID     string `json:"id"`
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"dependencies"`
				Comments []struct {
					Author    string `json:"author"`
					Text      string `json:"text"`
					CreatedAt string `json:"createdAt"`
				} `json:"comments"`
			}](raw)
			var b strings.Builder
			fmt.Fprintf(&b, "%s [%s] %s %s", d.ID, d.Status, d.IssueType, d.Title)
			if len(d.Labels) > 0 {
				fmt.Fprintf(&b, "\nlabels: %s", strings.Join(d.Labels, ", "))
			}
			for _, dep := range d.Dependencies {
				fmt.Fprintf(&b, "\ndep: %s (%s, %s)", dep.ID, dep.Type, dep.Status)
			}
			if d.Description != "" {
				fmt.Fprintf(&b, "\n\n%s", d.Description)
			}
			if d.Notes != "" {
				fmt.Fprintf(&b, "\n\nnotes:\n%s", d.Notes)
			}
			for _, c := range d.Comments {
				fmt.Fprintf(&b, "\n\ncomment by %s at %s:\n%s", c.Author, c.CreatedAt, c.Text)
			}
			return b.String()
		}}, nil
	}
}

func clientRunPath(client, run, leaf string) string {
	return "/api/v1/clients/" + url.PathEscape(client) + "/runs/" + url.PathEscape(run) + "/" + leaf
}

func buildRunPane(fs *pflag.FlagSet) func() (serverAction, error) {
	client := fs.String("client", "", "hub client id that runs it (required)")
	lines := fs.Int("lines", 0, "tail this many lines (1..500, worker default 120)")
	return func() (serverAction, error) {
		id, err := oneArg(fs, "RUN_ID")
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("client", *client); err != nil {
			return serverAction{}, err
		}
		if err := boundedFlag(fs, "lines", *lines, 500); err != nil {
			return serverAction{}, err
		}
		q := url.Values{}
		if fs.Changed("lines") {
			q.Set("lines", strconv.Itoa(*lines))
		}
		return serverAction{method: http.MethodGet, path: withQuery(clientRunPath(*client, id, "pane-tail"), q), render: func(raw []byte) string {
			d := decodeInto[struct {
				Text      string `json:"text"`
				Truncated bool   `json:"truncated"`
			}](raw)
			if d.Truncated {
				return d.Text + "\n[truncated]"
			}
			return d.Text
		}}, nil
	}
}

func buildRunLogs(fs *pflag.FlagSet) func() (serverAction, error) {
	client := fs.String("client", "", "hub client id that runs it (required)")
	limit := fs.Int("limit", 0, "show this many journal events (1..200, worker default 50)")
	return func() (serverAction, error) {
		id, err := oneArg(fs, "RUN_ID")
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("client", *client); err != nil {
			return serverAction{}, err
		}
		if err := boundedFlag(fs, "limit", *limit, 200); err != nil {
			return serverAction{}, err
		}
		q := url.Values{}
		if fs.Changed("limit") {
			q.Set("limit", strconv.Itoa(*limit))
		}
		return serverAction{method: http.MethodGet, path: withQuery(clientRunPath(*client, id, "events"), q), render: func(raw []byte) string {
			d := decodeInto[struct {
				Events []struct {
					Seq      int    `json:"seq"`
					Ts       string `json:"ts"`
					Actor    string `json:"actor"`
					Event    string `json:"event"`
					DataJSON string `json:"dataJson"`
				} `json:"events"`
				Truncated bool `json:"truncated"`
			}](raw)
			if len(d.Events) == 0 {
				return "no events"
			}
			var b strings.Builder
			if d.Truncated {
				b.WriteString("[older events truncated]\n")
			}
			for _, e := range d.Events {
				fmt.Fprintf(&b, "%d %s %s %s", e.Seq, e.Ts, e.Actor, e.Event)
				if e.DataJSON != "" {
					fmt.Fprintf(&b, " %s", e.DataJSON)
				}
				b.WriteByte('\n')
			}
			return b.String()
		}}, nil
	}
}

// ---- governed remediation ----

func buildDrainAdd(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := fs.String("hub-repo", "", "hub repository id: admit the bead as a shared drain")
	client := fs.String("client", "", "standalone hub client id: relay the drain to that loop instead")
	note := fs.String("note", "", "note recorded with the drain (hub repository form)")
	maxPriority := fs.Int("max-priority", 0, "highest priority admitted, 0..4 (epics only)")
	ifAbsent := fs.Bool("if-absent", false, "skip, instead of refuse, a bead already drained or covered")
	reason := fs.String("reason", "", "why (client form, required; at most 256 bytes)")
	return func() (serverAction, error) {
		id, err := oneArg(fs, "BEAD_ID")
		if err != nil {
			return serverAction{}, err
		}
		if (*hubRepo == "") == (*client == "") {
			return serverAction{}, errors.New("name exactly one of --hub-repo or --client")
		}
		render := func(raw []byte) string {
			if jsonField[bool](raw, "admitted") || jsonField[*json.RawMessage](raw, "drain") != nil {
				return "admitted " + id + " as a drain"
			}
			return "drain of " + id + " accepted"
		}
		if *client != "" {
			if err := requireFlags("reason", *reason); err != nil {
				return serverAction{}, err
			}
			return serverAction{method: http.MethodPost, path: "/api/v1/clients/" + url.PathEscape(*client) + "/drain-add",
				body: map[string]any{"beadId": id, "reason": *reason}, render: render}, nil
		}
		body := map[string]any{"beadId": id}
		if *note != "" {
			body["note"] = *note
		}
		if fs.Changed("max-priority") {
			if *maxPriority < 0 || *maxPriority > 4 {
				return serverAction{}, errors.New("--max-priority must be 0..4")
			}
			body["maxPriority"] = *maxPriority
		}
		if *ifAbsent {
			body["ifAbsent"] = true
		}
		return serverAction{method: http.MethodPost, path: repoPath(*hubRepo, "drains"), body: body, render: render}, nil
	}
}

func buildClearExhausted(fs *pflag.FlagSet) func() (serverAction, error) {
	client := fs.String("client", "", "hub client id that runs it (required)")
	reason := fs.String("reason", "", "why the run's exhausted state is cleared (required)")
	override := fs.Bool("override", false, "admin only: pass the spent 24h clear-exhausted budget")
	return func() (serverAction, error) {
		id, err := oneArg(fs, "RUN_ID")
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("client", *client, "reason", *reason); err != nil {
			return serverAction{}, err
		}
		body := map[string]any{"runId": id, "reason": *reason}
		if *override {
			body["override"] = true
		}
		return serverAction{method: http.MethodPost, path: "/api/v1/clients/" + url.PathEscape(*client) + "/clear-exhausted", body: body, render: func([]byte) string {
			return "cleared exhausted state of " + id
		}}, nil
	}
}

func buildKillPane(fs *pflag.FlagSet) func() (serverAction, error) {
	client := fs.String("client", "", "hub client id that runs it (required)")
	pane := fs.String("pane", "", "pane id the run must still own")
	reason := fs.String("reason", "", "why the pane is killed (required)")
	override := fs.Bool("override", false, "admin only: pass the spent 24h kill-pane budget")
	return func() (serverAction, error) {
		id, err := oneArg(fs, "RUN_ID")
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("client", *client, "reason", *reason); err != nil {
			return serverAction{}, err
		}
		body := map[string]any{"runId": id, "reason": *reason}
		if *pane != "" {
			body["paneId"] = *pane
		}
		if *override {
			body["override"] = true
		}
		return serverAction{method: http.MethodPost, path: "/api/v1/clients/" + url.PathEscape(*client) + "/kill-pane", body: body, render: func([]byte) string {
			return "killed the pane of " + id
		}}, nil
	}
}

func buildLeaseAbort(fs *pflag.FlagSet) func() (serverAction, error) {
	reason := fs.String("reason", "", "why the lease is aborted (at most 256 bytes)")
	override := fs.Bool("override", false, "admin only: pass the spent 24h lease-abort budget")
	return func() (serverAction, error) {
		id, err := oneArg(fs, "LEASE_ID")
		if err != nil {
			return serverAction{}, err
		}
		if err := requireFlags("reason", *reason); err != nil {
			return serverAction{}, err
		}
		body := map[string]any{"reason": *reason}
		if *override {
			body["override"] = true
		}
		return serverAction{method: http.MethodPost, path: "/api/v1/leases/" + url.PathEscape(id) + "/abort", body: body, render: func(raw []byte) string {
			return fmt.Sprintf("aborted lease %s (%s)", id, jsonField[string](raw, "state"))
		}}, nil
	}
}

// ---- vault ----

func buildVaultStatus(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		return serverAction{
			method: http.MethodGet,
			path:   repoPath(*hubRepo, "vault") + "/status",
			render: func(raw []byte) string {
				st := decodeInto[hubvault.StatusResult](raw)
				return fmt.Sprintf("vault reachable=%t initialized=%t sealed=%t token_valid=%t ttl=%ds",
					st.Reachable, st.Initialized, st.Sealed, st.TokenValid, st.TokenTTLSecs)
			},
		}, nil
	}
}

func validateVaultTargetFlags(secretID, mount, path string) error {
	if secretID != "" && (mount != "" || path != "") {
		return errors.New("--secret-id and --mount/--path are mutually exclusive")
	}
	if secretID == "" && path == "" {
		return errors.New("set --secret-id or --path")
	}
	return nil
}

func buildVaultProbe(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	secretID := fs.String("secret-id", "", "registered vault secret id")
	mount := fs.String("mount", "", "KV-v2 mount (defaults to server default)")
	path := fs.String("path", "", "KV-v2 secret path")
	checkKeys := fs.Bool("check-keys", false, "list secret key names (values never returned)")
	requireKey := fs.StringArray("require-key", nil, "required key name (repeatable)")
	readerPolicy := fs.String("reader-policy", "", "Vault ACL policy name to check read capability")
	readerAuthRole := fs.String("reader-auth-role", "", "Vault auth role name to resolve reader policies")
	readerAuthMount := fs.String("reader-auth-mount", "", "Vault auth mount for --reader-auth-role")
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		if err := validateVaultTargetFlags(*secretID, *mount, *path); err != nil {
			return serverAction{}, err
		}
		req := hubvault.ProbeRequest{
			SecretID:        *secretID,
			Mount:           *mount,
			Path:            *path,
			CheckKeys:       *checkKeys,
			RequiredKeys:    *requireKey,
			ReaderPolicy:    *readerPolicy,
			ReaderAuthRole:  *readerAuthRole,
			ReaderAuthMount: *readerAuthMount,
		}
		return serverAction{
			method: http.MethodPost,
			path:   repoPath(*hubRepo, "vault") + "/probe",
			body:   req,
			render: func(raw []byte) string {
				res := decodeInto[hubvault.ProbeResult](raw)
				return fmt.Sprintf("vault probe %s/%s: verdict=%s secret_exists=%t version=%d",
					res.Mount, res.Path, res.Verdict, res.SecretExists, res.CurrentVersion)
			},
		}, nil
	}
}

func buildVaultSeed(fs *pflag.FlagSet) func() (serverAction, error) {
	hubRepo := hubRepoFlag(fs)
	secretID := fs.String("secret-id", "", "registered vault secret id")
	mount := fs.String("mount", "", "KV-v2 mount (defaults to server default)")
	path := fs.String("path", "", "KV-v2 secret path")
	generator := fs.String("generator", "", "mechanical generator (ssh-ed25519, random, uuid, password-hash)")
	encoding := fs.String("encoding", "", "generator encoding (e.g. hex, base64, base64url, alnum)")
	length := fs.Int("length", 0, "generated secret length")
	bcryptCost := fs.Int("bcrypt-cost", 0, "bcrypt cost for password-hash")
	comment := fs.String("comment", "", "SSH public key comment for ssh-ed25519")
	keySpecs := fs.StringArray("key-spec", nil, "multi-key spec NAME:GEN[:OPTS] (repeatable)")
	mode := fs.String("mode", "", "seed mode: create-only (default) or add-missing-keys")
	return func() (serverAction, error) {
		if err := requireFlags("hub-repo", *hubRepo); err != nil {
			return serverAction{}, err
		}
		if fs.NArg() != 0 {
			return serverAction{}, errors.New("takes no positional arguments")
		}
		if err := validateVaultTargetFlags(*secretID, *mount, *path); err != nil {
			return serverAction{}, err
		}
		if *secretID != "" && (*generator != "" || *encoding != "" || *length != 0 || *bcryptCost != 0 || *comment != "" || len(*keySpecs) > 0) {
			return serverAction{}, errors.New("--secret-id cannot be combined with generator/encoding/length/bcrypt-cost/comment/key-spec flags")
		}
		if *secretID == "" && *generator == "" && len(*keySpecs) == 0 {
			return serverAction{}, errors.New("inline --path requires --generator or --key-spec")
		}
		if *generator != "" && len(*keySpecs) > 0 {
			return serverAction{}, errors.New("--generator and --key-spec are mutually exclusive")
		}
		spec := hubvault.SecretGeneratorSpec{
			Generator:  hubvault.GeneratorKind(*generator),
			Encoding:   *encoding,
			Length:     *length,
			BcryptCost: *bcryptCost,
			Comment:    *comment,
		}
		if len(*keySpecs) > 0 {
			keys := make(map[string]hubvault.KeyGeneratorSpec, len(*keySpecs))
			for _, raw := range *keySpecs {
				name, ks, err := parseVaultKeySpec(raw)
				if err != nil {
					return serverAction{}, err
				}
				if _, dup := keys[name]; dup {
					return serverAction{}, fmt.Errorf("duplicate --key-spec %q", name)
				}
				keys[name] = ks
			}
			spec.Keys = keys
		}
		req := hubvault.SeedRequest{
			SecretID: *secretID,
			Mount:    *mount,
			Path:     *path,
			Mode:     *mode,
			Spec:     spec,
		}
		return serverAction{
			method: http.MethodPost,
			path:   repoPath(*hubRepo, "vault") + "/seed",
			body:   req,
			render: func(raw []byte) string {
				res := decodeInto[hubvault.SeedResult](raw)
				out := fmt.Sprintf("vault seed %s/%s: mode=%s version=%d noop=%t",
					res.Mount, res.Path, res.Mode, res.Version, res.Noop)
				if res.Fingerprint != "" {
					out += fmt.Sprintf(" fingerprint=%s", res.Fingerprint)
				}
				if res.PublicKey != "" {
					out += fmt.Sprintf(" public_key=%s", res.PublicKey)
				}
				return out
			},
		}, nil
	}
}

// parseVaultKeySpec parses NAME:GEN[:OPTS] where OPTS is comma-separated
// key=value pairs (encoding=..., length=N).
func parseVaultKeySpec(raw string) (string, hubvault.KeyGeneratorSpec, error) {
	parts := strings.SplitN(raw, ":", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", hubvault.KeyGeneratorSpec{}, fmt.Errorf("invalid --key-spec %q (want NAME:GEN[:OPTS])", raw)
	}
	ks := hubvault.KeyGeneratorSpec{Generator: hubvault.GeneratorKind(parts[1])}
	if len(parts) == 3 && parts[2] != "" {
		for _, opt := range strings.Split(parts[2], ",") {
			kv := strings.SplitN(opt, "=", 2)
			if len(kv) != 2 || kv[0] == "" || kv[1] == "" {
				return "", hubvault.KeyGeneratorSpec{}, fmt.Errorf("invalid --key-spec option %q in %q", opt, raw)
			}
			switch kv[0] {
			case "encoding":
				ks.Encoding = kv[1]
			case "length":
				n, err := strconv.Atoi(kv[1])
				if err != nil {
					return "", hubvault.KeyGeneratorSpec{}, fmt.Errorf("invalid length in --key-spec %q: %w", raw, err)
				}
				ks.Length = n
			default:
				return "", hubvault.KeyGeneratorSpec{}, fmt.Errorf("unknown --key-spec option %q in %q", kv[0], raw)
			}
		}
	}
	return parts[0], ks, nil
}
