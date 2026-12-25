package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/term"
)

const (
	// deployBlastScript is the blast-radius helper below the repository's
	// core root (assetroots.Roots.CoreRoot).
	deployBlastScript = ".lotan/scripts/blast_radius.py"
	// deployBlastTimeout bounds one blast_radius.py run.
	deployBlastTimeout = 30 * time.Second
	// deployBlastBytes caps the JSON a blast_radius.py run may print.
	deployBlastBytes = 1 << 20
	// deployFilesMetadataKey is the deploy bead metadata key listing the
	// paths the deploy touches.
	deployFilesMetadataKey = "files"
	// deployAskApproved is the option a person picks to approve a deploy in
	// the lotan-deploy skill's single "Approve this deploy?" gate.
	deployAskApproved = "yes"
	// deployAskApproverRole is the hub role whose yes approves a deploy; an
	// answer with no role counts as one.
	deployAskApproverRole = "admin"
)

// prodDeploySource is the supervisorflows.DeploySource over the local
// repositories the supervisor spans: the deploy beads of each repository, the
// lotan ask approvals on its board, the supervisor's in-flight subagents and
// the repository's blast_radius.py.
type prodDeploySource struct {
	targets targetResolver
	// state reads RuntimeState.InFlightSubagents; nil treats every deploy
	// subagent as finished.
	state *supervisorrun.Store
	run   process.Runner
	logf  func(string, ...any)

	// Seams for tests; nil uses the production implementation.
	beadsFor func(cfg config.Config) beads.Client
	board    func(cfg config.Config) (model.Board, error)
	now      func() time.Time
}

func (s *prodDeploySource) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

var (
	_ supervisorflows.DeploySource   = (*prodDeploySource)(nil)
	_ supervisorflows.DeployAttester = (*prodDeploySource)(nil)
)

func (s *prodDeploySource) warn(format string, args ...any) {
	if s.logf != nil {
		s.logf(format, args...)
	}
}

func (s *prodDeploySource) client(cfg config.Config) beads.Client {
	if s.beadsFor != nil {
		return s.beadsFor(cfg)
	}
	return beads.NewCLIWithDir(nil, trackerDirFor(cfg))
}

func (s *prodDeploySource) loadBoard(cfg config.Config) (model.Board, error) {
	if s.board != nil {
		return s.board(cfg)
	}
	return store.New(cfg, nil).LoadBoard()
}

func (s *prodDeploySource) runner() process.Runner {
	if s.run != nil {
		return s.run
	}
	return process.Default
}

// Deploys implements supervisorflows.DeploySource. A repository that cannot be
// read is skipped with a warning and named in a *DeployListError returned with
// the beads of the others; a failure to resolve the repositories at all, or
// every repository failing, is a plain error.
func (s *prodDeploySource) Deploys(ctx context.Context) ([]supervisorflows.DeployBead, error) {
	targets, err := s.targets.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	running, counters := s.runtime()
	var (
		out      []supervisorflows.DeployBead
		failures []error
		failed   []string
		tried    int
	)
	for _, t := range targets {
		if !t.Local || !t.Config.Supervisor.Deploy.Enabled {
			continue
		}
		tried++
		found, err := s.repoDeploys(t, running, counters)
		if err != nil {
			s.warn("deploy: %s: %v", t.RepoRoot, err)
			failures = append(failures, fmt.Errorf("%s: %w", t.RepoRoot, err))
			failed = append(failed, t.RepoRoot)
			continue
		}
		out = append(out, found...)
	}
	switch {
	case len(out) == 0 && tried > 0 && len(failures) == tried:
		return nil, errors.Join(failures...)
	case len(failures) > 0:
		return out, &supervisorflows.DeployListError{Repos: failed, Err: errors.Join(failures...)}
	}
	return out, nil
}

