package supervisorflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// RenovateFlowName is the flow's registry name and its wake Flow field.
const RenovateFlowName = "renovate"

// RenovateMergeApprovalKind is the hub_approvals kind for operator-approved
// Renovate PR merges (both guardrail and major-version gates).
const RenovateMergeApprovalKind = "renovate-merge"

// Wake kinds the Renovate flow emits.
const (
	// RenovateWakeMajorApproval: a green major PR awaits the human's merge.
	RenovateWakeMajorApproval = "renovate-major-approval"
	// RenovateWakeGuardrail: a PR touches a never-unattended path or label.
	RenovateWakeGuardrail = "renovate-guardrail"
	// RenovateWakeFixExhausted: a failing PR used up its fix attempts.
	RenovateWakeFixExhausted = "renovate-fix-exhausted"
	// RenovateWakeConflict: a conflicting PR has no rebase checkbox to tick.
	RenovateWakeConflict = "renovate-conflict"
	// RenovateWakeCIRed: a failing PR needs a fix bead but no bead filer is
	// wired.
	RenovateWakeCIRed = "renovate-ci-red"
)

// RenovateFixLabel marks the fix beads this flow files.
const RenovateFixLabel = "renovate-fix"

const renovateFixLabel = RenovateFixLabel

const (
	rebaseUnchecked = "- [ ] <!-- rebase-check -->"
	rebaseChecked   = "- [x] <!-- rebase-check -->"
	renovateStateV  = 1
)

// FixBead is one open bead as the flow reads it for dedup.
type FixBead struct {
	ID          string
	Title       string
	Description string
}

// FixBeadSpec is a fix bead the flow asks the filer to create.
type FixBeadSpec struct {
	Title       string
	Description string
	Labels      []string
	Type        string
	Priority    int
}

// FixBeads is the bead capability the flow needs and nothing else: list the
// open renovate-fix beads, and file one. The flow never shells out to bd.
type FixBeads interface {
	// OpenFixBeads lists beads in open, in_progress or blocked status that
	// carry the renovate-fix label.
	OpenFixBeads(ctx context.Context, repoRoot string) ([]FixBead, error)
	// FileFixBead creates the bead and returns its id.
	FileFixBead(ctx context.Context, repoRoot string, spec FixBeadSpec) (string, error)
}

// RenovateStateStore persists Renovate watch state as a JSON document. When
// RenovateFlow.StateStore is nil, the flow uses the local renovate-state.json
// file.
type RenovateStateStore interface {
	// Load returns the stored JSON state, or (nil, false, nil) when no state
	// has been saved yet.
	Load(ctx context.Context) (raw []byte, ok bool, err error)
	// Save persists raw JSON state with schemaVersion at now.
	Save(ctx context.Context, schemaVersion int, raw []byte, now time.Time) error
}

// RenovateApprovalDetails is the pinned JSON payload carried on a
// renovate-merge approval card.
type RenovateApprovalDetails struct {
	Repo        string `json:"repo"`
	PRNumber    int    `json:"pr_number"`
	HeadSHA     string `json:"head_sha"`
	MergeMethod string `json:"merge_method"`
	Gate        string `json:"gate"`
	Reason      string `json:"reason"`
	Title       string `json:"title,omitempty"`
	URL         string `json:"url,omitempty"`
	Path        string `json:"path,omitempty"`
	Label       string `json:"label,omitempty"`
}

// ParseRenovateApprovalDetails decodes and validates the pinned payload of a
// renovate-merge approval card, failing closed if any required field is
// missing or invalid.
func ParseRenovateApprovalDetails(raw string) (RenovateApprovalDetails, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return RenovateApprovalDetails{}, errors.New("renovate approval details must be a JSON object")
	}
	var d RenovateApprovalDetails
	if err := json.Unmarshal([]byte(trimmed), &d); err != nil {
		return RenovateApprovalDetails{}, fmt.Errorf("invalid renovate approval details: %w", err)
	}
	d.Repo = strings.TrimSpace(d.Repo)
	d.HeadSHA = strings.TrimSpace(d.HeadSHA)
	d.MergeMethod = strings.TrimSpace(d.MergeMethod)
	d.Gate = strings.TrimSpace(d.Gate)
	if d.Repo == "" {
		return RenovateApprovalDetails{}, errors.New("renovate approval details missing repo")
	}
	if d.PRNumber <= 0 {
		return RenovateApprovalDetails{}, errors.New("renovate approval details missing valid pr_number")
	}
	if d.HeadSHA == "" {
		return RenovateApprovalDetails{}, errors.New("renovate approval details missing head_sha")
	}
	switch supervisorforge.MergeMethod(d.MergeMethod) {
	case supervisorforge.MergeSquash, supervisorforge.MergeMerge, supervisorforge.MergeRebase:
	default:
		return RenovateApprovalDetails{}, fmt.Errorf("renovate approval details has invalid merge_method %q", d.MergeMethod)
	}
	if d.Gate != RenovateWakeGuardrail && d.Gate != RenovateWakeMajorApproval {
		return RenovateApprovalDetails{}, fmt.Errorf("renovate approval details has invalid gate %q", d.Gate)
	}
	return d, nil
}

