package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/webview"
)

const (
	// unblockPaneReadTimeout bounds one local pane's screen read.
	unblockPaneReadTimeout = 2 * time.Second
	// unblockPaneDigestTimeout bounds one remote HubService.PaneDigest call;
	// the conductor reads its panes concurrently, 2s each.
	unblockPaneDigestTimeout = 15 * time.Second
	// unblockResetGitTimeout bounds one git command of a branch reset.
	unblockResetGitTimeout = 2 * time.Minute
)

// branchShape is the shape of a branch name a reset accepts: no leading
// hyphen (it would read as an option), no whitespace or control bytes.
var branchShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// paneDigester asks a remote client's conductor, through the Hub, for the
// SHA-256 digests of its panes' screens. The raw screens never cross the
// wire.
type paneDigester interface {
	PaneDigest(ctx context.Context, clientID string) (*hubpb.PaneDigestResponse, error)
}

// prodUnblockSource is the supervisorflows.UnblockSource over the
// repositories the supervisor spans.
//
// A local repository is read straight from its board, its drains, its tracker
// and its multiplexer: each pane's screen is read with the multiplexer's
// DumpScreen, hashed on the spot and dropped, so the flow only ever holds the
// digest. A remote Hub client is read through the Hub: its board from
// GET /api/v1/clients/{id}/state and its pane digests from
// HubService.PaneDigest. A Hub or conductor that predates PaneDigest answers
// codes.Unimplemented; that is logged once per client and the client simply
// has no panes this tick (no stall checks), while its exhausted runs and
// blockers are still reported.
//
// Branch resets are local-only: there is no SSH, so a remote client is
// refused.
type prodUnblockSource struct {
	Targets targetResolver
	// Hub reads a remote client's board; nil when [server] is not enabled,
	// which leaves remote clients out entirely.
	Hub *hubAPIClient
	// Digests reads a remote client's pane digests; nil leaves remote panes
	// out (no stall checks), like an Unimplemented Hub.
	Digests paneDigester
	Logf    func(string, ...any)

	// Seams for tests; nil uses the production implementation.
	LoadBoard func(cfg config.Config) (model.Board, error)
	Beads     func(cfg config.Config) beads.Client
	Screens   func(cfg config.Config) func(ctx context.Context, paneID string) (string, error)
	Runner    process.Runner

	mu     sync.Mutex
	warned map[string]bool
}

var _ supervisorflows.UnblockSource = (*prodUnblockSource)(nil)

func (s *prodUnblockSource) warnOnce(format string, args ...any) {
	if s.Logf == nil {
		return
	}
	msg := fmt.Sprintf(format, args...)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.warned[msg] {
		return
	}
	if s.warned == nil {
		s.warned = map[string]bool{}
	}
	s.warned[msg] = true
	s.Logf("%s", msg)
}

func (s *prodUnblockSource) board(cfg config.Config) (model.Board, error) {
	if s.LoadBoard != nil {
		return s.LoadBoard(cfg)
	}
	return store.New(cfg, nil).LoadBoard()
}

func (s *prodUnblockSource) beadsOf(cfg config.Config) beads.Client {
	if s.Beads != nil {
		return s.Beads(cfg)
	}
	return beads.NewCLIWithDir(nil, trackerDirFor(cfg))
}

func (s *prodUnblockSource) screenReader(cfg config.Config) func(ctx context.Context, paneID string) (string, error) {
	if s.Screens != nil {
		return s.Screens(cfg)
	}
	return hubScreenReader(cfg)
}

// clientID names a target for the relay: its Hub client id when it has one,
// else its checkout (the composite relay resolves a root to the local loop).
func unblockClientID(t supervisorTarget) string {
	if t.ClientID != "" {
		return t.ClientID
	}
	return t.RepoRoot
}

