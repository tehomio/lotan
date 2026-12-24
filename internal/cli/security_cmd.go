package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/term"
)

// securitySubcommand is the top-level `lotan security` family: the operator
// view of the security control plane. It reads and writes lotan-server's
// security store over the Hub API when [server] is enabled, and the
// standalone ~/.lotan/repos/<key>/security.sqlite otherwise. Credential
// rotation executes only on lotan-server. Nothing here ever prints, stores or
// posts a raw secret value: reports are parsed and scrubbed locally first.
const securitySubcommand = "security"

const (
	// securityModeHub and securityModeStandalone name where a command ran.
	securityModeHub        = "hub"
	securityModeStandalone = "standalone"
	// securityHubTimeout bounds one security API call; a manual rotation runs
	// a trusted adapter on the server and can take a while.
	securityHubTimeout = 5 * time.Minute
	// securityOffline is how rotation refuses without a Hub.
	securityOffline = "[server] is not enabled: credential rotation executes only on lotan-server; nothing was rotated"
)

// ---- document ----

// securityDocument is the lotan.security.cli/v1 output envelope. It extends
// security.CLIReport with the facts the stored rows carry (finding ids,
// occurrence counts, linkage) that `show` and `rotate` need.
type securityDocument struct {
	Schema    string                `json:"schema"`
	Command   string                `json:"command"`
	Repo      string                `json:"repo,omitempty"`
	Mode      string                `json:"mode"`
	Findings  []securityFindingDoc  `json:"findings,omitempty"`
	Finding   *securityFindingDoc   `json:"finding,omitempty"`
	Rotations []securityRotationDoc `json:"rotations,omitempty"`
	Rotation  *securityRotationDoc  `json:"rotation,omitempty"`
	Audits    []securityAuditDoc    `json:"audits,omitempty"`
	Audit     *securityAuditDoc     `json:"audit,omitempty"`
	Counts    map[string]int        `json:"counts,omitempty"`
	Message   string                `json:"message,omitempty"`
}

type securityFindingDoc struct {
	FindingID        string            `json:"finding_id"`
	Fingerprint      string            `json:"fingerprint"`
	Kind             string            `json:"kind"`
	Source           string            `json:"source"`
	ExternalID       string            `json:"external_id,omitempty"`
	Severity         string            `json:"severity"`
	Status           string            `json:"status"`
	Title            string            `json:"title"`
	AdvisoryID       string            `json:"advisory_id,omitempty"`
	PackageName      string            `json:"package_name,omitempty"`
	Ecosystem        string            `json:"ecosystem,omitempty"`
	InstalledVersion string            `json:"installed_version,omitempty"`
	FixedVersion     string            `json:"fixed_version,omitempty"`
	FilePath         string            `json:"file_path,omitempty"`
	LineNumber       int               `json:"line_number,omitempty"`
	CommitSHA        string            `json:"commit_sha,omitempty"`
	RuleID           string            `json:"rule_id,omitempty"`
	SecretType       string            `json:"secret_type,omitempty"`
	BeadID           string            `json:"bead_id,omitempty"`
	PRNumber         int               `json:"pr_number,omitempty"`
	RotationID       string            `json:"rotation_id,omitempty"`
	OccurrenceCount  int               `json:"occurrence_count"`
	FirstSeenAt      string            `json:"first_seen_at,omitempty"`
	LastSeenAt       string            `json:"last_seen_at,omitempty"`
	ResolvedAt       string            `json:"resolved_at,omitempty"`
	Detail           map[string]string `json:"detail,omitempty"`
}