// RenovateMergeCardID returns the deterministic approval_id for one Renovate
// PR at a specific head SHA.
func RenovateMergeCardID(repo string, prNumber int, headSHA string) string {
	sum := sha256.Sum256([]byte(
		strings.ToLower(strings.TrimSpace(repo)) + "\x00" +
			strconv.Itoa(prNumber) + "\x00" +
			strings.ToLower(strings.TrimSpace(headSHA)),
	))
	return fmt.Sprintf("renovate-merge-%d-%s", prNumber, hex.EncodeToString(sum[:6]))
}

// RenovateApprovalCard is the approval card RenovateFlow asks its approval
// store to ensure for a gated Renovate PR.
type RenovateApprovalCard struct {
	ID        string
	Repo      string
	TargetRef string
	Summary   string
	Details   RenovateApprovalDetails
}

// RenovateApprovals manages hub_approvals cards for gated Renovate PRs.
// When RenovateFlow.Approvals is nil, RenovateFlow emits wakes only.
type RenovateApprovals interface {
	// EnsureCard creates a pending renovate-merge approval card for card if
	// no card with card.ID exists yet. An existing card (pending, approved,
	// rejected, or withdrawn) is a no-op so a rejected card is never reopened
	// for the same head SHA.
	EnsureCard(ctx context.Context, card RenovateApprovalCard) error
	// WithdrawStale withdraws any pending renovate-merge approval cards for
	// repo whose ApprovalID is not in keepIDs (for example, PRs that were
	// closed, merged, or pushed to a new head SHA).
	WithdrawStale(ctx context.Context, repo string, keepIDs map[string]bool) error
}

// RenovateFlow is the deterministic Renovate PR watch: rebase requests,
// guardrails, majors, green merges, and fix beads for failing checks. Only
// the exceptions it cannot decide reach the LLM.
type RenovateFlow struct {
	// StatePath is renovate-state.json. Empty means the default under the
	// user's home, config.SupervisorRenovateStatePath. Ignored when StateStore
	// is non-nil.
	StatePath string
	// StateStore persists Renovate watch state in an external store (for
	// example hubstore). When nil, the local StatePath file is used.
	StateStore RenovateStateStore
	// Beads files and lists fix beads; nil degrades red CI to a wake.
	Beads FixBeads
	// Approvals creates and withdraws renovate-merge approval cards for
	// guardrail-blocked and green major-version PRs; nil emits wakes only.
	Approvals RenovateApprovals
	// ClientID names the loop a fix bead is admitted on, for relays that
	// need one (a local relay ignores it). A RenovateTarget's ClientID
	// overrides it.
	ClientID string
	// Targets lists the repositories to watch this tick, each with its own
	// layered config. When nil the flow watches env.RepoRoot with env.Config,
	// env.Guardrails and env.Forge.
	Targets func(ctx context.Context) ([]RenovateTarget, error)
}

// RenovateTarget is one repository the flow watches, carrying that
// repository's own layered configuration.
type RenovateTarget struct {
	// RepoRoot is the checkout the forge runs gh in.
	RepoRoot string
	// Renovate is the repo's layered [supervisor.renovate] table. A target
	// whose Renovate is not Enabled is skipped.
	Renovate config.SupervisorRenovate
	// Guardrails is the repo's [guardrails] table.
	Guardrails config.Guardrails
	// Forge is the forge client for the repo.
	Forge supervisorforge.Client
	// ClientID names the loop a fix bead is admitted on.
	ClientID string
	// ReleaseOwnerHeld is true when an admin currently owns the repository's
	// release. While held, the flow does not merge ReleaseOwnerPRs or Release
	// Please PRs.
	ReleaseOwnerHeld bool
	// ReleaseOwnerPRs are the pull request numbers the admin owner lists.
	ReleaseOwnerPRs []int
	// ReleaseOwnerHoldAll is true when the owner record could not be read: the
	// flow fails closed and merges nothing for this repository.
	ReleaseOwnerHoldAll bool
	// DeploysOnMerge is true when merging to the repository's default branch
	// deploys live (continuous-gitops, staged-monorepo, configured deploy
	// adapter, or named as another repository's release_control.rollout_repo).
	// When true, major updates always require a renovate-merge approval card
	// even if auto_merge_majors is true.
	DeploysOnMerge bool
	// RolloutHold is true when a rollout, soak, deploy hold, or release hold
	// is active for this repository (or when that state could not be read,
	// failing closed). While true, RenovateFlow merges nothing for this
	// repository.
	RolloutHold bool
	// RolloutHoldReason explains why RolloutHold is active (for logs).
	RolloutHoldReason string
}

// renovateMergePolicy carries a target's release-owner, deploy-on-merge, and
// rollout/soak hold state into tickTarget and handlePR.
type renovateMergePolicy struct {
	owner             renovateOwnerState
	deploysOnMerge    bool
	rolloutHold       bool
	rolloutHoldReason string
}

// renovateOwnerState is a target's release-owner state, passed explicitly into
// tickTarget and handlePR.
type renovateOwnerState struct {
	held    bool
	prs     []int
	holdAll bool
}

// blocksMerge reports whether pr must not be merged while an admin holds the
// repository's release ownership.
func (o renovateOwnerState) blocksMerge(pr supervisorforge.PRSummary) bool {
	if o.holdAll {
		return true
	}
	if !o.held {
		return false
	}
	return slices.Contains(o.prs, pr.Number) || releasetrain.IsReleasePleasePR(pr.HeadRef, pr.Labels)
}