// Clients implements supervisorflows.UnblockSource. A target that cannot be
// read is logged and left out of this tick, and named, with any target whose
// blockers could not be read, in a *supervisorflows.UnblockListError; only
// when none can be read is the tick failed.
func (s *prodUnblockSource) Clients(ctx context.Context) ([]supervisorflows.UnblockClient, error) {
	targets, err := s.Targets.Resolve(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve repositories: %w", err)
	}
	var (
		out      []supervisorflows.UnblockClient
		failures []error
		failed   []string
		partial  []error
	)
	for _, t := range targets {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var (
			c    supervisorflows.UnblockClient
			err  error
			derr error
		)
		switch {
		case t.Local:
			c, derr, err = s.local(ctx, t)
		case t.ClientID != "" && s.Hub != nil:
			c, err = s.remote(ctx, t)
		default:
			continue
		}
		if err != nil {
			s.warnOnce("unblock: %s unavailable: %v", unblockClientID(t), err)
			failures = append(failures, fmt.Errorf("%s: %w", unblockClientID(t), err))
			failed = append(failed, t.RepoRoot)
			continue
		}
		if derr != nil {
			partial = append(partial, fmt.Errorf("%s: %w", unblockClientID(t), derr))
			failed = append(failed, t.RepoRoot)
		}
		out = append(out, c)
	}
	if len(out) == 0 && len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	if len(failed) > 0 {
		return out, &supervisorflows.UnblockListError{Repos: failed, Err: errors.Join(append(failures, partial...)...)}
	}
	return out, nil
}

// local reads one repository on this host. drainErr reports a tracker that
// could not be read: the client is returned without its drains and blockers.
func (s *prodUnblockSource) local(ctx context.Context, t supervisorTarget) (c supervisorflows.UnblockClient, drainErr, err error) {
	c = supervisorflows.UnblockClient{ClientID: unblockClientID(t), Repo: t.RepoRoot}
	board, err := s.board(t.Config)
	if err != nil {
		return c, nil, fmt.Errorf("loading board: %w", err)
	}
	for _, r := range board.ExhaustedRuns() {
		c.Exhausted = append(c.Exhausted, supervisorflows.UnblockExhaustion{
			RunID: r.RunID, Bead: r.BeadID, Reason: r.ExhaustedReason,
			PRMerged: r.PR != nil && r.PR.State == model.PrMerged,
		})
	}
	c.Panes = s.localPanes(ctx, t.Config, board)
	// A tracker that cannot be read costs only the drain and blocker lists.
	blocked, wedged, err := s.localDrains(t.Config, board)
	if err != nil {
		s.warnOnce("unblock: %s: blockers unavailable: %v", unblockClientID(t), err)
	}
	c.Blocked = blocked
	c.WedgedEpics = wedged
	return c, err, nil
}

// localPanes reads every active run's pane screen through the local
// multiplexer, concurrently and each bounded, and keeps only its digest. A
// run with no pane, or whose screen is empty or unreadable, has no digest and
// so is not tracked for a stall.
func (s *prodUnblockSource) localPanes(ctx context.Context, cfg config.Config, board model.Board) []supervisorflows.UnblockPane {
	asking := map[string]bool{}
	for _, pq := range board.PendingQuestions() {
		asking[pq.RunID] = true
	}
	runs := board.Active()
	slices.SortFunc(runs, func(a, b model.RunState) int { return strings.Compare(a.RunID, b.RunID) })
	read := s.screenReader(cfg)
	var panes []supervisorflows.UnblockPane
	for _, r := range runs {
		if r.PaneID == nil || *r.PaneID == "" {
			continue
		}
		panes = append(panes, supervisorflows.UnblockPane{RunID: r.RunID, PaneID: *r.PaneID, PendingQuestion: asking[r.RunID]})
	}
	var wg sync.WaitGroup
	for i := range panes {
		wg.Go(func() {
			rctx, cancel := context.WithTimeout(ctx, unblockPaneReadTimeout)
			defer cancel()
			screen, err := read(rctx, panes[i].PaneID)
			if err != nil || screen == "" {
				return
			}
			sum := sha256.Sum256([]byte(screen))
			panes[i].ScreenSHA256 = hex.EncodeToString(sum[:])
		})
	}
	wg.Wait()
	return panes
}