type securityRotationDoc struct {
	RotationID   string `json:"rotation_id"`
	RuleName     string `json:"rule_name"`
	TriggerKind  string `json:"trigger_kind"`
	FindingID    string `json:"finding_id,omitempty"`
	ApprovalID   string `json:"approval_id,omitempty"`
	Backend      string `json:"backend"`
	TargetRef    string `json:"target_ref,omitempty"`
	Status       string `json:"status"`
	VerifyPassed *bool  `json:"verify_passed,omitempty"`
	Actor        string `json:"actor,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
	StartedAt    string `json:"started_at,omitempty"`
	CompletedAt  string `json:"completed_at,omitempty"`
}

type securityAuditDoc struct {
	AuditID           string `json:"audit_id"`
	HeadSHA           string `json:"head_sha,omitempty"`
	TriggerKind       string `json:"trigger_kind"`
	BeadID            string `json:"bead_id,omitempty"`
	Status            string `json:"status"`
	MatchedPathsCount int    `json:"matched_paths_count"`
	FindingsCount     int    `json:"findings_count"`
	StartedAt         string `json:"started_at,omitempty"`
	CompletedAt       string `json:"completed_at,omitempty"`
	Summary           string `json:"summary,omitempty"`
}

func securityLine(s string) string { return security.ScrubLine(s, security.MaxFieldBytes) }

func securityTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func securityOptTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return securityTime(*t)
}

func findingDocFromStore(f hubstore.SecurityFinding) securityFindingDoc {
	d := securityFindingDoc{
		FindingID: f.FindingID, Fingerprint: f.Fingerprint, Kind: f.Kind, Source: f.Source,
		ExternalID: securityLine(f.ExternalID), Severity: f.Severity, Status: f.Status,
		Title: security.ScrubLine(f.Title, security.MaxTitleBytes), AdvisoryID: securityLine(f.AdvisoryID),
		PackageName: securityLine(f.PackageName), Ecosystem: securityLine(f.Ecosystem),
		InstalledVersion: securityLine(f.InstalledVersion), FixedVersion: securityLine(f.FixedVersion),
		FilePath: securityLine(f.FilePath), LineNumber: f.LineNumber, CommitSHA: f.CommitSHA,
		RuleID: securityLine(f.RuleID), SecretType: securityLine(f.SecretType), BeadID: f.BeadID,
		PRNumber: f.PRNumber, RotationID: f.RotationID, OccurrenceCount: f.OccurrenceCount,
		FirstSeenAt: securityTime(f.FirstSeenAt), LastSeenAt: securityTime(f.LastSeenAt),
		ResolvedAt: securityOptTime(f.ResolvedAt),
	}
	// A secret leak never carries detail, and no finding shows text near a
	// match unless its tool is known not to be a secret scanner (this also
	// covers rows stored before that rule existed).
	d.Detail = security.ScrubDetailJSON(f.Kind, f.Source, f.RuleID, f.DetailJSON)
	return d
}

// ---- hub wire views (the camelCase documents internal/hubserver serves) ----

type hubSecurityFinding struct {
	FindingID        string            `json:"findingId"`
	Fingerprint      string            `json:"fingerprint"`
	Kind             string            `json:"kind"`
	Source           string            `json:"source"`
	ExternalID       string            `json:"externalId"`
	Severity         string            `json:"severity"`
	Status           string            `json:"status"`
	Title            string            `json:"title"`
	AdvisoryID       string            `json:"advisoryId"`
	PackageName      string            `json:"packageName"`
	Ecosystem        string            `json:"ecosystem"`
	InstalledVersion string            `json:"installedVersion"`
	FixedVersion     string            `json:"fixedVersion"`
	FilePath         string            `json:"filePath"`
	LineNumber       int               `json:"lineNumber"`
	CommitSHA        string            `json:"commitSha"`
	RuleID           string            `json:"ruleId"`
	SecretType       string            `json:"secretType"`
	BeadID           string            `json:"beadId"`
	PRNumber         int               `json:"prNumber"`
	RotationID       string            `json:"rotationId"`
	OccurrenceCount  int               `json:"occurrenceCount"`
	FirstSeenAt      string            `json:"firstSeenAt"`
	LastSeenAt       string            `json:"lastSeenAt"`
	ResolvedAt       string            `json:"resolvedAt"`
	Detail           map[string]string `json:"detail"`
}

func (f hubSecurityFinding) doc() securityFindingDoc {
	d := securityFindingDoc{
		FindingID: f.FindingID, Fingerprint: f.Fingerprint, Kind: f.Kind, Source: f.Source,
		ExternalID: securityLine(f.ExternalID), Severity: f.Severity, Status: f.Status,
		Title: security.ScrubLine(f.Title, security.MaxTitleBytes), AdvisoryID: securityLine(f.AdvisoryID),
		PackageName: securityLine(f.PackageName), Ecosystem: securityLine(f.Ecosystem),
		InstalledVersion: securityLine(f.InstalledVersion), FixedVersion: securityLine(f.FixedVersion),
		FilePath: securityLine(f.FilePath), LineNumber: f.LineNumber, CommitSHA: f.CommitSHA,
		RuleID: securityLine(f.RuleID), SecretType: securityLine(f.SecretType), BeadID: f.BeadID,
		PRNumber: f.PRNumber, RotationID: f.RotationID, OccurrenceCount: f.OccurrenceCount,
		FirstSeenAt: f.FirstSeenAt, LastSeenAt: f.LastSeenAt, ResolvedAt: f.ResolvedAt,
	}
	d.Detail = security.ScrubDetail(security.Kind(f.Kind), f.Source, f.RuleID, f.Detail)
	return d
}

type hubSecurityRotation struct {
	RotationID   string `json:"rotationId"`
	RuleName     string `json:"ruleName"`
	TriggerKind  string `json:"triggerKind"`
	FindingID    string `json:"findingId"`
	ApprovalID   string `json:"approvalId"`
	Backend      string `json:"backend"`
	TargetRef    string `json:"targetRef"`
	Status       string `json:"status"`
	VerifyPassed *bool  `json:"verifyPassed"`
	Actor        string `json:"actor"`
	ErrorMessage string `json:"errorMessage"`
	StartedAt    string `json:"startedAt"`
	CompletedAt  string `json:"completedAt"`
}

func (r hubSecurityRotation) doc() securityRotationDoc {
	return securityRotationDoc{
		RotationID: r.RotationID, RuleName: r.RuleName, TriggerKind: r.TriggerKind, FindingID: r.FindingID,
		ApprovalID: r.ApprovalID, Backend: r.Backend, TargetRef: securityLine(r.TargetRef), Status: r.Status,
		VerifyPassed: r.VerifyPassed, Actor: securityLine(r.Actor),
		ErrorMessage: security.ScrubText(r.ErrorMessage, security.MaxFieldBytes),
		StartedAt:    r.StartedAt, CompletedAt: r.CompletedAt,
	}
}

type hubSecurityAudit struct {
	AuditID           string `json:"auditId"`
	HeadSHA           string `json:"headSha"`
	TriggerKind       string `json:"triggerKind"`
	BeadID            string `json:"beadId"`
	Status            string `json:"status"`
	MatchedPathsCount int    `json:"matchedPathsCount"`
	FindingsCount     int    `json:"findingsCount"`
	StartedAt         string `json:"startedAt"`
	CompletedAt       string `json:"completedAt"`
	Summary           string `json:"summary"`
}

func (a hubSecurityAudit) doc() securityAuditDoc {
	return securityAuditDoc{
		AuditID: a.AuditID, HeadSHA: a.HeadSHA, TriggerKind: a.TriggerKind, BeadID: a.BeadID, Status: a.Status,
		MatchedPathsCount: a.MatchedPathsCount, FindingsCount: a.FindingsCount,
		StartedAt: a.StartedAt, CompletedAt: a.CompletedAt, Summary: securityLine(a.Summary),
	}
}

type hubSecuritySummary struct {
	OpenTotal        int                `json:"openTotal"`
	OpenSecretLeaks  int                `json:"openSecretLeaks"`
	BySeverity       map[string]int     `json:"bySeverity"`
	ByKind           map[string]int     `json:"byKind"`
	ByStatus         map[string]int     `json:"byStatus"`
	PendingRotations int                `json:"pendingRotations"`
	Audits           []hubSecurityAudit `json:"audits"`
}

// ---- environment: Hub or standalone store ----

// securityEnv is where one `lotan security` verb runs: a Hub client when
// [server] is enabled, else the repository's standalone store.
type securityEnv struct {
	command string
	asJSON  bool
	stdout  io.Writer
	stderr  io.Writer
	hub     *hubAPIClient // nil when standalone
	repoID  string
	storeAt string // standalone store path
}

func (e *securityEnv) mode() string {
	if e.hub != nil {
		return securityModeHub
	}
	return securityModeStandalone
}

func (e *securityEnv) doc() securityDocument {
	return securityDocument{Schema: security.SchemaCLI, Command: e.command, Repo: e.repoID, Mode: e.mode()}
}

// securityPrintf writes formatted text to w with secrets redacted and terminal
// escapes neutralised. Every stderr line of a security verb goes through it:
// Hub replies and operator input can both carry credential bytes.
func securityPrintf(w io.Writer, format string, args ...any) {
	line := security.ScrubText(fmt.Sprintf(format, args...), 0)
	_, _ = io.WriteString(w, term.ScrubTerminalText(line))
}

// securityRefuseUsage is refuseUsage with the message secret-redacted first.
func securityRefuseUsage(stderr io.Writer, msg string, usage func(io.Writer)) int {
	return refuseUsage(stderr, security.ScrubText(msg, 0), usage)
}

// emit prints doc as the --json document, or text as the operator view.
func (e *securityEnv) emit(doc securityDocument, text string) {
	emitTo(e.stdout, e.stderr, doc, term.ScrubTerminalText(text), e.asJSON)
}

// fail reports an error and returns the exit code: a Hub refusal or a missing
// Hub exits 1, a local failure 2. With --json the refusal is also a document.
func (e *securityEnv) fail(code int, format string, args ...any) int {
	msg := fmt.Sprintf(format, args...)
	securityPrintf(e.stderr, "%s: security %s: %s\n", config.Program, e.command, msg)
	if e.asJSON {
		doc := e.doc()
		doc.Message = security.ScrubText(msg, security.MaxFieldBytes)
		emitTo(e.stdout, e.stderr, doc, "", true)
	}
	return code
}

// openSecurityEnv resolves where command runs. flags carries --hub-repo and
// --hub-token-file. A Hub is used when [server] is enabled; otherwise the
// standalone store of the repository --repo / the working directory names.
func openSecurityEnv(command string, opts options, asJSON bool, hubRepo, tokenFile string, stdout, stderr io.Writer) (*securityEnv, int) {
	e := &securityEnv{command: command, asJSON: asJSON, stdout: stdout, stderr: stderr}
	cfg, cfgErr := buildConfig(opts)
	var server config.Server
	if cfgErr == nil {
		server = serverFor(cfg)
	} else if home, err := os.UserHomeDir(); err == nil {
		if s, serr := config.LoadServer(home); serr == nil {
			server = s
		}
	}
	if server.Enabled {
		if code := e.connectHub(server, cfg, cfgErr, hubRepo, tokenFile); code != exitOK {
			return nil, code
		}
		return e, exitOK
	}
	if command == "rotate" {
		return nil, e.fail(exitHubRefused, "%s", securityOffline)
	}
	if cfgErr != nil {
		return nil, e.fail(exitError, "%v", cfgErr)
	}
	// The standalone store is keyed by layout.RepoKey, the same key the
	// standalone SecurityFlow reads and writes; --hub-repo names a Hub
	// repository and so does not apply here.
	var err error
	e.storeAt, e.repoID, err = standaloneSecurityStore(cfg.RepoRoot)
	if err != nil {
		return nil, e.fail(exitError, "%v", err)
	}
	return e, exitOK
}

func (e *securityEnv) connectHub(server config.Server, cfg config.Config, cfgErr error, hubRepo, tokenFile string) int {
	base, err := supervisorHubURL(server.Address)
	if err != nil {
		return e.fail(exitHubRefused, "%v", err)
	}
	// Fail closed on an unreadable or unsafe token file rather than sending
	// the request unauthenticated.
	token, err := readHubToken(hubAdminTokenFile(server, tokenFile))
	if err != nil {
		return e.fail(exitHubRefused, "hub token: %v", err)
	}
	e.hub = &hubAPIClient{
		base:  base,
		token: func() string { return token },
		// Redirects are never followed, so the bearer token cannot travel
		// to another host.
		http: netutil.NewHTTPClient(securityHubTimeout, true),
	}
	e.repoID = hubRepo
	if e.repoID == "" {
		if cfgErr != nil {
			return e.fail(exitError, "cannot name this repository to lotan-server (%v); pass --hub-repo", cfgErr)
		}
		if e.repoID, err = hubRepoIDFor(cfg); err != nil {
			return e.fail(exitError, "%v; pass --hub-repo", err)
		}
	}
	return exitOK
}

// do sends one hub request and returns the reply body.
func (e *securityEnv) do(method, path string, body any) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), securityHubTimeout)
	defer cancel()
	return e.hub.call(ctx, serverAction{method: method, path: path, body: body})
}

// call is do for a verb with nothing to add to a refusal: the failure is
// already reported and code is the final exit code (nil raw).
func (e *securityEnv) call(method, path string, body any) (raw []byte, code int) {
	raw, err := e.do(method, path, body)
	if err != nil {
		return nil, e.fail(exitHubRefused, "%v", err)
	}
	return raw, exitOK
}

func (e *securityEnv) repoPath(parts ...string) string {
	return repoPath(e.repoID, append([]string{"security"}, parts...)...)
}

// store opens the standalone store. A read of a repository that never
// recorded anything reports (nil, nil): an absent store is simply empty.
func (e *securityEnv) store(create bool) (hubstore.SecurityStore, error) {
	if _, err := os.Stat(e.storeAt); errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil, nil
		}
		if err := fspath.EnsurePrivateDir(filepath.Dir(e.storeAt)); err != nil {
			return nil, err
		}
	}
	return hubstore.OpenSecuritySQLite(context.Background(), e.storeAt)
}

// ---- dispatch ----

type securityVerb struct {
	name  string
	usage string
}

var securityVerbs = []securityVerb{
	{"status", "status [--hub-repo R] [--json]"},
	{"list", "list [--kind K] [--severity S] [--status S] [--source SRC] [--hub-repo R] [--json]"},
	{"show", "show [--hub-repo R] [--json] FINDING_ID"},
	{"record", "record --source SRC [--format F] [--commit-sha SHA] [--hub-repo R] [--json] FILE|-"},
	{"audit", "audit [--list] [--hub-repo R] [--json]"},
	{"rotate", "rotate --rule NAME [--force] [--finding ID] [--lease-id ID] [--previous-accessor ID] [--hub-repo R] [--json]\n       " +
		config.Program + " security rotate --list [--rule NAME] [--rotation-status S] [--hub-repo R] [--json]"},
}

// securityRunner is the handler of a verb, or nil.
func securityRunner(verb string) func(argv []string, opts options, stdout, stderr io.Writer) int {
	switch verb {
	case "status":
		return runSecurityStatus
	case "list":
		return runSecurityList
	case "show":
		return runSecurityShow
	case "record":
		return runSecurityRecord
	case "audit":
		return runSecurityAudit
	case "rotate":
		return runSecurityRotate
	}
	return nil
}

// runSecuritySubcommand dispatches `lotan security <verb>`.
func runSecuritySubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		securityUsage(stderr)
		return exitUsage
	}
	verb, rest := argv[0], argv[1:]
	if verb == "-h" || verb == "--help" {
		out := newCommandWriter(stdout)
		securityUsage(out)
		if out.failed() {
			return exitUsage
		}
		return exitOK
	}
	if run := securityRunner(verb); run != nil {
		return run(rest, opts, stdout, stderr)
	}
	securityPrintf(stderr, "%s: unknown security verb %q\n", config.Program, verb)
	securityUsage(stderr)
	return exitUsage
}

func securityUsage(w io.Writer) {
	var b strings.Builder
	b.WriteString("usage: " + config.Program + " security [-h] {status,list,show,record,audit,rotate} ...\n\n")
	b.WriteString("Security findings, CVE and secret-leak triage, and credential rotation.\n")
	b.WriteString("With [server] enabled these call lotan-server; otherwise they use the\n")
	b.WriteString("repository's standalone store (~/.lotan/repos/<key>/security.sqlite).\n")
	b.WriteString("Raw secret values are never printed, stored or posted.\n\ncommands:\n")
	for _, v := range securityVerbs {
		b.WriteString("  " + config.Program + " security " + v.usage + "\n")
	}
	b.WriteString("\n`record` parses a scanner report (generic|govulncheck|trivy|gitleaks|sarif) and\n")
	b.WriteString("redacts it locally before posting it to the Hub or writing the standalone store.\n")
	b.WriteString("`rotate` and on-demand `audit` run only on lotan-server and refuse without a Hub.\n")
	_, _ = io.WriteString(w, b.String())
}

func securityVerbUsage(name string) func(io.Writer) {
	return func(w io.Writer) {
		for _, v := range securityVerbs {
			if v.name == name {
				_, _ = io.WriteString(w, "usage: "+config.Program+" security "+v.usage+"\n")
				return
			}
		}
	}
}

// securityFlags is the flag set every verb shares.
type securityFlags struct {
	fs        *pflag.FlagSet
	asJSON    bool
	hubRepo   string
	tokenFile string
}

func newSecurityFlags(verb string, opts options) *securityFlags {
	f := &securityFlags{fs: newSubcommandFlags(securitySubcommand + " " + verb), asJSON: opts.json}
	f.fs.BoolVar(&f.asJSON, "json", opts.json, "print the lotan.security.cli/v1 JSON document")
	f.fs.StringVar(&f.hubRepo, "hub-repo", "", "hub repository id (default: derived from this repository)")
	registerHubTokenFile(f.fs, &f.tokenFile)
	return f
}

// parse parses argv with exactly positionals positional arguments.
func (f *securityFlags) parse(verb string, argv []string, positionals int, stdout, stderr io.Writer) (int, bool) {
	usage := securityVerbUsage(verb)
	if code, ok := parseSubcommand(f.fs, argv, usage, stdout, stderr); !ok {
		return code, false
	}
	return refuseExtras(f.fs, positionals, usage, stderr)
}

func (f *securityFlags) open(verb string, opts options, stdout, stderr io.Writer) (*securityEnv, int) {
	return openSecurityEnv(verb, opts, f.asJSON, f.hubRepo, f.tokenFile, stdout, stderr)
}

// ---- status ----

func runSecurityStatus(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSecurityFlags("status", opts)
	if code, ok := f.parse("status", argv, 0, stdout, stderr); !ok {
		return code
	}
	e, code := f.open("status", opts, stdout, stderr)
	if e == nil {
		return code
	}
	var sum hubSecuritySummary
	if e.hub != nil {
		raw, code := e.call(http.MethodGet, e.repoPath("summary"), nil)
		if raw == nil {
			return code
		}
		if json.Unmarshal(raw, &sum) != nil {
			return e.fail(exitHubRefused, "the hub replied with an unreadable document")
		}
	} else {
		local, err := localSecuritySummary(e)
		if err != nil {
			return e.fail(exitError, "%v", err)
		}
		sum = local
	}
	doc := e.doc()
	doc.Counts = map[string]int{"open": sum.OpenTotal, "open_secret_leaks": sum.OpenSecretLeaks, "pending_rotations": sum.PendingRotations}
	for k, v := range sum.BySeverity {
		doc.Counts["severity."+k] = v
	}
	for k, v := range sum.ByKind {
		doc.Counts["kind."+k] = v
	}
	for k, v := range sum.ByStatus {
		doc.Counts["status."+k] = v
	}
	for _, a := range sum.Audits {
		doc.Audits = append(doc.Audits, a.doc())
	}
	e.emit(doc, securityStatusText(e, sum))
	return exitOK
}

func localSecuritySummary(e *securityEnv) (hubSecuritySummary, error) {
	sum := hubSecuritySummary{BySeverity: map[string]int{}, ByKind: map[string]int{}, ByStatus: map[string]int{}}
	st, err := e.store(false)
	if err != nil || st == nil {
		return sum, err
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	findings, err := st.ListSecurityFindings(ctx, hubstore.SecurityFindingFilter{})
	if err != nil {
		return sum, err
	}
	for _, f := range findings {
		sum.ByStatus[f.Status]++
		switch security.Status(f.Status) {
		case security.StatusOpen, security.StatusTriaged, security.StatusPRLinked:
			sum.OpenTotal++
			sum.BySeverity[f.Severity]++
			sum.ByKind[f.Kind]++
			if f.Kind == string(security.KindSecretLeak) {
				sum.OpenSecretLeaks++
			}
		}
	}
	rotations, err := st.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{})
	if err != nil {
		return sum, err
	}
	for _, r := range rotations {
		if r.Status == security.RotationPendingApproval || r.Status == security.RotationRunning {
			sum.PendingRotations++
		}
	}
	if sum.Audits, err = localAudits(ctx, st, e.repoID); err != nil {
		return sum, err
	}
	return sum, nil
}

func localAudits(ctx context.Context, st hubstore.SecurityStore, repoID string) ([]hubSecurityAudit, error) {
	rows, err := st.ListSecurityAudits(ctx, repoID)
	if err != nil {
		return nil, err
	}
	out := make([]hubSecurityAudit, 0, len(rows))
	for _, a := range rows {
		out = append(out, hubSecurityAudit{
			AuditID: a.AuditID, HeadSHA: a.HeadSHA, TriggerKind: a.TriggerKind, BeadID: a.BeadID, Status: a.Status,
			MatchedPathsCount: a.MatchedPathsCount, FindingsCount: a.FindingsCount,
			StartedAt: securityTime(a.StartedAt), CompletedAt: securityOptTime(a.CompletedAt), Summary: a.Summary,
		})
	}
	return out, nil
}

func countsText(m map[string]int) string {
	if len(m) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

func securityStatusText(e *securityEnv, s hubSecuritySummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "security status for %s (%s)\n", e.repoID, e.mode())
	fmt.Fprintf(&b, "open findings: %d (secret leaks: %d)\n", s.OpenTotal, s.OpenSecretLeaks)
	fmt.Fprintf(&b, "  by severity: %s\n", countsText(s.BySeverity))
	fmt.Fprintf(&b, "  by kind: %s\n", countsText(s.ByKind))
	fmt.Fprintf(&b, "pending rotations: %d\n", s.PendingRotations)
	if len(s.Audits) == 0 {
		b.WriteString("last audit: none\n")
	} else {
		a := s.Audits[0]
		fmt.Fprintf(&b, "last audit: %s %s (%d finding(s))\n", a.Status, a.StartedAt, a.FindingsCount)
	}
	return b.String()
}

// ---- list / show ----

func runSecurityList(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSecurityFlags("list", opts)
	var kind, severity, status, source string
	f.fs.StringVar(&kind, "kind", "", "only findings of this kind (cve, secret_leak, sast, appsec_audit)")
	f.fs.StringVar(&severity, "severity", "", "only findings of this severity (critical, high, medium, low, info)")
	f.fs.StringVar(&status, "status", "", "only findings in this status (open, triaged, pr_linked, fixed, dismissed, contained)")
	f.fs.StringVar(&source, "source", "", "only findings from this ingest source")
	if code, ok := f.parse("list", argv, 0, stdout, stderr); !ok {
		return code
	}
	switch {
	case kind != "" && !security.Kind(kind).Valid():
		return securityRefuseUsage(stderr, fmt.Sprintf("security list: invalid --kind %q", kind), securityVerbUsage("list"))
	case severity != "" && !security.Severity(severity).Valid():
		return securityRefuseUsage(stderr, fmt.Sprintf("security list: invalid --severity %q", severity), securityVerbUsage("list"))
	case status != "" && !security.Status(status).Valid():
		return securityRefuseUsage(stderr, fmt.Sprintf("security list: invalid --status %q", status), securityVerbUsage("list"))
	}
	e, code := f.open("list", opts, stdout, stderr)
	if e == nil {
		return code
	}
	var rows []securityFindingDoc
	if e.hub != nil {
		q := url.Values{}
		for k, v := range map[string]string{"kind": kind, "severity": severity, "status": status, "source": source} {
			if v != "" {
				q.Set(k, v)
			}
		}
		path := e.repoPath("findings")
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		raw, code := e.call(http.MethodGet, path, nil)
		if raw == nil {
			return code
		}
		var reply struct {
			Findings []hubSecurityFinding `json:"findings"`
		}
		if json.Unmarshal(raw, &reply) != nil {
			return e.fail(exitHubRefused, "the hub replied with an unreadable document")
		}
		for _, h := range reply.Findings {
			rows = append(rows, h.doc())
		}
	} else {
		st, err := e.store(false)
		if err != nil {
			return e.fail(exitError, "%v", err)
		}
		if st != nil {
			defer func() { _ = st.Close() }()
			stored, err := st.ListSecurityFindings(context.Background(), hubstore.SecurityFindingFilter{
				Kind: kind, Severity: severity, Status: status, Source: source,
			})
			if err != nil {
				return e.fail(exitError, "%v", err)
			}
			for _, r := range stored {
				rows = append(rows, findingDocFromStore(r))
			}
		}
	}
	doc := e.doc()
	doc.Findings = rows
	doc.Counts = map[string]int{"total": len(rows)}
	e.emit(doc, securityListText(rows))
	return exitOK
}

func securityListText(rows []securityFindingDoc) string {
	if len(rows) == 0 {
		return "no security findings"
	}
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%s  %-8s %-11s %-9s %s%s\n", r.FindingID, r.Severity, r.Kind, r.Status, r.Title, securityWhere(r))
	}
	return b.String()
}

// securityWhere names what a finding is about, from non-secret coordinates.
func securityWhere(r securityFindingDoc) string {
	switch {
	case r.PackageName != "":
		return " (" + r.PackageName + ")"
	case r.FilePath != "" && r.LineNumber > 0:
		return fmt.Sprintf(" (%s:%d)", r.FilePath, r.LineNumber)
	case r.FilePath != "":
		return " (" + r.FilePath + ")"
	}
	return ""
}

func runSecurityShow(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSecurityFlags("show", opts)
	if code, ok := f.parse("show", argv, 1, stdout, stderr); !ok {
		return code
	}
	id := strings.TrimSpace(f.fs.Arg(0))
	if id == "" {
		return securityRefuseUsage(stderr, "security show takes exactly one FINDING_ID", securityVerbUsage("show"))
	}
	e, code := f.open("show", opts, stdout, stderr)
	if e == nil {
		return code
	}
	var found *securityFindingDoc
	if e.hub != nil {
		raw, code := e.call(http.MethodGet, e.repoPath("findings", id), nil)
		if raw == nil {
			return code
		}
		var h hubSecurityFinding
		if json.Unmarshal(raw, &h) != nil {
			return e.fail(exitHubRefused, "the hub replied with an unreadable document")
		}
		d := h.doc()
		found = &d
	} else {
		st, err := e.store(false)
		if err != nil {
			return e.fail(exitError, "%v", err)
		}
		if st != nil {
			defer func() { _ = st.Close() }()
			rows, err := st.ListSecurityFindings(context.Background(), hubstore.SecurityFindingFilter{})
			if err != nil {
				return e.fail(exitError, "%v", err)
			}
			for _, r := range rows {
				if r.FindingID == id || r.Fingerprint == id {
					d := findingDocFromStore(r)
					found = &d
					break
				}
			}
		}
	}
	if found == nil {
		return e.fail(exitHubRefused, "no such security finding: %s", security.ScrubLine(id, 128))
	}
	doc := e.doc()
	doc.Finding = found
	e.emit(doc, securityShowText(*found))
	return exitOK
}

func securityShowText(r securityFindingDoc) string {
	var b strings.Builder
	line := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%-17s %s\n", k+":", v)
		}
	}
	line("finding", r.FindingID)
	line("title", r.Title)
	line("kind", r.Kind)
	line("severity", r.Severity)
	line("status", r.Status)
	line("source", r.Source)
	line("fingerprint", r.Fingerprint)
	line("advisory", r.AdvisoryID)
	line("package", r.PackageName)
	line("ecosystem", r.Ecosystem)
	line("installed", r.InstalledVersion)
	line("fixed in", r.FixedVersion)
	line("file", r.FilePath)
	if r.LineNumber > 0 {
		line("line", fmt.Sprint(r.LineNumber))
	}
	line("commit", r.CommitSHA)
	line("rule", r.RuleID)
	line("secret type", r.SecretType)
	line("bead", r.BeadID)
	if r.PRNumber > 0 {
		line("pull request", fmt.Sprintf("#%d", r.PRNumber))
	}
	line("rotation", r.RotationID)
	line("occurrences", fmt.Sprint(r.OccurrenceCount))
	line("first seen", r.FirstSeenAt)
	line("last seen", r.LastSeenAt)
	line("resolved", r.ResolvedAt)
	keys := make([]string, 0, len(r.Detail))
	for k := range r.Detail {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		line("detail."+k, r.Detail[k])
	}
	return b.String()
}

// ---- record ----

// nativeSecurityFormats are the report formats security.Parse reads.
var nativeSecurityFormats = map[string]bool{
	security.SourceGeneric: true, security.SourceGovulncheck: true, security.SourceTrivy: true,
	security.SourceGitleaks: true, security.SourceSARIF: true,
}

func runSecurityRecord(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSecurityFlags("record", opts)
	var source, format, commitSHA string
	f.fs.StringVar(&source, "source", "", "ingest source name, e.g. govulncheck, trivy, gitleaks (required)")
	f.fs.StringVar(&format, "format", "", "report format: generic, govulncheck, trivy, gitleaks or sarif (default: the source when it names one, else generic)")
	f.fs.StringVar(&commitSHA, "commit-sha", "", "commit the scan ran against, for entries that carry none")
	if code, ok := f.parse("record", argv, 1, stdout, stderr); !ok {
		return code
	}
	usage := securityVerbUsage("record")
	if err := security.ValidateSource(source); err != nil {
		return securityRefuseUsage(stderr, "security record: --source must name an ingest source (lowercase letters, digits, . _ -)", usage)
	}
	if security.IsReservedPollSource(source) {
		return securityRefuseUsage(stderr, fmt.Sprintf("security record: source %q is reserved for server-side GitHub alert polling", source), usage)
	}
	if format == "" {
		format = security.SourceGeneric
		if nativeSecurityFormats[source] {
			format = source
		}
	}
	if !nativeSecurityFormats[format] {
		return securityRefuseUsage(stderr, fmt.Sprintf("security record: unknown --format %q", format), usage)
	}
	if f.fs.NArg() != 1 || strings.TrimSpace(f.fs.Arg(0)) == "" {
		return securityRefuseUsage(stderr, "security record: a report FILE (or - for stdin) is required", usage)
	}
	e, code := f.open("record", opts, stdout, stderr)
	if e == nil {
		return code
	}
	findings, code := parseSecurityReport(e, f.fs.Arg(0), format, source, commitSHA)
	if findings == nil {
		return code
	}
	received, stored, code := recordSecurityFindings(e, source, commitSHA, findings)
	if code != exitOK {
		return code
	}
	doc := e.doc()
	doc.Counts = map[string]int{"received": received, "stored": stored}
	doc.Message = fmt.Sprintf("recorded %d of %d finding(s) from %s", stored, received, source)
	e.emit(doc, doc.Message+" ("+e.mode()+")")
	return exitOK
}

// readSecurityReport reads a report file, or stdin for "-", bounded by the
// ingest limit.
func readSecurityReport(path string) ([]byte, error) {
	var r io.Reader = os.Stdin
	if path != "-" {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = file.Close() }()
		r = file
	}
	data, err := io.ReadAll(io.LimitReader(r, security.MaxIngestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > security.MaxIngestBytes {
		return nil, security.ErrTooLarge
	}
	return data, nil
}

// parseSecurityReport parses and scrubs the report locally and re-checks
// every finding for raw secrets, so nothing unredacted leaves this process.
// A nil result is a failure already reported (code is final); an empty
// report is a non-nil empty slice.
func parseSecurityReport(e *securityEnv, path, format, source, commitSHA string) ([]security.Finding, int) {
	data, err := readSecurityReport(path)
	if err != nil {
		return nil, e.fail(exitError, "reading the report: %s", security.ScrubLine(err.Error(), 256))
	}
	findings, err := security.Parse(format, data, security.ParseOptions{Repo: e.repoID, CommitSHA: commitSHA, Source: source})
	if err != nil {
		return nil, e.fail(exitError, "parsing the %s report: %s", format, security.ScrubLine(err.Error(), 256))
	}
	if findings == nil {
		findings = []security.Finding{}
	}
	for i := range findings {
		findings[i].Source = source
		findings[i].Repo = e.repoID
		if err := findings[i].Validate(); err != nil {
			return nil, e.fail(exitError, "finding %d is invalid: %s", i, security.ScrubLine(err.Error(), 256))
		}
		if err := security.AssertFindingClean(findings[i]); err != nil {
			return nil, e.fail(exitError, "finding %d was blocked: it still carries a suspected raw credential", i)
		}
	}
	return findings, exitOK
}

// recordSecurityFindings posts the redacted findings to the Hub, or writes
// them to the standalone store.
func recordSecurityFindings(e *securityEnv, source, commitSHA string, findings []security.Finding) (received, stored, code int) {
	if len(findings) == 0 {
		return 0, 0, exitOK
	}
	if e.hub == nil {
		return recordSecurityLocal(e, findings)
	}
	q := url.Values{"hub_repo_id": {e.repoID}, "format": {security.SourceGeneric}}
	if commitSHA != "" {
		q.Set("commit_sha", commitSHA)
	}
	path := "/api/v1/security/ingest/" + url.PathEscape(source) + "?" + q.Encode()
	for _, batch := range security.Batches(findings) {
		raw, code := e.call(http.MethodPost, path, security.Batch{
			Schema: security.SchemaFinding, Source: source, Repo: e.repoID, Findings: batch,
		})
		if raw == nil {
			return received, stored, code
		}
		var reply struct {
			Received int `json:"received"`
			Stored   int `json:"stored"`
		}
		if json.Unmarshal(raw, &reply) != nil {
			return received, stored, e.fail(exitHubRefused, "the hub replied with an unreadable document")
		}
		received += reply.Received
		stored += reply.Stored
	}
	return received, stored, exitOK
}

func recordSecurityLocal(e *securityEnv, findings []security.Finding) (received, stored, code int) {
	st, err := e.store(true)
	if err != nil {
		return 0, 0, e.fail(exitError, "%v", err)
	}
	defer func() { _ = st.Close() }()
	now := time.Now().UTC()
	for _, f := range findings {
		received++
		if _, err := hubserver.UpsertIngestedSecurityFinding(context.Background(), st, e.repoID, f, now, true); err != nil {
			if errors.Is(err, hubstore.ErrSecretEchoBlocked) || errors.Is(err, security.ErrRawSecret) {
				return received, stored, e.fail(exitError, "finding rejected: suspected raw credential; nothing further was written")
			}
			return received, stored, e.fail(exitError, "%s", security.ScrubLine(err.Error(), 256))
		}
		stored++
	}
	return received, stored, exitOK
}

// ---- audit ----

// newSecurityAuditFlags builds the audit verb's flag set and returns the
// shared flags plus the --list target. The QA probe guard parses with it too.
func newSecurityAuditFlags(opts options) (*securityFlags, *bool) {
	f := newSecurityFlags("audit", opts)
	list := new(bool)
	f.fs.BoolVar(list, "list", false, "list recorded AppSec audits instead of triggering one")
	return f, list
}

func runSecurityAudit(argv []string, opts options, stdout, stderr io.Writer) int {
	f, listTarget := newSecurityAuditFlags(opts)
	if code, ok := f.parse("audit", argv, 0, stdout, stderr); !ok {
		return code
	}
	e, code := f.open("audit", opts, stdout, stderr)
	if e == nil {
		return code
	}
	if *listTarget {
		return securityAuditList(e)
	}
	if e.hub == nil {
		return e.fail(exitHubRefused, "[server] is not enabled: an on-demand AppSec audit runs only on lotan-server (`%s security audit --list` shows recorded audits)", config.Program)
	}
	raw, code := e.call(http.MethodPost, e.repoPath("audit"), nil)
	if raw == nil {
		return code
	}
	var a hubSecurityAudit
	if json.Unmarshal(raw, &a) != nil {
		return e.fail(exitHubRefused, "the hub replied with an unreadable document")
	}
	d := a.doc()
	doc := e.doc()
	doc.Audit = &d
	text := fmt.Sprintf("audit %s: %s", d.AuditID, d.Status)
	if d.BeadID != "" {
		text += " (bead " + d.BeadID + ")"
	}
	if d.Summary != "" {
		text += "\n" + d.Summary
	}
	e.emit(doc, text)
	return exitOK
}

func securityAuditList(e *securityEnv) int {
	var audits []hubSecurityAudit
	if e.hub != nil {
		raw, code := e.call(http.MethodGet, e.repoPath("summary"), nil)
		if raw == nil {
			return code
		}
		var sum hubSecuritySummary
		if json.Unmarshal(raw, &sum) != nil {
			return e.fail(exitHubRefused, "the hub replied with an unreadable document")
		}
		audits = sum.Audits
	} else {
		sum, err := localSecuritySummary(e)
		if err != nil {
			return e.fail(exitError, "%v", err)
		}
		audits = sum.Audits
	}
	doc := e.doc()
	var b strings.Builder
	for _, a := range audits {
		d := a.doc()
		doc.Audits = append(doc.Audits, d)
		fmt.Fprintf(&b, "%s  %-9s %-9s %d finding(s)  %s\n", d.AuditID, d.Status, d.TriggerKind, d.FindingsCount, d.StartedAt)
	}
	doc.Counts = map[string]int{"total": len(audits)}
	if len(audits) == 0 {
		b.WriteString("no security audits recorded")
	}
	e.emit(doc, b.String())
	return exitOK
}

// ---- rotate ----

// securityRotateArgs holds the values of the rotate verb's own flags.
type securityRotateArgs struct {
	rule, findingID, leaseID, accessor, rotStatus string
	force, list                                   bool
}

// newSecurityRotateFlags builds the rotate verb's flag set and its argument
// targets. The QA probe guard parses with it too.
func newSecurityRotateFlags(opts options) (*securityFlags, *securityRotateArgs) {
	f := newSecurityFlags("rotate", opts)
	a := &securityRotateArgs{}
	f.fs.StringVar(&a.rule, "rule", "", "rotation rule name declared in the server's --supervisor-config (required to rotate)")
	f.fs.BoolVar(&a.force, "force", false, "rotate even inside the rule's cooldown")
	f.fs.StringVar(&a.findingID, "finding", "", "secret-leak finding id this rotation answers")
	f.fs.StringVar(&a.leaseID, "lease-id", "", "Vault lease id to revoke (lease-revoke rules)")
	f.fs.StringVar(&a.accessor, "previous-accessor", "", "previous AppRole secret-id accessor to destroy after verification")
	f.fs.BoolVar(&a.list, "list", false, "list recorded rotations instead of rotating")
	f.fs.StringVar(&a.rotStatus, "rotation-status", "", "with --list: only rotations in this status")
	return f, a
}

func runSecurityRotate(argv []string, opts options, stdout, stderr io.Writer) int {
	f, a := newSecurityRotateFlags(opts)
	if code, ok := f.parse("rotate", argv, 0, stdout, stderr); !ok {
		return code
	}
	if !a.list && strings.TrimSpace(a.rule) == "" {
		return securityRefuseUsage(stderr, "security rotate: --rule is required", securityVerbUsage("rotate"))
	}
	e, code := f.open("rotate", opts, stdout, stderr)
	if e == nil {
		return code
	}
	if a.list {
		return securityRotationList(e, a.rule, a.rotStatus)
	}
	raw, err := e.do(http.MethodPost, e.repoPath("rotate"), map[string]any{
		"rule": strings.TrimSpace(a.rule), "force": a.force, "findingId": a.findingID,
		"leaseId": a.leaseID, "previousAccessor": a.accessor,
	})
	if err != nil {
		var refused *hubActionError
		if errors.As(err, &refused) {
			// A failed rotation still answers with its recorded attempt.
			var reply struct {
				Rotation *hubSecurityRotation `json:"rotation"`
			}
			if json.Unmarshal(refused.body, &reply) == nil && reply.Rotation != nil {
				d := reply.Rotation.doc()
				doc := e.doc()
				doc.Rotation = &d
				doc.Message = security.ScrubText(err.Error(), security.MaxFieldBytes)
				securityPrintf(stderr, "%s: security rotate: %v\n", config.Program, err)
				if e.asJSON {
					emitTo(stdout, stderr, doc, "", true)
				}
				return exitHubRefused
			}
		}
		return e.fail(exitHubRefused, "%v", err)
	}
	var r hubSecurityRotation
	if json.Unmarshal(raw, &r) != nil {
		return e.fail(exitHubRefused, "the hub replied with an unreadable document")
	}
	d := r.doc()
	doc := e.doc()
	doc.Rotation = &d
	e.emit(doc, securityRotationLine(d))
	return exitOK
}

func securityRotationLine(d securityRotationDoc) string {
	line := fmt.Sprintf("rotation %s: rule %s %s via %s", d.RotationID, d.RuleName, d.Status, d.Backend)
	if d.VerifyPassed != nil {
		line += fmt.Sprintf(", verify passed=%t", *d.VerifyPassed)
	}
	return line
}

func securityRotationList(e *securityEnv, rule, status string) int {
	q := url.Values{}
	if rule != "" {
		q.Set("rule", rule)
	}
	if status != "" {
		q.Set("status", status)
	}
	path := e.repoPath("rotations")
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	raw, code := e.call(http.MethodGet, path, nil)
	if raw == nil {
		return code
	}
	var reply struct {
		Rotations []hubSecurityRotation `json:"rotations"`
	}
	if json.Unmarshal(raw, &reply) != nil {
		return e.fail(exitHubRefused, "the hub replied with an unreadable document")
	}
	doc := e.doc()
	var b strings.Builder
	for _, r := range reply.Rotations {
		d := r.doc()
		doc.Rotations = append(doc.Rotations, d)
		b.WriteString(securityRotationLine(d) + "\n")
	}
	doc.Counts = map[string]int{"total": len(reply.Rotations)}
	if len(reply.Rotations) == 0 {
		b.WriteString("no security rotations recorded")
	}
	e.emit(doc, b.String())
	return exitOK
}