// Name implements Flow.
func (r *RenovateFlow) Name() string { return RenovateFlowName }

// Enabled implements Flow.
func (r *RenovateFlow) Enabled(cfg config.Supervisor) bool { return cfg.Renovate.Enabled }

// Interval implements Flow: the configured poll cadence.
func (r *RenovateFlow) Interval(cfg config.Supervisor) time.Duration {
	return time.Duration(cfg.Renovate.PollIntervalMinutes) * time.Minute
}

// Tick implements Flow. A quiet tick returns nil and merges, edits or files
// only what the deterministic rules call for.
func (r *RenovateFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	targets, err := r.targets(ctx, env)
	if err != nil {
		return nil, err
	}
	now := env.Now
	if now.IsZero() {
		now = time.Now()
	}
	var (
		statePath string
		st        *renovateState
	)
	if r.StateStore != nil {
		st, err = loadRenovateStateFromStore(ctx, r.StateStore, env)
		if err != nil {
			return nil, err
		}
	} else {
		statePath, err = r.statePath()
		if err != nil {
			return nil, err
		}
		st, err = loadRenovateState(statePath, now, env)
		if err != nil {
			return nil, err
		}
	}
	before, _ := json.Marshal(st)

	var (
		wakes []WakeException
		errs  []error
	)
	for _, t := range targets {
		if !t.Renovate.Enabled {
			continue
		}
		clientID := t.ClientID
		if clientID == "" {
			clientID = r.ClientID
		}
		policy := renovateMergePolicy{
			owner:             renovateOwnerState{held: t.ReleaseOwnerHeld, prs: t.ReleaseOwnerPRs, holdAll: t.ReleaseOwnerHoldAll},
			deploysOnMerge:    t.DeploysOnMerge,
			rolloutHold:       t.RolloutHold,
			rolloutHoldReason: t.RolloutHoldReason,
		}
		w, err := r.tickTarget(ctx, targetEnv(env, t), clientID, policy, st)
		wakes = append(wakes, w...)
		if err != nil {
			logf(env, "renovate: %s: %v", t.RepoRoot, err)
			errs = append(errs, fmt.Errorf("repo %s: %w", t.RepoRoot, err))
		}
	}

	after, _ := json.Marshal(st)
	if string(before) != string(after) {
		st.UpdatedAt = now.UTC().Format(time.RFC3339)
		if r.StateStore != nil {
			if err := saveRenovateStateToStore(ctx, r.StateStore, st, now.UTC()); err != nil {
				return nil, err
			}
		} else {
			if err := saveRenovateState(statePath, st); err != nil {
				return nil, err
			}
		}
	}
	if len(wakes) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return wakes, nil
}

// targets resolves the repositories of this tick: Targets when set, else the
// one repository of env.
func (r *RenovateFlow) targets(ctx context.Context, env Env) ([]RenovateTarget, error) {
	if r.Targets == nil {
		if env.Forge == nil {
			return nil, errors.New("supervisorflows: renovate needs a forge client")
		}
		if env.RepoRoot == "" {
			return nil, errors.New("supervisorflows: renovate needs a repo root")
		}
		return []RenovateTarget{{
			RepoRoot: env.RepoRoot, Renovate: env.Config.Renovate,
			Guardrails: env.Guardrails, Forge: env.Forge, ClientID: r.ClientID,
		}}, nil
	}
	ts, err := r.Targets(ctx)
	if err != nil {
		return nil, fmt.Errorf("supervisorflows: renovate targets: %w", err)
	}
	for _, t := range ts {
		if t.RepoRoot == "" || t.Forge == nil {
			return nil, errors.New("supervisorflows: a renovate target needs a repo root and a forge client")
		}
	}
	return ts, nil
}

// targetEnv is env narrowed to one repository's config.
func targetEnv(env Env, t RenovateTarget) Env {
	env.Config.Renovate = t.Renovate
	env.Guardrails = t.Guardrails
	env.Forge = t.Forge
	env.RepoRoot = t.RepoRoot
	return env
}

// tickTarget watches one repository: the open Renovate PRs, each run through
// the rules. env is already narrowed to the repository.
func (r *RenovateFlow) tickTarget(ctx context.Context, env Env, clientID string, policy renovateMergePolicy, st *renovateState) ([]WakeException, error) {
	cfg := env.Config.Renovate
	prs, err := env.Forge.ListOpenPRs(ctx, env.RepoRoot, cfg.Authors, cfg.Labels)
	if err != nil {
		return nil, err
	}
	repo := st.repo(env.RepoRoot)
	open := make(map[string]bool, len(prs))
	for _, pr := range prs {
		open[strconv.Itoa(pr.Number)] = true
	}
	// Prune closed and merged pull requests.
	for key := range repo.PRs {
		if !open[key] {
			delete(repo.PRs, key)
		}
	}

	var wakes []WakeException
	keepCards := make(map[string]bool)
	for _, pr := range prs {
		if pr.Draft || hasLabel(pr.Labels, "needs-human") {
			keepCards[RenovateMergeCardID(env.RepoRoot, pr.Number, pr.HeadSHA)] = true
			continue
		}
		key := strconv.Itoa(pr.Number)
		ps := repo.PRs[key]
		if ps == nil {
			ps = &renovatePRState{}
			repo.PRs[key] = ps
		}
		ps.HeadSHA = pr.HeadSHA
		w, err := r.handlePR(ctx, env, clientID, policy, pr, ps)
		if err != nil {
			logf(env, "renovate: PR #%d: %v", pr.Number, err)
		}
		wakes = append(wakes, w...)
		if ps.merged {
			delete(repo.PRs, key)
		} else {
			keepCards[RenovateMergeCardID(env.RepoRoot, pr.Number, pr.HeadSHA)] = true
		}
	}
	if r.Approvals != nil {
		if err := r.Approvals.WithdrawStale(ctx, env.RepoRoot, keepCards); err != nil {
			logf(env, "renovate: withdrawing stale approvals for %s: %v", env.RepoRoot, err)
		}
	}
	return wakes, nil
}