// localDrains measures the local board's active drains for both wedged-epic
// surfacing and unfinished drained beads held back by an unfinished upstream
// blocker that sits outside the drain. An open bead waiting on such a blocker
// is not status "blocked", so the scope is walked bead by bead rather than read
// from the report's Blocked list; a blocker already inside the drain's own
// scope is not a candidate.
func (s *prodUnblockSource) localDrains(cfg config.Config, board model.Board) ([]supervisorflows.UnblockBlocked, []supervisorflows.UnblockWedgedEpic, error) {
	if serverFor(cfg).Mode == config.ServerModeWorker {
		return nil, nil, nil
	}
	entries := drains.Entries(board)
	if len(entries) == 0 {
		return nil, nil, nil
	}
	client := s.beadsOf(cfg)
	report, err := drainstatus.Measure(entries, string(cfg.SelectionMode()), client)
	if err != nil {
		return nil, nil, err
	}
	var wedged []supervisorflows.UnblockWedgedEpic
	for _, e := range report.Entries {
		if !e.Wedged || e.Kind == string(drains.KindBead) {
			continue
		}
		wedged = append(wedged, supervisorflows.UnblockWedgedEpic{
			Epic:       e.ID,
			Reason:     e.WedgedReason,
			Blocked:    slices.Clone(e.Blocked),
			NeedsHuman: slices.Clone(e.NeedsHuman),
		})
	}
	unfinished, err := client.Unfinished()
	if err != nil {
		return nil, wedged, err
	}
	byID := make(map[string]beads.Record, len(unfinished))
	for _, r := range unfinished {
		byID[r.ID] = r
	}
	edges := beads.BlockingEdges(unfinished)
	children := beads.IndexChildren(unfinished)
	never := neverUnattendedTokens(cfg)
	// Every drain entry counts as admitted, done or not (an epic whose
	// children are all closed is still in the drain), as the hub view does.
	admitted := map[string]bool{}
	for _, e := range report.Entries {
		admitted[e.ID] = true
		if e.Kind != string(drains.KindBead) {
			for _, r := range children.Subtree(e.ID) {
				admitted[r.ID] = true
			}
		}
	}
	var out []supervisorflows.UnblockBlocked
	for _, e := range report.Entries {
		if e.Done {
			continue
		}
		scope := []string{e.ID}
		if e.Kind != string(drains.KindBead) {
			for _, r := range children.Subtree(e.ID) {
				scope = append(scope, r.ID)
			}
		}
		inside := make(map[string]bool, len(scope))
		for _, id := range scope {
			inside[id] = true
		}
		for _, bead := range scope {
			if _, ok := byID[bead]; !ok {
				continue
			}
			for _, blocker := range edges[bead] {
				if inside[blocker] {
					continue
				}
				rec, known := byID[blocker]
				out = append(out, supervisorflows.UnblockBlocked{
					Bead: bead, Blocker: blocker,
					BlockerOpen:            known && rec.Status != beads.StatusClosed,
					BlockerAdmitted:        admitted[blocker],
					BlockerLabels:          slices.Clone(rec.Labels),
					BlockerLabelsKnown:     known,
					BlockerNeverUnattended: carriesToken(rec.Labels, never),
				})
			}
		}
	}
	return out, wedged, nil
}

// neverUnattendedTokens is the [guardrails] never_unattended list, lowered.
func neverUnattendedTokens(cfg config.Config) []string {
	out := make([]string, 0, len(cfg.Guardrails.NeverUnattended))
	for _, item := range cfg.Guardrails.NeverUnattended {
		out = append(out, strings.ToLower(item))
	}
	return out
}

// carriesToken reports whether any label carries one of tokens, matched the
// way the scheduler's guardrail matches (selection.LabelTokens).
func carriesToken(labels, tokens []string) bool {
	for _, l := range labels {
		for tok := range selection.LabelTokens(l) {
			if slices.Contains(tokens, tok) {
				return true
			}
		}
	}
	return false
}