// runtime reads the supervisor's runtime state: the set of beads an in-flight
// subagent targets, and the flow counters. The runtime state keeps a subagent
// only while it runs, so presence means the deploy it was dispatched for has
// not finished.
func (s *prodDeploySource) runtime() (running map[string]bool, counters map[string]int) {
	running = map[string]bool{}
	if s.state == nil {
		return running, nil
	}
	st, err := s.state.Load()
	if err != nil {
		s.warn("deploy: reading the runtime state: %v", err)
		return running, nil
	}
	for _, a := range st.InFlightSubagents {
		running[a.Target] = true
	}
	return running, st.ResetCounters
}

// deployScope is the set of unfinished beads whose deploys the supervisor
// tracks: every bead of an active drain (a drained bead, or an epic's whole
// subtree), every bead a live run works, and every unfinished bead that
// blocks one of those, transitively. A deploy bead outside it is historical
// backlog and never gets a card.
func deployScope(board model.Board, unfinished []beads.Record, edges map[string][]string) map[string]bool {
	children := beads.IndexChildren(unfinished)
	var roots []string
	for _, e := range drains.Entries(board) {
		roots = append(roots, e.ID)
		if e.Kind != drains.KindBead {
			for _, r := range children.Subtree(e.ID) {
				roots = append(roots, r.ID)
			}
		}
	}
	for _, r := range board.Active() {
		roots = append(roots, r.BeadID)
	}
	scope := map[string]bool{}
	for len(roots) > 0 {
		id := roots[len(roots)-1]
		roots = roots[:len(roots)-1]
		if id == "" || scope[id] {
			continue
		}
		scope[id] = true
		roots = append(roots, edges[id]...)
	}
	return scope
}

// withheldLocalPostMerge returns unfinished bead IDs held back by two-phase
// post-merge closeout for active local epic drains that have not yet reached
// CloseoutPostMerge.
func withheldLocalPostMerge(board model.Board, unfinished []beads.Record) map[string]bool {
	withheld := map[string]bool{}
	for _, e := range drains.Entries(board) {
		if e.Kind == drains.KindBead {
			continue
		}
		if e.Closeout != nil && e.Closeout.Stage == model.CloseoutPostMerge {
			continue
		}
		for id := range selection.PostMergeSet(e.ID, unfinished) {
			withheld[id] = true
		}
	}
	return withheld
}