// handlePR runs one pull request through the rules in order: guardrails,
// rebase, red checks, then green. Each step returns after acting, so a PR
// does one thing per tick.
func (r *RenovateFlow) handlePR(ctx context.Context, env Env, clientID string, policy renovateMergePolicy, pr supervisorforge.PRSummary, ps *renovatePRState) ([]WakeException, error) {
	sha := pr.HeadSHA
	files, err := env.Forge.PRFiles(ctx, env.RepoRoot, pr.Number)
	if err != nil {
		return nil, err
	}
	if reason, facts := guardrailHit(pr, files, env.Guardrails); reason != "" {
		if r.ensureApprovalCard(ctx, env, pr, RenovateWakeGuardrail, reason, facts) {
			// The pending hub approval card is the one place the operator
			// sees this PR; an escalation would list it twice.
			return nil, nil
		}
		if ps.NotifiedGuardrailSHA == sha {
			return nil, nil
		}
		ps.NotifiedGuardrailSHA = sha
		return []WakeException{renovateWake(env, pr, RenovateWakeGuardrail, WakeEscalate,
			"Renovate PR touches a never-unattended area ("+reason+"); not merging or auto-draining",
			mergeFacts(facts, map[string]any{"reason": reason}))}, nil
	}

	if prConflicting(&pr) {
		return r.handleConflict(ctx, env, pr, ps)
	}

	major, why := classifyMajor(pr)
	if pr.ChecksState == "FAILURE" {
		return r.handleRed(ctx, env, clientID, pr, ps)
	}
	state := strings.TrimSpace(pr.MergeStateStatus)
	green := strings.EqualFold(strings.TrimSpace(pr.Mergeable), "MERGEABLE") &&
		(strings.EqualFold(state, "CLEAN") || strings.EqualFold(state, "BEHIND")) &&
		(pr.ChecksState == "SUCCESS" || pr.ChecksState == "")
	if !green {
		return nil, nil
	}
	if major {
		statefulOrLive, liveReason := ClassifyStatefulOrLiveMajor(pr, files, policy.deploysOnMerge)
		if !env.Config.Renovate.AutoMergeMajors || statefulOrLive {
			reason := why
			if statefulOrLive {
				reason = why + "; " + liveReason
			}
			if r.ensureApprovalCard(ctx, env, pr, RenovateWakeMajorApproval, reason, nil) {
				return nil, nil
			}
			if ps.NotifiedMajorSHA == sha {
				return nil, nil
			}
			ps.NotifiedMajorSHA = sha
			return []WakeException{renovateWake(env, pr, RenovateWakeMajorApproval, WakeApproval,
				fmt.Sprintf("Green major Renovate PR #%d awaits your merge approval", pr.Number),
				map[string]any{"major_reason": reason})}, nil
		}
	}
	if policy.rolloutHold {
		reason := strings.TrimSpace(policy.rolloutHoldReason)
		if reason == "" {
			reason = "a rollout, soak, or deploy/release hold is active"
		}
		logf(env, "renovate: not merging PR #%d: %s", pr.Number, reason)
		return nil, nil
	}
	if policy.owner.blocksMerge(pr) {
		logf(env, "renovate: not merging PR #%d: an admin owns the release", pr.Number)
		return nil, nil
	}
	method := renovateMergeMethod(env.Config.Renovate)
	if err := env.Forge.MergePR(ctx, env.RepoRoot, pr.Number, sha, method); err != nil {
		return nil, err
	}
	ps.merged = true
	logf(env, "renovate: merged PR #%d at %s (%s)", pr.Number, sha, method)
	return nil, nil
}

func renovateMergeMethod(cfg config.SupervisorRenovate) supervisorforge.MergeMethod {
	method := supervisorforge.MergeMethod(strings.TrimSpace(cfg.MergeMethod))
	if method == "" {
		return supervisorforge.MergeSquash
	}
	return method
}