// remote reads one Hub client: its board over HTTP and its pane digests over
// gRPC.
func (s *prodUnblockSource) remote(ctx context.Context, t supervisorTarget) (supervisorflows.UnblockClient, error) {
	c := supervisorflows.UnblockClient{ClientID: t.ClientID, Repo: t.RepoRoot}
	hctx, cancel := context.WithTimeout(ctx, supervisorHubQueryTimeout)
	state, err := s.Hub.State(hctx, t.ClientID)
	cancel()
	if err != nil {
		return c, err
	}
	board := state.GetBoard()
	for _, r := range board.GetFleet().GetAttention() {
		if r.GetKind() != webview.KindExhausted {
			continue
		}
		// The view does not say whether the run's PR merged, so PRMerged
		// stays false: only a transient reason clears it unattended.
		c.Exhausted = append(c.Exhausted, supervisorflows.UnblockExhaustion{
			RunID: r.GetRun(), Bead: r.GetBead(), Reason: r.GetReason(),
		})
	}
	admitted := map[string]bool{}
	for _, d := range board.GetDrains() {
		admitted[d.GetId()] = true
	}
	for _, d := range board.GetDrains() {
		if d.GetDone() {
			continue
		}
		if d.GetWedged() && d.GetId() != "" && d.GetKind() != string(drains.KindBead) {
			c.WedgedEpics = append(c.WedgedEpics, supervisorflows.UnblockWedgedEpic{
				Epic:       d.GetId(),
				Reason:     d.GetWedgedReason(),
				Blocked:    slices.Clone(d.GetBlocked()),
				NeedsHuman: slices.Clone(d.GetNeedsHuman()),
			})
		}
		if len(d.GetOutside()) == 0 {
			continue
		}
		// The view names a drain's outside blockers but not which bead each
		// holds up, and not their labels: with BlockerLabelsKnown unset the
		// flow never auto-admits one (it may carry no-auto) and reports it
		// instead. An open bead behind an outside blocker is not "blocked",
		// so a drain with none listed is attributed to the drain's own id.
		bead := d.GetId()
		if len(d.GetBlocked()) > 0 {
			bead = d.GetBlocked()[0]
		}
		for _, b := range d.GetOutside() {
			c.Blocked = append(c.Blocked, supervisorflows.UnblockBlocked{
				Bead: bead, Blocker: b.GetId(), BlockerOpen: b.GetStatus() != beads.StatusClosed,
				BlockerAdmitted: admitted[b.GetId()],
			})
		}
	}
	c.Panes = s.remotePanes(ctx, t.ClientID)
	return c, nil
}

// remotePanes asks the Hub for the client's pane digests. An older Hub or
// conductor answers Unimplemented: logged once, and the client has no panes
// this tick. Any other failure is logged too and also leaves the client
// without panes; it never fails the client's other actions.
func (s *prodUnblockSource) remotePanes(ctx context.Context, clientID string) []supervisorflows.UnblockPane {
	if s.Digests == nil {
		return nil
	}
	dctx, cancel := context.WithTimeout(ctx, unblockPaneDigestTimeout)
	defer cancel()
	resp, err := s.Digests.PaneDigest(dctx, clientID)
	if err != nil {
		if status.Code(err) == codes.Unimplemented {
			s.warnOnce("unblock: client %s (or the hub) does not support pane digests; skipping its stall checks", clientID)
		} else {
			s.warnOnce("unblock: client %s: pane digests unavailable, skipping its stall checks: %s", clientID, status.Convert(err).Message())
		}
		return nil
	}
	var panes []supervisorflows.UnblockPane
	for _, p := range resp.GetPanes() {
		if p.GetPaneId() == "" {
			continue
		}
		panes = append(panes, supervisorflows.UnblockPane{
			RunID: p.GetRunId(), PaneID: p.GetPaneId(),
			ScreenSHA256: validDigest(p.GetSha256()), PendingQuestion: p.GetPendingQuestion(),
		})
	}
	return panes
}

// validDigest returns d when it is a lowercase 64-hex SHA-256, else "" (no
// known screen), so a malformed digest cannot be tracked as one.
func validDigest(d string) string {
	if len(d) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(d); err != nil || d != strings.ToLower(d) {
		return ""
	}
	return d
}

// branchName strips the ref prefixes that all name the same branch.
func branchName(ref string) string {
	for _, p := range []string{"refs/heads/", "refs/remotes/origin/", "origin/"} {
		ref = strings.TrimPrefix(ref, p)
	}
	return ref
}

