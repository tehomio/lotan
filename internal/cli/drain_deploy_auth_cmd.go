package cli

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	drainDeployAuthVerb = "deploy-auth"

	// deployAuthSchema versions the `drain deploy-auth --json` document.
	deployAuthSchema = "lotan.drain.deploy-auth/v1"

	// Where an inspected document was read from.
	deployAuthSourceStandalone = "standalone"
	deployAuthSourceHub        = "hub"
	deployAuthSourceMirror     = "hub-mirror"

	// deployAuthUnavailable is the status of a document whose source could not
	// vouch for the grant (hub mirror missing, disconnected, stale or
	// unreadable): never active, never effective.
	deployAuthUnavailable = "unavailable"

	// maxDeployAuthNoteBytes bounds a grant's or revocation's note, as the hub does.
	maxDeployAuthNoteBytes = 256

	// deployAuthMirrorFloor is the least staleness ceiling of the hub mirror:
	// the ceiling is max(2*stale_after, deployAuthMirrorFloor).
	deployAuthMirrorFloor = 2 * time.Minute
)

// deployAuthNow is the clock the deploy-auth verb and its status surfaces
// evaluate against; a package variable so tests move time without sleeping.
var deployAuthNow = func() time.Time { return time.Now().UTC() }

// deployAuthGrantDoc is the `grant` object of lotan.drain.deploy-auth/v1.
type deployAuthGrantDoc struct {
	GrantID   string `json:"grant_id"`
	GrantedBy string `json:"granted_by"`
	GrantedAt string `json:"granted_at"`
	ExpiresAt string `json:"expires_at,omitempty"`
	NoExpiry  bool   `json:"no_expiry"`
	Note      string `json:"note"`
}

// deployAuthDocument is `drain deploy-auth --json`. Status is none, active,
// expired, revoked, or unavailable (a hub mirror that cannot vouch for the
// grant). Effective is Active with no deploy hold: the one field a deploy
// gate may act on.
type deployAuthDocument struct {
	Schema      string              `json:"schema"`
	Source      string              `json:"source"`
	RepoRoot    string              `json:"repo_root"`
	HubRepoID   string              `json:"hub_repo_id,omitempty"`
	Active      bool                `json:"active"`
	Effective   bool                `json:"effective"`
	Status      string              `json:"status"`
	DeployHold  bool                `json:"deploy_hold"`
	HoldReason  string              `json:"hold_reason,omitempty"`
	Reason      string              `json:"reason"`
	EvaluatedAt string              `json:"evaluated_at"`
	Grant       *deployAuthGrantDoc `json:"grant,omitempty"`
	RevokedBy   string              `json:"revoked_by,omitempty"`
	RevokedAt   string              `json:"revoked_at,omitempty"`
	RevokeNote  string              `json:"revoke_note,omitempty"`
}

// deployAuthRequest is one validated mutation: a grant (revoke false) or a
// revocation.
type deployAuthRequest struct {
	revoke   bool
	duration time.Duration
	// durationText is --for as given, which the hub parses itself.
	durationText string
	expires      time.Time
	noExpiry     bool
	note         string
}

// expiry is the grant's UTC expiry as of now; the zero time for no_expiry.
func (r deployAuthRequest) expiry(now time.Time) time.Time {
	switch {
	case r.noExpiry:
		return time.Time{}
	case r.duration > 0:
		return now.Add(r.duration).UTC()
	}
	return r.expires.UTC()
}