func (s *prodDeploySource) repoDeploys(t supervisorTarget, running map[string]bool, counters map[string]int) ([]supervisorflows.DeployBead, error) {
	cfg := t.Config
	client := s.client(cfg)
	unfinished, err := client.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("listing beads: %w", err)
	}
	board, err := s.loadBoard(cfg)
	if err != nil {
		return nil, fmt.Errorf("reading the board: %w", err)
	}
	edges := beads.BlockingEdges(unfinished)
	// ClientID names the repository for the relay and the card id; the key is
	// stable whether or not a Hub client currently fronts the repository.
	clientID := t.RepoKey
	if clientID == "" {
		clientID = t.RepoRoot
	}
	waiting := waitingRuns(board)
	scope := deployScope(board, unfinished, edges)
	withheld := withheldLocalPostMerge(board, unfinished)
	// worked are the beads a live conductor run works: a deploy the subagent
	// handed off to the conductor is still under way, not finished unclosed.
	// The bead's in_progress status alone is no such evidence: the deploy
	// subagent claims the bead itself and may leave it in_progress.
	worked := map[string]bool{}
	for _, r := range board.Active() {
		worked[r.BeadID] = true
	}

	titles := make(map[string]string, len(unfinished))
	for _, rec := range unfinished {
		titles[rec.ID] = rec.Title
	}
	blanketAuth := blanketDeployAuthFromBoard(board.DeployAuth, s.clock())

	var out []supervisorflows.DeployBead
	listed := map[string]bool{}
	for _, rec := range unfinished {
		if !isDeployRecord(rec) {
			continue
		}
		// A dispatched deploy that failed is released as blocked. It stays
		// listed, never unblocked or approved, so the flow can still report
		// that its subagent finished with the bead unclosed.
		blocked := rec.Status == beads.StatusBlocked
		if !blocked && rec.Status != beads.StatusOpen && rec.Status != beads.StatusInProgress {
			continue
		}
		d := supervisorflows.DeployBead{
			ClientID: clientID, Repo: t.RepoRoot, Bead: rec.ID, Title: rec.Title, Labels: slices.Clone(rec.Labels),
			Files: deployFiles(rec), Unblocked: !blocked && len(edges[rec.ID]) == 0 && !withheld[rec.ID], AskApproved: !blocked && !withheld[rec.ID] && askApproved(board, rec.ID),
			Finished: !running[rec.ID], Description: rec.Description, Parent: rec.Parent, ParentTitle: titles[rec.Parent],
			ExternalRef: rec.ExternalRef, Running: worked[rec.ID], InDrain: scope[rec.ID], BlanketAuth: blanketAuth,
		}
		if !scope[rec.ID] && !d.AskApproved && !running[rec.ID] && !dispatched(counters, d) {
			continue // undrained backlog: no card, no prompt pane
		}
		d.Dependents = dependentsOf(rec.ID, clientID, waiting, edges)
		listed[rec.ID] = true
		out = append(out, d)
	}

	// A deploy bead that has closed is gone from the unfinished listing, but
	// runs may still be waiting on it: find it through those runs' blockers.
	for _, w := range waiting {
		rec, err := client.Show(w.BeadID)
		if err != nil {
			s.warn("deploy: reading %s: %v", w.BeadID, err)
			continue
		}
		for _, id := range blockingIDs(rec) {
			if listed[id] {
				continue
			}
			dep, err := client.Show(id)
			if err != nil || !isDeployRecord(dep) || dep.Status != beads.StatusClosed {
				continue
			}
			listed[id] = true
			out = append(out, supervisorflows.DeployBead{
				ClientID: clientID, Repo: t.RepoRoot, Bead: id, Title: dep.Title, Labels: slices.Clone(dep.Labels),
				Files: deployFiles(dep), Closed: true, Finished: !running[id],
				Dependents: closedDependents(id, clientID, waiting, client),
			})
		}
	}
	return out, nil
}

func blanketDeployAuthFromBoard(auth *model.DeployAuth, now time.Time) *supervisorflows.BlanketDeployAuth {
	if !auth.ActiveAt(now) {
		return nil
	}
	out := &supervisorflows.BlanketDeployAuth{
		GrantID:   auth.GrantID,
		GrantedBy: auth.GrantedBy,
		NoExpiry:  auth.NoExpiry,
		Note:      auth.Note,
	}
	if auth.GrantedAt != "" {
		if t, err := time.Parse(time.RFC3339, auth.GrantedAt); err == nil {
			out.GrantedAt = t.UTC()
		}
	}
	if !auth.NoExpiry && auth.ExpiresAt != "" {
		t, err := time.Parse(time.RFC3339, auth.ExpiresAt)
		if err != nil {
			return nil
		}
		out.ExpiresAt = t.UTC()
	}
	return out
}

// dispatched reports whether the flow dispatched d's deploy and has not yet
// verified it closed.
func dispatched(counters map[string]int, d supervisorflows.DeployBead) bool {
	return counters[supervisorflows.DeployExecKey(d)] > 0 && counters[supervisorflows.DeployDoneKey(d)] == 0
}

func isDeployRecord(rec beads.Record) bool {
	return selection.IsDeployBead(selection.Candidate{Labels: rec.Labels})
}

// waitingRuns are the runs a deploy may be holding back: exhausted or blocked.
func waitingRuns(board model.Board) []model.RunState {
	return append(board.ExhaustedRuns(), board.BlockedRuns()...)
}