// protectedBranch reports whether branch is a default or base branch a reset
// must never touch: main, master, the configured [worktree] base_ref and the
// base ref and target branch of the run that owns it.
func protectedBranch(branch string, cfg config.Config, run model.RunState) bool {
	b := branchName(branch)
	for _, p := range []string{"main", "master", "HEAD", cfg.Worktree.BaseRef, run.BaseRef, run.TargetBranch} {
		if p != "" && b == branchName(p) {
			return true
		}
	}
	return false
}

// ResetBranch implements supervisorflows.UnblockSource: one clean reset of
// branch in the worktree of the local run that owns it — abort a stuck
// rebase or merge, fetch the branch from origin, reset the worktree hard to
// it and drop untracked files. It is local-only (a remote client has no SSH
// path and is refused) and refuses default and base branches.
func (s *prodUnblockSource) ResetBranch(ctx context.Context, c supervisorflows.UnblockClient, branch, _ string) error {
	name := branchName(branch)
	if !branchShape.MatchString(name) || strings.Contains(name, "..") || strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".lock") {
		return fmt.Errorf("refusing to reset %q: not a plain branch name", supervisorflows.Scrub(branch, 64))
	}
	t, err := s.localTargetOf(ctx, c)
	if err != nil {
		return err
	}
	board, err := s.board(t.Config)
	if err != nil {
		return fmt.Errorf("loading board: %w", err)
	}
	var owner *model.RunState
	for _, r := range board.AllRuns() {
		if r.Active() && branchName(r.Branch) == name && r.Worktree != "" {
			owner = &r
			break
		}
	}
	if owner == nil {
		// Protection needs the owning run's base ref too, but with no owner
		// there is nothing to reset either way; still name the refusal.
		if protectedBranch(name, t.Config, model.RunState{}) {
			return fmt.Errorf("refusing to reset %s: it is a default or base branch", name)
		}
		return fmt.Errorf("no active run in %s owns branch %s", t.RepoRoot, name)
	}
	if protectedBranch(name, t.Config, *owner) {
		return fmt.Errorf("refusing to reset %s: it is a default or base branch", name)
	}
	if info, statErr := os.Stat(owner.Worktree); statErr != nil || !info.IsDir() {
		return fmt.Errorf("worktree of branch %s is missing", name)
	}
	return s.resetWorktree(owner.Worktree, name)
}

// localTargetOf finds the local repository c names; a client that matches no
// local repository is remote and is refused.
func (s *prodUnblockSource) localTargetOf(ctx context.Context, c supervisorflows.UnblockClient) (supervisorTarget, error) {
	targets, err := s.Targets.Resolve(ctx)
	if err != nil {
		return supervisorTarget{}, fmt.Errorf("resolve repositories: %w", err)
	}
	var locals []supervisorTarget
	for _, t := range targets {
		if t.Local {
			locals = append(locals, t)
		}
	}
	if t := matchLocal(locals, c.ClientID); t != nil {
		return *t, nil
	}
	if t := matchLocal(locals, c.Repo); t != nil && c.ClientID == "" {
		return *t, nil
	}
	return supervisorTarget{}, fmt.Errorf("refusing to reset a branch of client %s: branch reset is local-only (no SSH to a remote host)",
		supervisorflows.Scrub(c.ClientID, 64))
}

// resetWorktree runs the clean reset in dir, which must have branch checked
// out.
func (s *prodUnblockSource) resetWorktree(dir, branch string) error {
	runner := s.Runner
	if runner == nil {
		runner = process.Default
	}
	git := func(noCheck bool, args ...string) (string, error) {
		res, err := runner.Run(append([]string{"git"}, args...), process.Options{Cwd: dir, Timeout: unblockResetGitTimeout, NoCheck: noCheck})
		if err != nil {
			var failed *process.CommandFailed
			if errors.As(err, &failed) {
				return "", fmt.Errorf("resetting %s: %s", branch, supervisorflows.Scrub(failed.Result.Describe(), 256))
			}
			return "", fmt.Errorf("resetting %s: %w", branch, err)
		}
		return res.Stdout, nil
	}
	head, err := git(false, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return err
	}
	if strings.TrimSpace(head) == "HEAD" {
		// A rebase in progress detaches HEAD; the branch it is rebasing is
		// named in the rebase state. Only that branch's own stuck rebase is
		// aborted; any other detached HEAD is refused below.
		if rebasing := rebasingBranch(dir, git); rebasing == "refs/heads/"+branch {
			_, _ = git(true, "rebase", "--abort")
			if head, err = git(false, "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
				return err
			}
		}
	}
	if strings.TrimSpace(head) != branch {
		return fmt.Errorf("refusing to reset: the worktree has %q checked out, not %s", supervisorflows.Scrub(strings.TrimSpace(head), 64), branch)
	}
	// Nothing to abort exits non-zero; that is fine.
	_, _ = git(true, "rebase", "--abort")
	_, _ = git(true, "merge", "--abort")
	for _, args := range [][]string{
		{"fetch", "origin", "--", "+refs/heads/" + branch + ":refs/remotes/origin/" + branch},
		{"reset", "--hard", "origin/" + branch},
		{"clean", "-fd"},
	} {
		if _, err := git(false, args...); err != nil {
			return err
		}
	}
	return nil
}

