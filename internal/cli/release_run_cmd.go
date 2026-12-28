package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/term"
)

// `lotan release run status|attach|soak|review|rerun-failed-jobs|resume|cancel|unfreeze|confirm` shows
// and steers the hub's release runs (supervisor-release-control design §10).
// The hub owns every run; this file only reads the run routes and posts the
// plan's control document, the supervisor's verdicts and a person's
// decisions to them. Each reply is the hub's lotan.release.run/v1 document.

const (
	releaseRunVerb = "run"

	releaseRunStatusVerb          = "status"
	releaseRunAttachVerb          = "attach"
	releaseRunSoakVerb            = "soak"
	releaseRunReviewVerb          = "review"
	releaseRunRerunFailedJobsVerb = "rerun-failed-jobs"
	releaseRunResumeVerb          = "resume"
	releaseRunCancelVerb          = "cancel"
	releaseRunUnfreezeVerb        = "unfreeze"
	releaseRunConfirmVerb         = "confirm"

	releaseRunSoakExtend = "extend"
	releaseRunSoakFail   = "fail"

	releaseRunSchema = "lotan.release.run/v1"
	// releaseRunNoneState is the status document's state when the repository
	// has no release run at all.
	releaseRunNoneState = "none"

	releaseRunListLimit = 20
	// releaseRunMaxFindingsBytes mirrors the hub's findings limit.
	releaseRunMaxFindingsBytes = 8 * 1024
	// releaseRunMaxControlBytes bounds the control document read for attach,
	// well under the hub's 1 MiB request limit.
	releaseRunMaxControlBytes = 512 * 1024
	// releaseRunCodeContentsApproved is the hub's refusal of a document for
	// a run whose contents a person approved.
	releaseRunCodeContentsApproved = "release-contents-approved"
)

var releaseRunFullSHA = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// releaseRunHumanVerbs always need an admin token: the hub refuses a supervisor
// token for them. (`resume` without `--retry` accepts a supervisor token when
// the failed gate is green; `resume --retry` is checked alongside this map.)
var releaseRunHumanVerbs = map[string]bool{
	releaseRunCancelVerb: true, releaseRunUnfreezeVerb: true, releaseRunConfirmVerb: true,
}

type releaseRunView struct {
	Schema    string `json:"schema"`
	RunID     string `json:"runId"`
	PlanID    string `json:"planId"`
	HubRepoID string `json:"hubRepoId"`
	Attempt   int    `json:"attempt"`
	State     string `json:"state"`
	UpdatedAt string `json:"updatedAt"`
	Soak      *struct {
		Outcome        string `json:"outcome"`
		Reason         string `json:"reason"`
		FailedSignal   string `json:"failedSignal"`
		PlannedMinutes int    `json:"plannedMinutes"`
		EndAt          string `json:"endAt"`
		MaxEndAt       string `json:"maxEndAt"`
		Signals        map[string]struct {
			Status string `json:"status"`
			Detail string `json:"detail"`
		} `json:"signals"`
	} `json:"soak"`
	Steps []struct {
		StepID     string `json:"stepId"`
		Seq        int    `json:"seq"`
		Kind       string `json:"kind"`
		TargetRepo string `json:"targetRepo"`
		Status     string `json:"status"`
	} `json:"steps"`
	OpenRequests []struct {
		Kind    string `json:"kind"`
		StepID  string `json:"stepId"`
		PR      int    `json:"pr"`
		HeadSHA string `json:"headSha"`
		Summary string `json:"summary"`
	} `json:"openRequests"`
	Fleet []struct {
		Group  string `json:"group"`
		Target *struct {
			Version   string `json:"version"`
			Direction string `json:"direction"`
		} `json:"target"`
		Lagging []releaseRunFleetHost `json:"lagging"`
		Offline []releaseRunFleetHost `json:"offline"`
	} `json:"fleet"`
}

type releaseRunFleetHost struct {
	Host     string   `json:"host"`
	Versions []string `json:"versions"`
}

type releaseRunList struct {
	ControlEnabled bool `json:"controlEnabled"`
	Runs           []struct {
		RunID string `json:"runId"`
		State string `json:"state"`
	} `json:"runs"`
}