// ensureApprovalCard makes sure a hub approval card covers the PR and reports
// whether one does. It is false without an Approvals port or when the card
// could not be ensured, so the caller falls back to an escalation wake.
func (r *RenovateFlow) ensureApprovalCard(ctx context.Context, env Env, pr supervisorforge.PRSummary, gate, reason string, facts map[string]any) bool {
	if r.Approvals == nil {
		return false
	}
	id := RenovateMergeCardID(env.RepoRoot, pr.Number, pr.HeadSHA)
	var summary string
	if gate == RenovateWakeMajorApproval {
		summary = fmt.Sprintf("Merge major Renovate PR #%d (%s): %s", pr.Number, reason, Scrub(pr.Title, 160))
	} else {
		summary = fmt.Sprintf("Merge Renovate PR #%d (%s): %s", pr.Number, reason, Scrub(pr.Title, 160))
	}
	details := RenovateApprovalDetails{
		Repo:        env.RepoRoot,
		PRNumber:    pr.Number,
		HeadSHA:     pr.HeadSHA,
		MergeMethod: string(renovateMergeMethod(env.Config.Renovate)),
		Gate:        gate,
		Reason:      reason,
		Title:       Scrub(pr.Title, maxWakeFieldBytes),
		URL:         Scrub(pr.URL, maxWakeFieldBytes),
	}
	if p, ok := facts["path"].(string); ok {
		details.Path = p
	}
	if l, ok := facts["label"].(string); ok {
		details.Label = l
	}
	card := RenovateApprovalCard{
		ID:        id,
		Repo:      env.RepoRoot,
		TargetRef: "#" + strconv.Itoa(pr.Number),
		Summary:   summary,
		Details:   details,
	}
	if err := r.Approvals.EnsureCard(ctx, card); err != nil {
		logf(env, "renovate: PR #%d: ensuring approval card %s: %v", pr.Number, id, err)
		return false
	}
	return true
}

// handleConflict ticks the rebase checkbox once per head SHA. A conflicting
// PR without a checkbox is the one case that needs a person.
func (r *RenovateFlow) handleConflict(ctx context.Context, env Env, pr supervisorforge.PRSummary, ps *renovatePRState) ([]WakeException, error) {
	sha := pr.HeadSHA
	switch {
	case strings.Contains(pr.Body, rebaseUnchecked):
		if ps.RebaseRequestedSHA == sha {
			return nil, nil
		}
		body := strings.Replace(pr.Body, rebaseUnchecked, rebaseChecked, 1)
		if err := env.Forge.EditPRBody(ctx, env.RepoRoot, pr.Number, body); err != nil {
			return nil, err
		}
		ps.RebaseRequestedSHA = sha
		return nil, nil
	case strings.Contains(pr.Body, rebaseChecked):
		// Renovate has the request; wait for its next SHA.
		return nil, nil
	case prConflicting(&pr):
		if ps.NotifiedConflictSHA == sha {
			return nil, nil
		}
		ps.NotifiedConflictSHA = sha
		return []WakeException{renovateWake(env, pr, RenovateWakeConflict, WakeEscalate,
			fmt.Sprintf("Renovate PR #%d conflicts with main and has no rebase checkbox", pr.Number), nil)}, nil
	}
	return nil, nil
}

// handleRed files one fix bead per failing PR, deduplicated against open
// beads, capped at max_fix_attempts, then escalates once per SHA.
func (r *RenovateFlow) handleRed(ctx context.Context, env Env, clientID string, pr supervisorforge.PRSummary, ps *renovatePRState) ([]WakeException, error) {
	sha := pr.HeadSHA
	if r.Beads == nil {
		if ps.NotifiedRedSHA == sha {
			return nil, nil
		}
		ps.NotifiedRedSHA = sha
		return []WakeException{renovateWake(env, pr, RenovateWakeCIRed, WakeEscalate,
			fmt.Sprintf("Renovate PR #%d has failing checks and no fix-bead filer is configured", pr.Number), nil)}, nil
	}
	open, err := r.Beads.OpenFixBeads(ctx, env.RepoRoot)
	if err != nil {
		return nil, err
	}
	if hasActiveFix(open, pr) {
		return nil, nil
	}
	max := env.Config.Renovate.MaxFixAttempts
	if ps.FixAttempts >= max {
		if ps.NotifiedExhaustedSHA == sha {
			return nil, nil
		}
		ps.NotifiedExhaustedSHA = sha
		return []WakeException{renovateWake(env, pr, RenovateWakeFixExhausted, WakeEscalate,
			fmt.Sprintf("Renovate PR #%d still fails after %d fix attempts", pr.Number, ps.FixAttempts),
			map[string]any{"fix_attempts": ps.FixAttempts, "max_fix_attempts": max})}, nil
	}
	id, err := r.Beads.FileFixBead(ctx, env.RepoRoot, fixBeadSpec(env, pr))
	if err != nil {
		return nil, err
	}
	ps.FixAttempts++
	ps.FixBeadID = id
	if env.Relay != nil {
		reason := scrubReason(fmt.Sprintf("renovate: PR #%d (%s)", pr.Number, pr.HeadRef))
		if err := env.Relay.DrainAdd(ctx, clientID, id, reason); err != nil {
			logf(env, "renovate: admitting %s for PR #%d: %v", id, pr.Number, err)
		}
	}
	return nil, nil
}

func (r *RenovateFlow) statePath() (string, error) {
	if r.StatePath != "" {
		return r.StatePath, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("supervisorflows: renovate state path: no home directory")
	}
	return config.SupervisorRenovateStatePath(home), nil
}

func fixBeadSpec(env Env, pr supervisorforge.PRSummary) FixBeadSpec {
	return FixBeadSpec{
		Title: fmt.Sprintf("fix(deps): repair failing checks on Renovate PR #%d", pr.Number),
		Description: strings.Join([]string{
			"PR: " + Scrub(pr.URL, maxWakeFieldBytes),
			"headRefName: " + Scrub(pr.HeadRef, maxWakeFieldBytes),
			"headRefOid: " + Scrub(pr.HeadSHA, maxWakeFieldBytes),
			"Title: " + Scrub(pr.Title, maxWakeFieldBytes),
			"Push fixes directly onto the Renovate branch " + Scrub(pr.HeadRef, maxWakeFieldBytes) +
				"; never open a competing PR.",
			"Do not merge this PR: stop once checks are green. The Renovate flow merges after green checks under its own rules (including the renovate-merge approval card for majors and guardrails).",
		}, "\n"),
		Labels:   []string{"no-spec", renovateFixLabel, defects.LabelGateReadyPR},
		Type:     "bug",
		Priority: 2,
	}
}