// rebasingBranch names the ref (refs/heads/<branch>) an in-progress rebase in
// dir is rebasing, or "" when none is. git reports the state path relative to
// the worktree (or absolute), so it is resolved against dir.
func rebasingBranch(dir string, git func(bool, ...string) (string, error)) string {
	for _, state := range []string{"rebase-merge", "rebase-apply"} {
		path, err := git(false, "rev-parse", "--git-path", state+"/head-name")
		path = strings.TrimSpace(path)
		if err != nil || path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		if raw, err := os.ReadFile(path); err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	return ""
}

// hubPaneDigests is the paneDigester over HubService.PaneDigest on the Hub's
// gRPC address, dialled lazily on first use.
type hubPaneDigests struct {
	address  string
	token    func() string
	tokenErr error

	mu     sync.Mutex
	cc     *grpc.ClientConn
	client hubpb.HubServiceClient
}

var _ paneDigester = (*hubPaneDigests)(nil)

// newHubPaneDigests returns the digester for server, or nil when [server] is
// not enabled. The bearer token is read lazily and never logged.
func newHubPaneDigests(server config.Server, logf func(string, ...any)) *hubPaneDigests {
	if !server.Enabled {
		return nil
	}
	tok, err := resolveSupervisorLazyHubToken(server, isSupervisorRuntime(), logf, nil)
	return &hubPaneDigests{address: server.Address, token: tok, tokenErr: err}
}

func (h *hubPaneDigests) conn() (hubpb.HubServiceClient, error) {
	if h.tokenErr != nil {
		return nil, h.tokenErr
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.client != nil {
		return h.client, nil
	}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(paneBearer{token: h.token}),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: time.Second, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 10 * time.Second},
			MinConnectTimeout: 5 * time.Second,
		}),
	}
	if config.IsLoopbackAddress(h.address) {
		// A corporate HTTPS_PROXY must never carry loopback hub traffic.
		opts = append(opts, grpc.WithNoProxy())
	}
	cc, err := grpc.NewClient(h.address, opts...)
	if err != nil {
		return nil, fmt.Errorf("hub address %s is unusable: %w", h.address, err)
	}
	h.cc, h.client = cc, hubpb.NewHubServiceClient(cc)
	return h.client, nil
}

// Close releases the connection, if one was dialled.
func (h *hubPaneDigests) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cc == nil {
		return nil
	}
	err := h.cc.Close()
	h.cc, h.client = nil, nil
	return err
}

// PaneDigest implements paneDigester.
func (h *hubPaneDigests) PaneDigest(ctx context.Context, clientID string) (*hubpb.PaneDigestResponse, error) {
	client, err := h.conn()
	if err != nil {
		return nil, err
	}
	return client.PaneDigest(ctx, &hubpb.PaneDigestRequest{ClientId: clientID})
}

// paneBearer sends the hub bearer token as per-call metadata over the
// plaintext transport (the hub is loopback or operator-chosen).
type paneBearer struct{ token func() string }

func (b paneBearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if b.token == nil {
		return nil, nil
	}
	if t := b.token(); t != "" {
		return map[string]string{"authorization": "Bearer " + t}, nil
	}
	return nil, nil
}

func (paneBearer) RequireTransportSecurity() bool { return false }