// dependentsOf are the waiting runs whose bead has an unsatisfied blocking
// edge to the deploy bead.
func dependentsOf(deploy, clientID string, waiting []model.RunState, edges map[string][]string) []supervisorflows.DeployDependent {
	var out []supervisorflows.DeployDependent
	for _, w := range waiting {
		if slices.Contains(edges[w.BeadID], deploy) {
			out = append(out, supervisorflows.DeployDependent{ClientID: clientID, RunID: w.RunID})
		}
	}
	return out
}

// closedDependents are the waiting runs whose bead depends on the closed
// deploy bead, read from each run bead's own record.
func closedDependents(deploy, clientID string, waiting []model.RunState, client beads.Client) []supervisorflows.DeployDependent {
	var out []supervisorflows.DeployDependent
	for _, w := range waiting {
		rec, err := client.Show(w.BeadID)
		if err == nil && slices.Contains(blockingIDs(rec), deploy) {
			out = append(out, supervisorflows.DeployDependent{ClientID: clientID, RunID: w.RunID})
		}
	}
	return out
}

// blockingIDs are the ids rec depends on through a blocks dependency, in
// either bd dependency shape.
func blockingIDs(rec beads.Record) []string {
	var ids []string
	for _, dep := range rec.Dependencies {
		kind, id := dep.Type, dep.DependsOnID
		if kind == "" {
			kind, id = dep.DependencyType, dep.ID
		}
		if strings.EqualFold(kind, beads.BlockingDependency) && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// askApproved reports whether a person approved the deploy bead through lotan
// ask: a run working the bead asked a yes/no question and an admin answered
// yes. An answer with no role (a local answer or an older line) counts as an
// admin's; the hub client already refuses a non-admin answer on a deploy run,
// and this check keeps an out-of-band one from approving.
func askApproved(board model.Board, bead string) bool {
	for _, run := range board.AllRuns() {
		if run.BeadID != bead {
			continue
		}
		for _, q := range run.Questions {
			if q.Answer == nil || !strings.EqualFold(strings.TrimSpace(*q.Answer), deployAskApproved) {
				continue
			}
			if role := strings.TrimSpace(q.AnsweredRole); role != "" && !strings.EqualFold(role, deployAskApproverRole) {
				continue
			}
			if slices.ContainsFunc(q.Options, func(o string) bool { return strings.EqualFold(o, deployAskApproved) }) {
				return true
			}
		}
	}
	return false
}

// deployFiles are the paths the deploy bead's metadata lists, if any.
func deployFiles(rec beads.Record) []string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(rec.Metadata, &fields) != nil {
		return nil
	}
	var files []string
	if json.Unmarshal(fields[deployFilesMetadataKey], &files) != nil {
		return nil
	}
	return files
}

// HeadCommit implements supervisorflows.DeployAttester: the repository's
// current HEAD commit, as git reads it.
func (s *prodDeploySource) HeadCommit(_ context.Context, d supervisorflows.DeployBead) (string, error) {
	res, err := s.runner().Run([]string{"git", "-C", d.Repo, "rev-parse", "--verify", "HEAD"}, process.Options{Cwd: d.Repo, Timeout: deployBlastTimeout})
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	commit := strings.TrimSpace(res.Stdout)
	if commit == "" {
		return "", errors.New("git rev-parse HEAD printed no commit")
	}
	return commit, nil
}

// AttestDeploy implements supervisorflows.DeployAttester: it records the
// attestation on the deploy bead as the supervisor_deploy_approval metadata
// key (other keys kept) plus a one-line comment for people reading the bead.
// It fails closed, recording nothing, when the approved commit is empty,
// HEAD cannot be read, or HEAD has moved since the card was published.
func (s *prodDeploySource) AttestDeploy(ctx context.Context, d supervisorflows.DeployBead, a supervisorflows.DeployAttestation) (supervisorflows.DeployAttestation, error) {
	if a.Scope.Commit == "" {
		return a, errors.New("the approval names no commit")
	}
	targets, err := s.targets.Resolve(ctx)
	if err != nil {
		return a, err
	}
	i := slices.IndexFunc(targets, func(t supervisorTarget) bool { return t.Local && t.RepoRoot == d.Repo })
	if i < 0 {
		return a, fmt.Errorf("repository %s is not a local supervisor target", d.Repo)
	}
	head, err := s.HeadCommit(ctx, d)
	if err != nil {
		return a, err
	}
	if head != a.Scope.Commit {
		return a, fmt.Errorf("HEAD moved from the approved commit %s to %s", a.Scope.Commit, head)
	}
	client := s.client(targets[i].Config)
	rec, err := client.Show(d.Bead)
	if err != nil {
		return a, fmt.Errorf("reading %s: %w", d.Bead, err)
	}
	meta, err := beads.MergeMetadataJSON(rec.Metadata, supervisorflows.DeployAttestationMetadataKey, a)
	if err != nil {
		return a, err
	}
	if err := client.SetMetadata(d.Bead, meta); err != nil {
		return a, fmt.Errorf("recording the attestation on %s: %w", d.Bead, err)
	}
	comment := fmt.Sprintf("supervisor deploy approval: approval_id=%s verdict=%s decided_by=%s at=%s commit=%s",
		a.ApprovalID, a.Verdict, a.DecidedBy, a.ApprovedAt.Format(time.RFC3339), a.Scope.Commit)
	if a.DecidedBy == supervisorflows.DeployDecidedByBlanket {
		if a.GrantID != "" {
			comment += " grant_id=" + a.GrantID
		}
		if a.GrantedBy != "" {
			comment += " granted_by=" + strings.Join(strings.Fields(a.GrantedBy), " ")
		}
	}
	if a.Note != "" {
		comment += " note=" + strings.Join(strings.Fields(a.Note), " ")
	}
	if err := client.Comment(d.Bead, comment); err != nil {
		s.warn("deploy: commenting the approval on %s: %v", d.Bead, err)
	}
	return a, nil
}

// BlastRadius implements supervisorflows.DeploySource: it runs the
// repository's blast_radius.py over the deploy's files and parses the JSON it
// prints. A repository without the script has no blast radius to report.
func (s *prodDeploySource) BlastRadius(_ context.Context, d supervisorflows.DeployBead) (*supervisorflows.DeployBlastRadius, error) {
	roots, err := assetroots.Load(config.Config{RepoRoot: d.Repo})
	if err != nil {
		return nil, err
	}
	script := filepath.Join(roots.CoreRoot, deployBlastScript)
	if info, err := os.Stat(script); err != nil || !info.Mode().IsRegular() {
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if err := validDeployFiles(d.Files); err != nil {
		return nil, err
	}
	argv := []string{"python3", script, "--repo", d.Repo}
	if len(d.Files) > 0 {
		argv = append(argv, "--files")
		argv = append(argv, d.Files...)
	}
	res, err := s.runner().Run(argv, process.Options{Cwd: d.Repo, Timeout: deployBlastTimeout})
	if err != nil {
		return nil, fmt.Errorf("blast_radius.py: %w", err)
	}
	out := strings.TrimSpace(res.Stdout)
	if len(out) > deployBlastBytes {
		return nil, errors.New("blast_radius.py: output is too large")
	}
	var blast supervisorflows.DeployBlastRadius
	if err := json.Unmarshal([]byte(out), &blast); err != nil {
		return nil, errors.New("blast_radius.py: output is not the expected JSON")
	}
	return &blast, nil
}

// validDeployFiles rejects bead-supplied paths that would reach blast_radius.py
// as something other than a path: an empty entry, a leading '-' (read as a
// flag) or a control character. The caller fails closed on the error.
func validDeployFiles(files []string) error {
	for _, f := range files {
		if f == "" || f[0] == '-' || strings.ContainsFunc(f, unicode.IsControl) {
			return fmt.Errorf("refusing unsafe deploy file path %q", term.ScrubTerminalText(f))
		}
	}
	return nil
}