// runReleaseRun implements `lotan release run <verb> ...`.
func runReleaseRun(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 && (argv[0] == "-h" || argv[0] == "--help") {
		releaseRunUsage(stdout)
		return exitOK
	}
	verb := ""
	if len(argv) > 0 && !strings.HasPrefix(argv[0], "-") {
		verb, argv = argv[0], argv[1:]
	}
	switch verb {
	case releaseRunStatusVerb, releaseRunAttachVerb, releaseRunSoakVerb, releaseRunReviewVerb,
		releaseRunRerunFailedJobsVerb, releaseRunResumeVerb, releaseRunCancelVerb, releaseRunUnfreezeVerb, releaseRunConfirmVerb:
	default:
		return refuseUsage(stderr, fmt.Sprintf("release run: want status, attach, soak, review, rerun-failed-jobs, resume, cancel, unfreeze or confirm, got %q", verb), releaseRunUsage)
	}
	label := releaseSubcommand + " " + releaseRunVerb + " " + verb
	soakAction := ""
	if verb == releaseRunSoakVerb {
		if len(argv) == 0 || strings.HasPrefix(argv[0], "-") {
			return refuseUsage(stderr, label+": want extend or fail", releaseRunUsage)
		}
		soakAction, argv = strings.ToLower(argv[0]), argv[1:]
		if soakAction != releaseRunSoakExtend && soakAction != releaseRunSoakFail {
			return refuseUsage(stderr, fmt.Sprintf("%s: want extend or fail, got %q", label, soakAction), releaseRunUsage)
		}
		label += " " + soakAction
	}

	var (
		hubRepo, runID, step, note, reason, head, verdict, findings, findingsFile string
		planID, controlFile                                                       string
		pr, minutes                                                               int
		workflowRunID                                                             int64
		retry                                                                     bool
	)
	asJSON := opts.json
	fs := newSubcommandFlags(label)
	fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id (default: the current repository)")
	if verb != releaseRunAttachVerb {
		fs.StringVar(&runID, "run", "", "release run id (default: the repository's current run)")
	}
	fs.BoolVar(&asJSON, "json", opts.json, "print the hub's lotan.release.run/v1 JSON document")
	declareReleaseRunVerbFlags(fs, verb, &releaseRunFlagTargets{
		step: &step, note: &note, reason: &reason, head: &head, verdict: &verdict, findings: &findings,
		findingsFile: &findingsFile, pr: &pr, minutes: &minutes, workflowRunID: &workflowRunID,
		retry: &retry, plan: &planID, controlFile: &controlFile,
	})
	if code, ok := parseNoPositional(fs, argv, releaseRunUsage, stdout, stderr); !ok {
		return code
	}
	usageErr := func(msg string) int { return refuseUsage(stderr, label+": "+msg, releaseRunUsage) }

	body := map[string]any{}
	switch verb {
	case releaseRunAttachVerb:
		planID = strings.TrimSpace(planID)
		switch {
		case planID == "":
			return usageErr("--plan is required")
		case strings.TrimSpace(controlFile) == "":
			return usageErr("--control-file is required (a path, or - for stdin)")
		}
		control, err := readJSONInput(controlFile, releaseRunMaxControlBytes)
		if err != nil {
			return usageErr(fmt.Sprintf("reading --control-file: %v", err))
		}
		body["control"] = control
	case releaseRunSoakVerb:
		if strings.TrimSpace(reason) == "" {
			return usageErr("--reason is required")
		}
		body["action"], body["reason"] = soakAction, strings.TrimSpace(reason)
		switch {
		case soakAction == releaseRunSoakExtend && minutes <= 0:
			return usageErr("--minutes must be a positive number of minutes")
		case soakAction == releaseRunSoakFail && fs.Changed("minutes"):
			return usageErr("--minutes applies only to soak extend")
		case soakAction == releaseRunSoakExtend:
			body["minutes"] = minutes
		}
	case releaseRunReviewVerb:
		verdict = strings.ToLower(strings.TrimSpace(verdict))
		switch {
		case pr <= 0:
			return usageErr("--pr must be a positive pull request number")
		case !releaseRunFullSHA.MatchString(strings.TrimSpace(head)):
			return usageErr("--head must be the full 40-character head commit the review covers")
		case verdict != "pass" && verdict != "fail":
			return usageErr("--verdict must be pass or fail")
		case findings != "" && findingsFile != "":
			return usageErr("--findings and --findings-file cannot be combined")
		}
		if findingsFile != "" {
			raw, err := os.ReadFile(findingsFile)
			if err != nil {
				return usageErr(fmt.Sprintf("reading --findings-file: %v", err))
			}
			findings = string(raw)
		}
		findings = strings.TrimSpace(findings)
		if verdict == "fail" && findings == "" {
			return usageErr("a failing verdict needs --findings or --findings-file")
		}
		if len(findings) > releaseRunMaxFindingsBytes {
			return usageErr(fmt.Sprintf("findings are over %d bytes", releaseRunMaxFindingsBytes))
		}
		body["pr"], body["headSha"], body["verdict"] = pr, strings.ToLower(strings.TrimSpace(head)), verdict
		if findings != "" {
			body["findings"] = findings
		}
	case releaseRunRerunFailedJobsVerb:
		r := strings.TrimSpace(reason)
		switch {
		case workflowRunID <= 0:
			return usageErr("--workflow-run must be a positive workflow run id")
		case r == "":
			return usageErr("--reason is required")
		}
		body["workflowRunId"], body["reason"] = workflowRunID, r
	case releaseRunResumeVerb:
		if retry {
			body["retry"] = true
		}
		n, r := strings.TrimSpace(note), strings.TrimSpace(reason)
		if n != "" && r != "" {
			return usageErr("--note and --reason cannot be combined")
		}
		if n == "" {
			n = r
		}
		if n != "" {
			body["note"] = n
		}
	case releaseRunCancelVerb, releaseRunUnfreezeVerb:
		if r := strings.TrimSpace(reason); r != "" {
			body["reason"] = r
		}
	case releaseRunConfirmVerb:
		if n := strings.TrimSpace(note); n != "" {
			body["note"] = n
		}
	}

	repoID, err := resolveReleaseOwnerHubRepo(hubRepo, opts)
	if err != nil {
		return usageErr(err.Error())
	}
	fail := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: %s: %s\n", config.Program, label, fmt.Sprintf(format, args...))
		return exitHubRefused
	}
	hub, err := newReleaseHubClient(stderr, "release runs")
	if err != nil {
		return fail("%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), releaseOwnerTimeout)
	defer cancel()

	// refused words a hub refusal; with --json the hub's error document is
	// echoed first, as `release owner` does.
	refused := func(err error) int {
		var he *hubActionError
		if !errors.As(err, &he) {
			return fail("%v", err)
		}
		if isUnsupportedReleaseOwnerRoute(he) {
			return fail("hub does not support release runs")
		}
		if asJSON && he.code != "" {
			printCompactJSON(stdout, he.body)
		}
		msg := he.Error()
		needsAdmin := releaseRunHumanVerbs[verb] || (verb == releaseRunResumeVerb && retry)
		switch {
		case he.status == http.StatusForbidden && needsAdmin:
			adminVerb := verb
			if verb == releaseRunResumeVerb && retry {
				adminVerb = "resume --retry"
			}
			msg += "; " + adminVerb + " needs an admin token: run it from an operator shell, not the supervisor"
		case he.status == http.StatusConflict && he.code == releaseRunCodeContentsApproved:
			msg += "; a person approved this run's contents: to change them, a person cancels the run and the document is attached again"
		default:
			if hint := he.hint(); hint != "" {
				msg += "; " + hint
			}
		}
		return fail("%s", msg)
	}

	if verb == releaseRunStatusVerb {
		id, none, err := resolveReleaseRunID(ctx, hub, repoID, runID)
		if err != nil {
			return refused(err)
		}
		if none {
			return printReleaseRunNone(stdout, repoID, asJSON)
		}
		raw, err := hub.call(ctx, serverAction{method: http.MethodGet, path: repoPath(repoID, "release-runs", id)})
		if err != nil {
			return refused(err)
		}
		return printReleaseRun(stdout, stderr, raw, asJSON, formatReleaseRunStatus, fail)
	}

	if verb == releaseRunAttachVerb {
		raw, err := hub.call(ctx, serverAction{method: http.MethodPost, path: repoPath(repoID, "release-plans", planID, "control"), body: body})
		if err != nil {
			return refused(err)
		}
		return printReleaseRunAttach(stdout, stderr, raw, asJSON, fail)
	}

	id, none, err := resolveReleaseRunID(ctx, hub, repoID, runID)
	if err != nil {
		return refused(err)
	}
	if none {
		return fail("%s has no release run", repoID)
	}
	path := repoPath(repoID, "release-runs", id)
	switch verb {
	case releaseRunSoakVerb:
		path = repoPath(repoID, "release-runs", id, "soak")
	case releaseRunReviewVerb:
		path = repoPath(repoID, "release-runs", id, "reviews")
	case releaseRunRerunFailedJobsVerb:
		path = repoPath(repoID, "release-runs", id, "rerun-failed-jobs")
	case releaseRunResumeVerb:
		path = repoPath(repoID, "release-runs", id, "resume")
	case releaseRunCancelVerb:
		path = repoPath(repoID, "release-runs", id, "cancel")
	case releaseRunUnfreezeVerb:
		path = repoPath(repoID, "release-runs", id, "unfreeze")
	case releaseRunConfirmVerb:
		stepID, err := resolveReleaseRunStep(ctx, hub, path, step)
		if err != nil {
			var he *hubActionError
			if errors.As(err, &he) {
				return refused(err)
			}
			return fail("%v", err)
		}
		path = repoPath(repoID, "release-runs", id, "steps", stepID, "confirm")
	}
	raw, err := hub.call(ctx, serverAction{method: http.MethodPost, path: path, body: body})
	if err != nil {
		return refused(err)
	}
	printHubWarnings(stderr, raw)
	var reply struct {
		Run json.RawMessage `json:"run"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || len(reply.Run) == 0 {
		return fail("the hub replied with an unreadable document")
	}
	return printReleaseRun(stdout, stderr, reply.Run, asJSON, func(v releaseRunView) string {
		return fmt.Sprintf("release run %s: %s done; run is %s (attempt %d)", v.RunID, releaseRunVerbPhrase(verb, soakAction), v.State, v.Attempt)
	}, fail)
}

type releaseRunFlagTargets struct {
	step, note, reason, head, verdict, findings, findingsFile *string
	plan, controlFile                                         *string
	pr, minutes                                               *int
	workflowRunID                                             *int64
	retry                                                     *bool
}

func declareReleaseRunVerbFlags(fs *pflag.FlagSet, verb string, t *releaseRunFlagTargets) {
	switch verb {
	case releaseRunAttachVerb:
		fs.StringVar(t.plan, "plan", "", "release plan id the document belongs to (required)")
		fs.StringVar(t.controlFile, "control-file", "", "read the lotan.release.control/v1 document from this file, - for stdin (required)")
	case releaseRunSoakVerb:
		fs.IntVar(t.minutes, "minutes", 0, "extend the soak by this many minutes (soak extend)")
		fs.StringVar(t.reason, "reason", "", "why the soak is extended or failed (required)")
	case releaseRunReviewVerb:
		fs.IntVar(t.pr, "pr", 0, "planned pull request number the review covers")
		fs.StringVar(t.head, "head", "", "full head commit SHA the review covers")
		fs.StringVar(t.verdict, "verdict", "", "pass or fail")
		fs.StringVar(t.findings, "findings", "", "what the combined change does that neither side did alone (required for fail)")
		fs.StringVar(t.findingsFile, "findings-file", "", "read the findings from this file")
	case releaseRunRerunFailedJobsVerb:
		fs.Int64Var(t.workflowRunID, "workflow-run", 0, "GitHub Actions workflow run id whose failed jobs should be rerun (required)")
		fs.StringVar(t.reason, "reason", "", "why the failed jobs are being rerun (required)")
	case releaseRunResumeVerb:
		fs.BoolVar(t.retry, "retry", false, "start the next attempt instead of continuing at the stored step")
		fs.StringVar(t.note, "note", "", "note recorded with the decision (required for supervisor resume)")
		fs.StringVar(t.reason, "reason", "", "alias for --note (required for supervisor resume)")
	case releaseRunCancelVerb:
		fs.StringVar(t.reason, "reason", "", "why the run is cancelled")
	case releaseRunUnfreezeVerb:
		fs.StringVar(t.reason, "reason", "", "why the cancelled or released run's freeze is undone")
	case releaseRunConfirmVerb:
		fs.StringVar(t.step, "step", "", "step id (default: the one step waiting for a person)")
		fs.StringVar(t.note, "note", "", "optional note recorded with the confirmation")
	}
}

func releaseRunVerbPhrase(verb, soakAction string) string {
	if verb == releaseRunSoakVerb {
		return "soak " + soakAction
	}
	return verb
}

// resolveReleaseRunID returns want when set, else the repository's current
// run: the newest one still in progress, falling back to the newest run of
// any state. none is true when the repository has no run at all.
func resolveReleaseRunID(ctx context.Context, hub *hubAPIClient, repoID, want string) (id string, none bool, err error) {
	if want = strings.TrimSpace(want); want != "" {
		return want, false, nil
	}
	list, err := listReleaseRuns(ctx, hub, repoID, releaseRunListLimit)
	if err != nil {
		return "", false, err
	}
	if len(list.Runs) == 0 {
		return "", true, nil
	}
	for _, r := range list.Runs {
		if r.State != "released" && r.State != "cancelled" {
			return r.RunID, false, nil
		}
	}
	return list.Runs[0].RunID, false, nil
}

func listReleaseRuns(ctx context.Context, hub *hubAPIClient, repoID string, limit int) (releaseRunList, error) {
	var list releaseRunList
	raw, err := hub.call(ctx, serverAction{method: http.MethodGet, path: fmt.Sprintf("%s?limit=%d", repoPath(repoID, "release-runs"), limit)})
	if err != nil {
		return list, err
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return list, errors.New("the hub replied with an unreadable document")
	}
	return list, nil
}

// resolveReleaseRunStep returns want when set, else the one step of the run
// that waits for a person.
func resolveReleaseRunStep(ctx context.Context, hub *hubAPIClient, runPath, want string) (string, error) {
	if want = strings.TrimSpace(want); want != "" {
		return want, nil
	}
	raw, err := hub.call(ctx, serverAction{method: http.MethodGet, path: runPath})
	if err != nil {
		return "", err
	}
	var v releaseRunView
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", errors.New("the hub replied with an unreadable document")
	}
	var waiting []string
	for _, r := range v.OpenRequests {
		if r.Kind == "confirm" && r.StepID != "" {
			waiting = append(waiting, r.StepID)
		}
	}
	switch len(waiting) {
	case 0:
		return "", fmt.Errorf("run %s has no step waiting for a person", v.RunID)
	case 1:
		return waiting[0], nil
	}
	return "", fmt.Errorf("run %s has %d steps waiting for a person (%s): pass --step", v.RunID, len(waiting), strings.Join(waiting, ", "))
}

// printReleaseRunAttach prints the attach reply: the run document (--json)
// or what the document did to the plan's run.
func printReleaseRunAttach(stdout, stderr io.Writer, raw []byte, asJSON bool, fail func(string, ...any) int) int {
	printHubWarnings(stderr, raw)
	var reply struct {
		Run       json.RawMessage `json:"run"`
		Created   bool            `json:"created"`
		Unchanged bool            `json:"unchanged"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || len(reply.Run) == 0 {
		return fail("the hub replied with an unreadable document")
	}
	did := "contents replaced"
	switch {
	case reply.Created:
		did = "new run"
	case reply.Unchanged:
		did = "unchanged"
	}
	return printReleaseRun(stdout, io.Discard, reply.Run, asJSON, func(v releaseRunView) string {
		return fmt.Sprintf("release plan %s: control document attached (%s); release run %s is %s", v.PlanID, did, v.RunID, v.State)
	}, fail)
}

// printReleaseRun prints the run document raw (--json) or as text.
func printReleaseRun(stdout, stderr io.Writer, raw []byte, asJSON bool, text func(releaseRunView) string, fail func(string, ...any) int) int {
	if asJSON {
		if !printCompactJSON(stdout, raw) {
			return fail("the hub replied with an unreadable document")
		}
		return exitOK
	}
	printHubWarnings(stderr, raw)
	var v releaseRunView
	if err := json.Unmarshal(raw, &v); err != nil {
		return fail("the hub replied with an unreadable document")
	}
	_, _ = fmt.Fprintln(stdout, term.ScrubTerminalText(text(v)))
	return exitOK
}

func printReleaseRunNone(stdout io.Writer, repoID string, asJSON bool) int {
	if asJSON {
		out, err := json.Marshal(map[string]any{"schema": releaseRunSchema, "hubRepoId": repoID, "state": releaseRunNoneState})
		if err != nil {
			return exitError
		}
		_, _ = fmt.Fprintln(stdout, string(out))
		return exitOK
	}
	_, _ = fmt.Fprintln(stdout, term.ScrubTerminalText("release run for "+repoID+": none"))
	return exitOK
}

func formatReleaseRunStatus(v releaseRunView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "release run %s (%s): %s, attempt %d, plan %s", v.RunID, v.HubRepoID, v.State, v.Attempt, v.PlanID)
	if s := v.Soak; s != nil {
		fmt.Fprintf(&b, "\nsoak: %s, ends %s (planned %dm, at most until %s)", s.Outcome, s.EndAt, s.PlannedMinutes, s.MaxEndAt)
		if s.Reason != "" {
			fmt.Fprintf(&b, "\n  reason: %s", s.Reason)
		}
		names := make([]string, 0, len(s.Signals))
		for name := range s.Signals {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			sig := s.Signals[name]
			fmt.Fprintf(&b, "\n  signal %s: %s", name, sig.Status)
			if sig.Detail != "" {
				fmt.Fprintf(&b, " (%s)", sig.Detail)
			}
		}
	}
	if len(v.Steps) > 0 {
		b.WriteString("\nsteps:")
		for _, st := range v.Steps {
			fmt.Fprintf(&b, "\n  %d. %s", st.Seq, st.Kind)
			if st.TargetRepo != "" {
				fmt.Fprintf(&b, " (%s)", st.TargetRepo)
			}
			fmt.Fprintf(&b, ": %s [%s]", st.Status, st.StepID)
		}
	}
	if len(v.OpenRequests) > 0 {
		b.WriteString("\nopen requests:")
		for _, r := range v.OpenRequests {
			fmt.Fprintf(&b, "\n  - %s", r.Kind)
			if r.PR > 0 {
				fmt.Fprintf(&b, " PR #%d", r.PR)
			}
			if r.HeadSHA != "" {
				fmt.Fprintf(&b, " at %s", r.HeadSHA)
			}
			if r.StepID != "" {
				fmt.Fprintf(&b, " step %s", r.StepID)
			}
			if r.Summary != "" {
				fmt.Fprintf(&b, ": %s", r.Summary)
			}
		}
	}
	for _, g := range v.Fleet {
		fmt.Fprintf(&b, "\nfleet %s:", g.Group)
		if g.Target != nil {
			fmt.Fprintf(&b, " target %s (%s)", g.Target.Version, g.Target.Direction)
		}
		fmt.Fprintf(&b, ", lagging %s, offline %s", formatReleaseRunHosts(g.Lagging), formatReleaseRunHosts(g.Offline))
	}
	return b.String()
}

func formatReleaseRunHosts(hosts []releaseRunFleetHost) string {
	if len(hosts) == 0 {
		return "none"
	}
	parts := make([]string, len(hosts))
	for i, h := range hosts {
		parts[i] = h.Host
		if len(h.Versions) > 0 {
			parts[i] += " (" + strings.Join(h.Versions, ", ") + ")"
		}
	}
	return strings.Join(parts, ", ")
}

func releaseRunUsage(w io.Writer) {
	text := fmt.Sprintf(`usage: %[1]s release run status [--hub-repo R] [--run ID] [--json]
       %[1]s release run attach --plan ID --control-file PATH|- [--hub-repo R] [--json]
       %[1]s release run soak extend --minutes N --reason TEXT [--hub-repo R] [--run ID] [--json]
       %[1]s release run soak fail --reason TEXT [--hub-repo R] [--run ID] [--json]
       %[1]s release run review --pr N --head SHA --verdict pass|fail [--findings TEXT | --findings-file PATH] [--hub-repo R] [--run ID] [--json]
       %[1]s release run rerun-failed-jobs --workflow-run ID --reason TEXT [--hub-repo R] [--run ID] [--json]
       %[1]s release run resume [--retry] [--note TEXT | --reason TEXT] [--hub-repo R] [--run ID] [--json]
       %[1]s release run cancel [--reason TEXT] [--hub-repo R] [--run ID] [--json]
       %[1]s release run unfreeze [--reason TEXT] [--hub-repo R] [--run ID] [--json]
       %[1]s release run confirm [--step ID] [--note TEXT] [--hub-repo R] [--run ID] [--json]
`, config.Program)
	_, _ = io.WriteString(w, text)
}