// hasActiveFix reports whether an open fix bead already names this PR.
func hasActiveFix(open []FixBead, pr supervisorforge.PRSummary) bool {
	re := regexp.MustCompile(`PR #` + strconv.Itoa(pr.Number) + `(?:\D|$)`)
	for _, b := range open {
		text := b.Title + "\n" + b.Description
		if re.MatchString(text) || (pr.HeadRef != "" && strings.Contains(text, pr.HeadRef)) {
			return true
		}
	}
	return false
}

func renovateWake(env Env, pr supervisorforge.PRSummary, kind string, sev WakeSeverity, summary string, facts map[string]any) WakeException {
	if facts == nil {
		facts = map[string]any{}
	}
	facts["head_sha"] = pr.HeadSHA
	facts["url"] = pr.URL
	return WakeException{
		Flow:     RenovateFlowName,
		Kind:     kind,
		Severity: sev,
		Repo:     env.RepoRoot,
		Target:   "#" + strconv.Itoa(pr.Number),
		Summary:  summary,
		Facts:    facts,
		DedupKey: strings.Join([]string{RenovateFlowName, env.RepoRoot, kind, "#" + strconv.Itoa(pr.Number), pr.HeadSHA}, "|"),
	}
}

func mergeFacts(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func scrubReason(s string) string { return Scrub(s, 256) }

func logf(env Env, format string, args ...any) {
	if env.Logf != nil {
		env.Logf(format, args...)
	}
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if strings.EqualFold(l, want) {
			return true
		}
	}
	return false
}

// guardrailHit reports why a PR must not be merged or auto-drained unattended:
// a label or path token from never_unattended, or a path that touches secrets,
// security policy or Terraform. It returns "" when the PR is clear. Labels
// match through NeverUnattendedLabelToken, the matcher every surface shares.
func guardrailHit(pr supervisorforge.PRSummary, files []string, g config.Guardrails) (string, map[string]any) {
	for _, l := range pr.Labels {
		if tok := NeverUnattendedLabelToken([]string{l}, g.NeverUnattended); tok != "" {
			return "label " + tok, map[string]any{"label": l}
		}
	}
	for _, f := range files {
		if why := sensitivePath(f, g.NeverUnattended); why != "" {
			return why, map[string]any{"path": f}
		}
	}
	return "", nil
}

func sensitivePath(p string, tokens []string) string {
	lower := strings.ToLower(p)
	base := path.Base(lower)
	if isSecretsPath(lower, base) {
		return "secrets path"
	}
	if base == "security.md" || strings.HasPrefix(lower, ".github/security") {
		return "security policy"
	}
	if strings.HasSuffix(lower, ".tf") || strings.Contains(lower, "terraform/") {
		return "destructive infra"
	}
	for _, seg := range strings.Split(lower, "/") {
		for _, tok := range tokens {
			if seg == strings.ToLower(tok) {
				return "path token " + tok
			}
		}
	}
	return ""
}

// isSecretsPath matches dedicated secret/secrets path segments or
// secret-material basenames without flagging component directories whose name
// merely contains "secret" (such as vault-secrets-operator/values.yaml).
func isSecretsPath(lower, base string) bool {
	if strings.Contains(base, "secret") ||
		strings.Contains(base, ".sops.") ||
		strings.HasSuffix(base, ".sops") ||
		strings.HasSuffix(base, ".pem") ||
		strings.HasSuffix(base, ".key") {
		return true
	}
	for _, seg := range strings.Split(lower, "/") {
		if seg == "secret" || seg == "secrets" {
			return true
		}
	}
	return false
}