// runDrainDeployAuth is `drain deploy-auth [repo]`: inspect, grant (--for,
// --expires or --no-expiry) or revoke (--revoke) the repository's blanket
// deploy authorization. Grants and revocations are refused inside a worker
// pane ($LOTAN_RUN) and exit 2 on any invalid request before touching state.
func runDrainDeployAuth(argv []string, opts options, stdout, stderr io.Writer) int {
	var forFlag, expiresFlag, note, hubTokenFile string
	var noExpiry, revoke bool
	asJSON := opts.json
	fs := newSubcommandFlags(drainSubcommand + " " + drainDeployAuthVerb)
	fs.StringVar(&forFlag, "for", "", "grant for this Go duration, for example 8h")
	fs.StringVar(&expiresFlag, "expires", "", "grant until this RFC 3339 instant")
	fs.BoolVar(&noExpiry, "no-expiry", false, "grant with no expiry (explicit opt-in)")
	fs.BoolVar(&revoke, "revoke", false, "revoke the active grant")
	fs.StringVar(&note, "note", "", "why (at most 256 bytes)")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	registerHubTokenFile(fs, &hubTokenFile)
	if code, ok := parseSubcommand(fs, argv, drainDeployAuthUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(fs, 1, drainDeployAuthUsage, stderr); !ok {
		return code
	}
	if msg := daemonTargetConflict(opts, fs.Args(), false); msg != "" {
		return refuseUsage(stderr, msg, drainDeployAuthUsage)
	}
	mutating := fs.Changed("for") || fs.Changed("expires") || fs.Changed("no-expiry") || revoke || fs.Changed("note")
	if mutating && os.Getenv(worker.EnvRun) != "" {
		return refuseUsage(stderr, fmt.Sprintf("refused: $%s is set; a worker pane may inspect deploy authorization but only an operator outside it may grant or revoke", worker.EnvRun), drainDeployAuthUsage)
	}
	now := deployAuthNow()
	var req *deployAuthRequest
	if mutating {
		r, msg := parseDeployAuthRequest(fs.Changed("for"), forFlag, fs.Changed("expires"), expiresFlag, noExpiry, revoke, note, now)
		if msg != "" {
			return refuseUsage(stderr, msg, drainDeployAuthUsage)
		}
		req = &r
	}
	if len(fs.Args()) == 1 {
		root, err := resolveRepoTarget(fs.Args()[0], "repo")
		if err != nil {
			return admissionError(stderr, err)
		}
		opts.repo = root
	}
	cmd := deployAuthCommand{opts: opts, hubTokenFile: hubTokenFile, asJSON: asJSON, stdout: stdout, stderr: stderr}
	if req != nil {
		return cmd.mutate(*req, now)
	}
	return cmd.inspect(now)
}

// parseDeployAuthRequest validates a mutation strictly: a revoke takes no
// lifetime; a grant takes exactly one of a positive --for, a future --expires
// or --no-expiry; --note alone is no request. It returns the usage message
// on refusal.
func parseDeployAuthRequest(forSet bool, forFlag string, expiresSet bool, expiresFlag string, noExpiry, revoke bool, note string, now time.Time) (deployAuthRequest, string) {
	req := deployAuthRequest{revoke: revoke, noExpiry: noExpiry, note: strings.TrimSpace(note)}
	if len(note) > maxDeployAuthNoteBytes {
		return req, fmt.Sprintf("--note is over %d bytes", maxDeployAuthNoteBytes)
	}
	lifetimes := 0
	for _, set := range []bool{forSet, expiresSet, noExpiry} {
		if set {
			lifetimes++
		}
	}
	switch {
	case revoke && lifetimes > 0:
		return req, "--revoke cannot be combined with --for, --expires or --no-expiry"
	case revoke:
		return req, ""
	case lifetimes == 0:
		return req, "a grant needs exactly one of --for, --expires or --no-expiry (or use --revoke)"
	case lifetimes > 1:
		return req, "--for, --expires and --no-expiry are mutually exclusive"
	case noExpiry:
		return req, ""
	case forSet:
		d, err := time.ParseDuration(strings.TrimSpace(forFlag))
		if err != nil || d <= 0 {
			return req, fmt.Sprintf("--for %q must be a positive Go duration such as 8h", forFlag)
		}
		req.duration, req.durationText = d, strings.TrimSpace(forFlag)
		return req, ""
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(expiresFlag))
	if err != nil {
		return req, fmt.Sprintf("--expires %q must be an RFC 3339 instant such as 2026-01-02T15:04:05Z", expiresFlag)
	}
	if !t.After(now) {
		return req, fmt.Sprintf("--expires %q is not in the future", expiresFlag)
	}
	req.expires = t
	return req, ""
}

// deployAuthCommand is one `drain deploy-auth` invocation.
type deployAuthCommand struct {
	opts         options
	hubTokenFile string
	asJSON       bool
	stdout       io.Writer
	stderr       io.Writer
}

// inspect reads the authorization read-only: the hub mirror in a hub-dispatched
// worker pane ($LOTAN_HUB_LEASE), else the hub in a worker-mode repository,
// else the standalone _scheduler journal. Every answer is exit 0; a gate reads
// effective.
func (c deployAuthCommand) inspect(now time.Time) int {
	cfg, err := buildWorkerClientConfig(c.opts)
	if err != nil {
		return admissionError(c.stderr, err)
	}
	if os.Getenv(worker.EnvHubLease) != "" {
		return c.emit(deployAuthFromMirror(cfg, now))
	}
	if serverFor(cfg).Mode == config.ServerModeWorker {
		hub, code, _ := hubDrainsFor(cfg, c.opts, c.hubTokenFile, c.stdout, c.stderr)
		if hub == nil {
			return code
		}
		status, err := hub.deployAuth(http.MethodGet, nil)
		if err != nil {
			return hub.fail(err)
		}
		return c.emit(deployAuthFromHub(cfg, status))
	}
	run, err := store.New(cfg, nil).LoadRun(config.SchedulerRunID)
	if err != nil {
		return admissionError(c.stderr, err)
	}
	return c.emit(deployAuthFromJournal(cfg, run.DeployAuth, now))
}

// mutate grants or revokes through lotan-server in a worker-mode repository,
// else through the standalone _scheduler journal, and reports the resulting
// authorization.
func (c deployAuthCommand) mutate(req deployAuthRequest, now time.Time) int {
	cfg, err := buildConfig(c.opts)
	if err != nil {
		return admissionError(c.stderr, err)
	}
	if hub, code, handled := hubDrainsFor(cfg, c.opts, c.hubTokenFile, c.stdout, c.stderr); handled {
		if hub == nil {
			return code
		}
		var status *hubpb.HubDeployAuthStatus
		if req.revoke {
			status, err = hub.deployAuth(http.MethodDelete, &hubpb.HubDeployAuthRevokeRequest{Note: req.note})
		} else {
			grant := &hubpb.HubDeployAuthGrantRequest{Note: req.note, NoExpiry: req.noExpiry}
			if req.duration > 0 {
				grant.Duration = req.durationText
			}
			if !req.expires.IsZero() {
				grant.ExpiresAt = req.expires.UTC().Format(time.RFC3339)
			}
			status, err = hub.deployAuth(http.MethodPut, grant)
		}
		if err != nil {
			return hub.fail(err)
		}
		return c.emit(deployAuthFromHub(cfg, status))
	}
	st := store.New(cfg, nil)
	run, err := st.LoadRun(config.SchedulerRunID)
	if err != nil {
		return admissionError(c.stderr, err)
	}
	if req.revoke {
		if current := run.DeployAuth; current.ActiveAt(now) {
			data := map[string]any{events.DeployAuthGrantIDKey: current.GrantID, events.DeployAuthRevokedByKey: admissionActor()}
			if req.note != "" {
				data[events.DeployAuthReasonKey] = redact.Secrets(req.note)
			}
			if _, err := st.Record(config.SchedulerRunID, events.DeployAuthRevoked, data, events.ActorHuman); err != nil {
				return admissionError(c.stderr, err)
			}
		}
	} else {
		data := map[string]any{events.DeployAuthGrantIDKey: newDeployAuthGrantID(), events.DeployAuthGrantedByKey: admissionActor()}
		if req.noExpiry {
			data[events.DeployAuthNoExpiryKey] = true
		} else {
			data[events.DeployAuthExpiresAtKey] = req.expiry(now).Format(time.RFC3339)
		}
		if req.note != "" {
			data[events.DeployAuthNoteKey] = redact.Secrets(req.note)
		}
		if _, err := st.Record(config.SchedulerRunID, events.DeployAuthGranted, data, events.ActorHuman); err != nil {
			return admissionError(c.stderr, err)
		}
	}
	run, err = st.LoadRun(config.SchedulerRunID)
	if err != nil {
		return admissionError(c.stderr, err)
	}
	return c.emit(deployAuthFromJournal(cfg, run.DeployAuth, now))
}

func newDeployAuthGrantID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("deploy-auth: crypto/rand: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// emit writes the document: JSON for --json, else the text summary.
func (c deployAuthCommand) emit(doc deployAuthDocument) int {
	emitTo(c.stdout, c.stderr, doc, term.ScrubTerminalText(deployAuthText(doc)), c.asJSON)
	return exitOK
}

// deployAuthText is the human form of doc.
func deployAuthText(doc deployAuthDocument) string {
	var b strings.Builder
	fmt.Fprintf(&b, "deploy-auth: %s, effective %t — %s\n", doc.Status, doc.Effective, doc.Reason)
	if g := doc.Grant; g != nil {
		expiry := "no expiry"
		if !g.NoExpiry {
			expiry = "expires " + g.ExpiresAt
		}
		fmt.Fprintf(&b, "  grant %s by %s at %s, %s\n", g.GrantID, renderOr(g.GrantedBy, "unknown"), renderOr(g.GrantedAt, "unknown"), expiry)
		if g.Note != "" {
			fmt.Fprintf(&b, "  note: %s\n", g.Note)
		}
	}
	if doc.DeployHold {
		fmt.Fprintf(&b, "  deploy hold: %s\n", renderOr(doc.HoldReason, "no reason given"))
	}
	if doc.RevokedAt != "" {
		fmt.Fprintf(&b, "  revoked by %s at %s", renderOr(doc.RevokedBy, "unknown"), doc.RevokedAt)
		if doc.RevokeNote != "" {
			fmt.Fprintf(&b, ": %s", doc.RevokeNote)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// finishDeployAuthDoc fills Effective and Reason from the evaluated fields.
func finishDeployAuthDoc(doc deployAuthDocument, unavailableWhy string) deployAuthDocument {
	doc.Effective = doc.Active && !doc.DeployHold
	switch {
	case unavailableWhy != "":
		doc.Reason = unavailableWhy
	case doc.Status == deployAuthStatusNone:
		doc.Reason = "no blanket deploy authorization is granted"
	case doc.Status == deployAuthStatusRevoked:
		doc.Reason = "the blanket grant was revoked"
	case doc.Status == deployAuthStatusExpired:
		doc.Reason = "the blanket grant expired"
	case doc.DeployHold:
		doc.Reason = "deploys are held"
		if doc.HoldReason != "" {
			doc.Reason += ": " + doc.HoldReason
		}
	default:
		doc.Reason = "an active blanket grant authorizes deploys"
	}
	return doc
}

// Grant states of a deploy-auth document, as model.DeployAuth.StatusAt and the
// hub name them.
const (
	deployAuthStatusNone    = "none"
	deployAuthStatusActive  = "active"
	deployAuthStatusExpired = "expired"
	deployAuthStatusRevoked = "revoked"
)

// deployAuthFromJournal evaluates the folded _scheduler grant at now.
func deployAuthFromJournal(cfg config.Config, d *model.DeployAuth, now time.Time) deployAuthDocument {
	status := d.StatusAt(now)
	doc := deployAuthDocument{
		Schema: deployAuthSchema, Source: deployAuthSourceStandalone, RepoRoot: cfg.RepoRoot,
		Status: status, Active: status == deployAuthStatusActive, EvaluatedAt: now.UTC().Format(time.RFC3339),
	}
	if status != deployAuthStatusNone {
		doc.Grant = &deployAuthGrantDoc{
			GrantID: d.GrantID, GrantedBy: d.GrantedBy, GrantedAt: d.GrantedAt, ExpiresAt: d.ExpiresAt, NoExpiry: d.NoExpiry, Note: d.Note,
		}
		doc.RevokedBy, doc.RevokedAt, doc.RevokeNote = d.RevokedBy, d.RevokedAt, d.RevokeNote
	}
	return finishDeployAuthDoc(doc, "")
}

// deployAuthFromHub maps the hub's evaluated status.
func deployAuthFromHub(cfg config.Config, s *hubpb.HubDeployAuthStatus) deployAuthDocument {
	doc := deployAuthDocument{
		Schema: deployAuthSchema, Source: deployAuthSourceHub, RepoRoot: cfg.RepoRoot, HubRepoID: s.GetHubRepoId(),
		Status: s.GetStatus(), Active: s.GetActive(), DeployHold: s.GetDeployHold(), HoldReason: s.GetHoldReason(),
		EvaluatedAt: s.GetEvaluatedAt(), RevokedBy: s.GetRevokedBy(), RevokedAt: s.GetRevokedAt(), RevokeNote: s.GetRevokeNote(),
	}
	if doc.Status == "" {
		doc.Status = deployAuthStatusNone
	}
	if g := s.GetGrant(); g != nil {
		doc.Grant = &deployAuthGrantDoc{
			GrantID: g.GetGrantId(), GrantedBy: g.GetGrantedBy(), GrantedAt: g.GetGrantedAt(), ExpiresAt: g.GetExpiresAt(), NoExpiry: g.GetNoExpiry(), Note: g.GetNote(),
		}
	}
	return honourHubEffective(finishDeployAuthDoc(doc, ""), s.GetEffective())
}

// honourHubEffective lets the hub's reported effective=false stand: a deploy
// gate must not act on a grant the hub does not put in effect (a release hold
// is set or an admin owns the release). An older hub sends effective = active && !hold, so the
// AND keeps it backward compatible.
func honourHubEffective(doc deployAuthDocument, hubEffective bool) deployAuthDocument {
	if hubEffective {
		return doc
	}
	doc.Effective = false
	if doc.Active && !doc.DeployHold {
		doc.Reason = "lotan-server reports the grant not in effect (a release hold is set or an admin owns the release)"
	}
	return doc
}

// deployAuthFromMirror evaluates the host-written hub mirror at now. It fails
// closed — never active, never effective — when the mirror is missing,
// unreadable, disconnected, observed in the future or older than
// max(2*stale_after, 2m); a hold, a
// revocation or an expiry the mirror carries (or that lapsed since it was
// written) also stops the grant being effective.
func deployAuthFromMirror(cfg config.Config, now time.Time) deployAuthDocument {
	doc := deployAuthDocument{
		Schema: deployAuthSchema, Source: deployAuthSourceMirror, RepoRoot: cfg.RepoRoot,
		Status: deployAuthUnavailable, EvaluatedAt: now.UTC().Format(time.RFC3339),
	}
	m, err := hubclient.LoadDeployAuthMirror(cfg.StateDir)
	if err != nil {
		why := "hub deploy-auth mirror is unreadable: " + err.Error()
		if errors.Is(err, os.ErrNotExist) {
			why = "hub deploy-auth mirror is missing"
		}
		return finishDeployAuthDoc(doc, why)
	}
	doc.HubRepoID = m.HubRepoID
	// The hold is reported even when the rest cannot be trusted.
	doc.DeployHold, doc.HoldReason = m.DeployHold, m.HoldReason
	observed, perr := time.Parse(time.RFC3339, m.ObservedAt)
	switch {
	case !m.Connected:
		return finishDeployAuthDoc(doc, "hub deploy-auth mirror is disconnected from lotan-server")
	case perr != nil:
		return finishDeployAuthDoc(doc, "hub deploy-auth mirror has no valid observed_at")
	case observed.After(now):
		// observed_at is second-truncated RFC 3339, so no skew allowance is needed.
		return finishDeployAuthDoc(doc, "hub deploy-auth mirror observed_at "+m.ObservedAt+" lies in the future")
	case now.Sub(observed) > deployAuthMirrorCeiling(m.StaleAfter):
		return finishDeployAuthDoc(doc, "hub deploy-auth mirror is stale (last observed "+m.ObservedAt+")")
	}
	doc.Status = deployAuthStatusNone
	if m.GrantID == "" {
		return finishDeployAuthDoc(doc, "")
	}
	doc.Grant = &deployAuthGrantDoc{
		GrantID: m.GrantID, GrantedBy: m.GrantedBy, GrantedAt: m.GrantedAt, ExpiresAt: m.ExpiresAt, NoExpiry: m.NoExpiry, Note: m.Note,
	}
	switch {
	case m.RevokedAt != "":
		doc.Status = deployAuthStatusRevoked
		doc.RevokedBy, doc.RevokedAt, doc.RevokeNote = m.RevokedBy, m.RevokedAt, m.RevokeNote
	case !m.NoExpiry && !expiresAfter(m.ExpiresAt, now):
		doc.Status = deployAuthStatusExpired
	case !m.Active:
		// The hub judged the grant inactive; whatever it was, fail closed.
		doc.Status = deployAuthStatusExpired
		if m.Status == deployAuthStatusRevoked {
			doc.Status = deployAuthStatusRevoked
		}
	default:
		doc.Status, doc.Active = deployAuthStatusActive, true
	}
	return honourHubEffective(finishDeployAuthDoc(doc, ""), m.Effective)
}

// expiresAfter reports whether the RFC 3339 instant s lies after now; an
// empty or unparseable s does not.
func expiresAfter(s string, now time.Time) bool {
	t, err := time.Parse(time.RFC3339, s)
	return err == nil && now.Before(t)
}

// deployAuthMirrorCeiling is the age past which the mirror is stale:
// max(2*stale_after, 2m); a missing or invalid stale_after leaves the floor.
func deployAuthMirrorCeiling(staleAfter string) time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(staleAfter)); err == nil && 2*d > deployAuthMirrorFloor {
		return 2 * d
	}
	return deployAuthMirrorFloor
}

func drainDeployAuthUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` drain deploy-auth [-h] [--json] [--hub-token-file PATH]
                         [--for DURATION | --expires RFC3339 | --no-expiry | --revoke]
                         [--note NOTE] [repo]

Inspect (no mutation flag), grant or extend (--for, --expires or --no-expiry; a
re-grant replaces the active one), or revoke (--revoke) the repository's blanket
deploy authorization. A grant needs exactly one lifetime; --no-expiry is the
explicit opt-in for none. --note is at most 256 bytes. --json prints
lotan.drain.deploy-auth/v1. A mutation exits 2 on an invalid request and inside
a worker pane ($LOTAN_RUN); a worker pane may inspect (the hub mirror under
$LOTAN_HUB_LEASE, else the hub, else the _scheduler journal). In a hub-worker
repository a mutation goes to lotan-server with its admin token.

repo is a path or a registered repository (alias, owner/repo or unique
basename); default: --repo, else the working directory's repository.
`); err != nil {
		return
	}
}