var (
	// bumpArrowRe matches Renovate's "`1.2.3` -> `1.3.0`" table cells.
	bumpArrowRe = regexp.MustCompile("`v?(\\d+(?:\\.\\d+){0,2})`\\s*(?:->|→)\\s*`v?(\\d+(?:\\.\\d+){0,2})`")
	// bumpToRe matches a title's "1.2.3 to 1.3.0".
	bumpToRe   = regexp.MustCompile(`\bv?(\d+(?:\.\d+){0,2})\s+to\s+v?(\d+(?:\.\d+){0,2})\b`)
	majorTable = regexp.MustCompile(`(?i)\|\s*major\s*\|`)
	patchish   = regexp.MustCompile(`(?i)digest|\bpin|lock ?file`)
	// arrowRe counts version arrows; "-->" in an HTML comment is not one.
	arrowRe = regexp.MustCompile(`(?:^|[^-])->|→`)
	// statefulMajorTokenRe matches stateful datastores, databases, caches,
	// queues, storage systems, secret stores, and stateful observability
	// backends whose major upgrades must always require human approval.
	// Optional trailing digits handle versioned names like postgres16 or redis7.
	statefulMajorTokenRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(postgres(?:ql)?|pgbouncer|cloudnative-pg|cnpg|timescaledb|redis|valkey|dragonfly|keydb|memcached|mysql|mariadb|mongo(?:db)?|sqlite|dolt|cockroach(?:db)?|cassandra|scylladb|clickhouse|elasticsearch|opensearch|solr|neo4j|zookeeper|etcd|kafka|redpanda|pulsar|rabbitmq|nats|minio|ceph|rook|longhorn|openebs|vault|consul|keycloak|grafana|mimir|loki|tempo|pyroscope|prometheus|thanos|victoria-?metrics|influxdb|alertmanager)(?:[0-9]+)?(?:$|[^a-z0-9])`)
)

// ClassifyMajorRenovatePR reports whether pr is a major-version update (fail-safe:
// true unless every bump is provably minor or patch) and the first reason found.
func ClassifyMajorRenovatePR(pr supervisorforge.PRSummary) (bool, string) {
	return classifyMajor(pr)
}

// ClassifyStatefulOrLiveMajor reports whether a major Renovate PR must require
// a human renovate-merge approval card even when auto_merge_majors is true.
//
// Fail-closed allowlist: a major PR may auto-merge under auto_merge_majors=true
// only when the repository does NOT deploy on merge, changed files are known
// and non-empty, every changed file is a recognised library-dependency
// manifest/lockfile (or CI workflow / toolchain version file), and no
// stateful/live component token matches. Anything else (container images,
// compose, Helm, Kubernetes/GitOps, Terraform, migrations, unknown or
// unreadable files) requires the renovate-merge approval card.
func ClassifyStatefulOrLiveMajor(pr supervisorforge.PRSummary, files []string, deploysOnMerge bool) (bool, string) {
	if deploysOnMerge {
		return true, "repository deploys on merge"
	}
	if len(files) == 0 {
		return true, "changed files unavailable (failing closed)"
	}
	for _, f := range files {
		if !isRecognizedLibraryDepFile(f) {
			return true, "non-library/live path " + f
		}
	}
	text := strings.Join([]string{pr.Title, pr.HeadRef, strings.Join(pr.Labels, " "), pr.Body, strings.Join(files, "\n")}, "\n")
	if m := statefulMajorTokenRe.FindStringSubmatch(text); len(m) > 1 {
		return true, "stateful/live component " + strings.ToLower(m[1])
	}
	return false, ""
}

// isRecognizedLibraryDepFile reports whether p is a recognised library
// dependency manifest, lockfile, toolchain version file, or GitHub Actions
// workflow file outside live/infra/migration directories.
func isRecognizedLibraryDepFile(p string) bool {
	lower := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(filepath.ToSlash(p))), "./")
	if lower == "" {
		return false
	}
	for _, seg := range strings.Split(lower, "/") {
		switch seg {
		case "helm", "charts", "k8s", "kube", "kubernetes", "manifests", "flux", "argocd",
			"infra", "deploy", "clusters", "migrations", "migrate", "terraform", "gitops", "environments":
			return false
		}
	}
	if strings.HasPrefix(lower, ".github/workflows/") && (strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".yaml")) {
		return true
	}
	base := path.Base(lower)
	switch base {
	case "go.mod", "go.sum", "go.work", "go.work.sum",
		"package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml", "pnpm-workspace.yaml", "bun.lock", "bun.lockb", ".nvmrc", ".node-version",
		"cargo.toml", "cargo.lock", "rust-toolchain", "rust-toolchain.toml",
		"pyproject.toml", "poetry.lock", "uv.lock", "pipfile", "pipfile.lock", "pdm.lock", "setup.py", "setup.cfg", ".python-version",
		"gemfile", "gemfile.lock", ".ruby-version",
		"composer.json", "composer.lock",
		"mix.exs", "mix.lock", "rebar.config", "rebar.lock",
		"pom.xml", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts", "gradle.lockfile", "libs.versions.toml", "gradle-wrapper.properties", "build.sbt",
		"directory.packages.props", "directory.build.props", "packages.lock.json", "global.json",
		"package.swift", "package.resolved", "pubspec.yaml", "pubspec.lock",
		"mise.toml", ".mise.toml", "mise.lock", ".tool-versions", ".go-version":
		return true
	}
	if (strings.HasPrefix(base, "requirements") || strings.HasPrefix(base, "constraints")) && strings.HasSuffix(base, ".txt") {
		return true
	}
	if strings.HasSuffix(base, ".csproj") || strings.HasSuffix(base, ".fsproj") || strings.HasSuffix(base, ".vbproj") {
		return true
	}
	return false
}

// classifyMajor is fail-safe: a PR is major unless every bump is provably
// minor or patch. It returns the first reason it found.
func classifyMajor(pr supervisorforge.PRSummary) (bool, string) {
	title := strings.ToLower(pr.Title)
	switch {
	case strings.Contains(pr.Title, "!:"):
		return true, "title !:"
	case strings.Contains(title, "(major)"):
		return true, "title (major)"
	case strings.Contains(title, "update major"):
		return true, "title update major"
	}
	for _, l := range pr.Labels {
		if strings.EqualFold(l, "major") || strings.EqualFold(l, "type/major") {
			return true, "label " + l
		}
	}
	text := pr.Title + "\n" + pr.Body
	if majorTable.MatchString(text) {
		return true, "table marks a major update"
	}
	var pairs [][2]string
	for _, m := range bumpArrowRe.FindAllStringSubmatch(text, -1) {
		pairs = append(pairs, [2]string{m[1], m[2]})
	}
	for _, m := range bumpToRe.FindAllStringSubmatch(pr.Title, -1) {
		pairs = append(pairs, [2]string{m[1], m[2]})
	}
	if len(pairs) == 0 {
		if patchish.MatchString(text) {
			return false, "digest, pin or lockfile"
		}
		return true, "no parsable version bump"
	}
	if arrows := len(arrowRe.FindAllStringIndex(text, -1)); arrows > len(pairs) {
		return true, "grouped update with unparsed bumps"
	}
	for _, p := range pairs {
		if bumpIsMajor(p[0], p[1]) {
			return true, "semver major bump " + p[0] + " to " + p[1]
		}
	}
	return false, "minor or patch"
}

// bumpIsMajor is true when the bump changes the major version, goes
// backwards, or changes the minor of a 0.x package (breaking by convention).
func bumpIsMajor(from, to string) bool {
	f, t := versionParts(from), versionParts(to)
	if f == nil || t == nil {
		return true
	}
	if t[0] != f[0] {
		return true
	}
	if f[0] == 0 && t[1] != f[1] {
		return true
	}
	return t[1] < f[1] || (t[1] == f[1] && t[2] < f[2])
}

func versionParts(s string) []int {
	parts := strings.Split(s, ".")
	out := []int{0, 0, 0}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || i > 2 {
			return nil
		}
		out[i] = n
	}
	return out
}

// renovateState is renovate-state.json: private to the supervisor, 0600.
type renovateState struct {
	SchemaVersion int                      `json:"schema_version"`
	UpdatedAt     string                   `json:"updated_at"`
	Repos         map[string]*renovateRepo `json:"repos"`
}

type renovateRepo struct {
	PRs map[string]*renovatePRState `json:"prs"`
}

type renovatePRState struct {
	HeadSHA              string `json:"head_sha"`
	RebaseRequestedSHA   string `json:"rebase_requested_for_sha"`
	FixAttempts          int    `json:"fix_attempts"`
	FixBeadID            string `json:"fix_bead_id"`
	NotifiedMajorSHA     string `json:"notified_major_sha"`
	NotifiedGuardrailSHA string `json:"notified_guardrail_sha"`
	NotifiedConflictSHA  string `json:"notified_conflict_sha"`
	NotifiedRedSHA       string `json:"notified_red_sha"`
	NotifiedExhaustedSHA string `json:"notified_exhausted_sha"`

	// merged marks a PR this tick landed; it is dropped from state.
	merged bool
}

func (s *renovateState) repo(root string) *renovateRepo {
	if s.Repos == nil {
		s.Repos = map[string]*renovateRepo{}
	}
	rp := s.Repos[root]
	if rp == nil {
		rp = &renovateRepo{}
		s.Repos[root] = rp
	}
	if rp.PRs == nil {
		rp.PRs = map[string]*renovatePRState{}
	}
	return rp
}

// loadRenovateState reads the state file. An absent file starts clean; a
// corrupt one is moved aside and the flow starts clean, with a warning.
func loadRenovateState(p string, now time.Time, env Env) (*renovateState, error) {
	st := &renovateState{SchemaVersion: renovateStateV}
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, errors.New("supervisorflows: reading renovate state failed")
	}
	if err := json.Unmarshal(raw, st); err != nil {
		aside := p + ".corrupt-" + now.UTC().Format("20060102T150405Z")
		_ = os.Rename(p, aside)
		logf(env, "renovate: state %s was corrupt; moved to %s and starting clean", p, aside)
		return &renovateState{SchemaVersion: renovateStateV}, nil
	}
	return st, nil
}

// saveRenovateState writes the state through a temp file in the same
// directory, then renames it into place, so a crash never leaves a torn file.
func saveRenovateState(p string, st *renovateState) error {
	st.SchemaVersion = renovateStateV
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("supervisorflows: creating renovate state directory failed")
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".renovate-state-*.tmp")
	if err != nil {
		return errors.New("supervisorflows: creating renovate state temp file failed")
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return errors.New("supervisorflows: chmod renovate state failed")
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return errors.New("supervisorflows: writing renovate state failed")
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return errors.New("supervisorflows: syncing renovate state failed")
	}
	if err := tmp.Close(); err != nil {
		return errors.New("supervisorflows: closing renovate state failed")
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return errors.New("supervisorflows: replacing renovate state failed")
	}
	return nil
}

func loadRenovateStateFromStore(ctx context.Context, store RenovateStateStore, env Env) (*renovateState, error) {
	st := &renovateState{SchemaVersion: renovateStateV}
	raw, ok, err := store.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("supervisorflows: loading renovate state: %w", err)
	}
	if !ok || len(raw) == 0 {
		return st, nil
	}
	if err := json.Unmarshal(raw, st); err != nil {
		logf(env, "renovate: stored state was corrupt; starting clean")
		return &renovateState{SchemaVersion: renovateStateV}, nil
	}
	return st, nil
}

func saveRenovateStateToStore(ctx context.Context, store RenovateStateStore, st *renovateState, now time.Time) error {
	st.SchemaVersion = renovateStateV
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := store.Save(ctx, renovateStateV, raw, now); err != nil {
		return fmt.Errorf("supervisorflows: saving renovate state: %w", err)
	}
	return nil
}
