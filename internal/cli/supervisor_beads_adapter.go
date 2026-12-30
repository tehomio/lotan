package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// alertSourceLabelPrefix prefixes the label an alert bead carries to name the
// feed source it came from: source:<source>.
const alertSourceLabelPrefix = "source:"

// renovateFixLabel marks the fix beads the renovate flow files and finds.
const renovateFixLabel = "renovate-fix"

// repoTracker resolves the tracker directory (the directory holding the bd
// workspace) of the repository checked out at repo. The production resolver
// loads the repository's layered config, so a stealth-mode repository reads
// its tracker under ~/.lotan and a committed one its own checkout.
type repoTracker func(repo string) (string, error)

// trackerOfRepo is the production repoTracker.
func trackerOfRepo(repo string) (string, error) {
	if strings.TrimSpace(repo) == "" {
		return "", errors.New("no repository root")
	}
	// target_repo and channel_repos accept ~ paths.
	root, ok := fspath.ExpandUser(strings.TrimSpace(repo))
	if !ok {
		return "", fmt.Errorf("cannot expand repository path %q", repo)
	}
	cfg, err := config.Load(root, "")
	if err != nil {
		return "", fmt.Errorf("loading config of %s: %w", root, err)
	}
	return trackerDirFor(cfg), nil
}

// repoBeads builds the bd client of one repository, memoising the tracker
// directory so a flow that lists and then files in one tick resolves the
// repository's config once.
type repoBeads struct {
	// Runner runs bd; nil means process.Default.
	Runner process.Runner
	// Tracker resolves a repository's tracker directory; nil means
	// trackerOfRepo.
	Tracker repoTracker

	mu   sync.Mutex
	dirs map[string]string
}

func (r *repoBeads) dir(repo string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d, ok := r.dirs[repo]; ok {
		return d, nil
	}
	resolve := r.Tracker
	if resolve == nil {
		resolve = trackerOfRepo
	}
	d, err := resolve(repo)
	if err != nil {
		return "", err
	}
	if r.dirs == nil {
		r.dirs = map[string]string{}
	}
	r.dirs[repo] = d
	return d, nil
}

func (r *repoBeads) client(repo string) (*beads.CLI, string, error) {
	d, err := r.dir(repo)
	if err != nil {
		return nil, "", err
	}
	return beads.NewCLIWithDir(r.Runner, d), d, nil
}

// bdAlertBeads is the supervisorflows.AlertBeads over the repositories' bd
// trackers: it lists the unfinished beads carrying source:<source> and
// comments on them. It never creates a bead; the LLM does.
type bdAlertBeads struct{ repoBeads }

var (
	_ supervisorflows.AlertBeads      = (*bdAlertBeads)(nil)
	_ supervisorflows.AlertBeadCloser = (*bdAlertBeads)(nil)
)

// OpenAlertBeads implements supervisorflows.AlertBeads: the beads `bd list`
// reports unfinished (open, in progress or blocked; closed ones are excluded
// by bd itself) that carry the label source:<source>.
func (b *bdAlertBeads) OpenAlertBeads(_ context.Context, repo, source string) ([]supervisorflows.AlertBead, error) {
	if strings.TrimSpace(source) == "" {
		return nil, errors.New("alert beads: no source")
	}
	cli, _, err := b.client(repo)
	if err != nil {
		return nil, fmt.Errorf("alert beads: %w", err)
	}
	records, err := cli.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("alert beads: %w", err)
	}
	want := alertSourceLabelPrefix + source
	out := []supervisorflows.AlertBead{}
	for _, r := range records {
		if !slices.Contains(r.Labels, want) {
			continue
		}
		prio := 0
		if r.Priority != nil {
			prio = *r.Priority
		}
		out = append(out, supervisorflows.AlertBead{
			ID: r.ID, Title: r.Title, Description: r.Description, Priority: prio, Labels: slices.Clone(r.Labels),
		})
	}
	return out, nil
}

// CommentBead implements supervisorflows.AlertBeads.
func (b *bdAlertBeads) CommentBead(_ context.Context, repo, id, text string) error {
	if !beads.ValidID(id) {
		return fmt.Errorf("alert beads: %q is not a bead id", supervisorflows.Scrub(id, 64))
	}
	cli, _, err := b.client(repo)
	if err != nil {
		return fmt.Errorf("alert beads: %w", err)
	}
	return cli.Comment(id, text)
}

// CloseBead implements supervisorflows.AlertBeadCloser.
func (b *bdAlertBeads) CloseBead(_ context.Context, repo, id, reason string) error {
	if !beads.ValidID(id) {
		return fmt.Errorf("alert beads: %q is not a bead id", supervisorflows.Scrub(id, 64))
	}
	cli, _, err := b.client(repo)
	if err != nil {
		return fmt.Errorf("alert beads: %w", err)
	}
	return cli.Close(id, reason)
}

// bdBackingChecker implements supervisorrun.BackingStateChecker over local bd
// trackers so answered escalations referencing closed beads close automatically
// in local supervisor mode.
type bdBackingChecker struct {
	repoBeads
	defaultRepo string
}

var _ supervisorrun.BackingStateChecker = (*bdBackingChecker)(nil)

func (*bdBackingChecker) ApprovalClosed(context.Context, string, string) (bool, string, error) {
	return false, "", nil
}

func (*bdBackingChecker) DeployRunClosed(context.Context, string, string) (bool, string, error) {
	return false, "", nil
}

func (c *bdBackingChecker) BeadClosed(_ context.Context, repo, beadID string) (bool, string, error) {
	if !beads.ValidID(beadID) {
		return false, "", nil
	}
	if strings.TrimSpace(repo) == "" {
		repo = c.defaultRepo
	}
	if strings.TrimSpace(repo) == "" {
		return false, "", nil
	}
	cli, _, err := c.client(repo)
	if err != nil {
		return false, "", err
	}
	rec, err := cli.Show(beadID)
	if err != nil {
		return false, "", err
	}
	if strings.EqualFold(strings.TrimSpace(rec.Status), beads.StatusClosed) {
		return true, "bead " + beadID + " is closed", nil
	}
	return false, "", nil
}

// bdChoreBeads is the supervisorflows.ChoreBeads over the repositories' bd
// trackers: the unfinished beads labelled human-chore, with the due date
// `lotan supervisor bead create --type chore --due` stamps in metadata.due_at.
type bdChoreBeads struct{ repoBeads }

var _ supervisorflows.ChoreBeads = (*bdChoreBeads)(nil)

// OpenChores implements supervisorflows.ChoreBeads.
func (b *bdChoreBeads) OpenChores(_ context.Context, repo string) ([]supervisorflows.ChoreBead, error) {
	cli, _, err := b.client(repo)
	if err != nil {
		return nil, fmt.Errorf("chore beads: %w", err)
	}
	records, err := cli.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("chore beads: %w", err)
	}
	out := []supervisorflows.ChoreBead{}
	for _, r := range records {
		if !slices.Contains(r.Labels, supervisorflows.ChoreLabel) {
			continue
		}
		out = append(out, supervisorflows.ChoreBead{ID: r.ID, Title: r.Title, DueAt: choreDueAt(r.Metadata)})
	}
	return out, nil
}

// choreDueAt reads metadata.due_at; "" when the metadata is absent, not an
// object, or holds no string there.
func choreDueAt(raw json.RawMessage) string {
	var meta struct {
		DueAt string `json:"due_at"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &meta) != nil {
		return ""
	}
	return meta.DueAt
}

// bdFixBeads is the supervisorflows.FixBeads over the repositories' bd
// trackers: it lists the unfinished renovate-fix beads and files new ones
// with `bd create --json`.
type bdFixBeads struct{ repoBeads }

var _ supervisorflows.FixBeads = (*bdFixBeads)(nil)

// OpenFixBeads implements supervisorflows.FixBeads: the unfinished beads
// carrying the renovate-fix label.
func (b *bdFixBeads) OpenFixBeads(_ context.Context, repoRoot string) ([]supervisorflows.FixBead, error) {
	cli, _, err := b.client(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("fix beads: %w", err)
	}
	records, err := cli.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("fix beads: %w", err)
	}
	out := []supervisorflows.FixBead{}
	for _, r := range records {
		if slices.Contains(r.Labels, renovateFixLabel) {
			out = append(out, supervisorflows.FixBead{ID: r.ID, Title: r.Title, Description: r.Description})
		}
	}
	return out, nil
}

// FileFixBead implements supervisorflows.FixBeads. Every value rides in one
// "--flag=value" word, so a title or description that starts with a hyphen is
// still only a value. The created bead's id is read from bd's JSON reply.
func (b *bdFixBeads) FileFixBead(_ context.Context, repoRoot string, spec supervisorflows.FixBeadSpec) (string, error) {
	if strings.TrimSpace(spec.Title) == "" {
		return "", errors.New("fix beads: a fix bead needs a title")
	}
	_, dir, err := b.client(repoRoot)
	if err != nil {
		return "", fmt.Errorf("fix beads: %w", err)
	}
	argv := []string{beads.Bin, "create", "--json", "--title=" + spec.Title}
	if spec.Description != "" {
		argv = append(argv, "--description="+spec.Description)
	}
	if spec.Type != "" {
		argv = append(argv, "--type="+spec.Type)
	}
	argv = append(argv, "--priority="+strconv.Itoa(spec.Priority))
	if len(spec.Labels) > 0 {
		argv = append(argv, "--labels="+strings.Join(spec.Labels, ","))
	}
	runner := b.Runner
	if runner == nil {
		runner = process.Default
	}
	res, err := runner.Run(argv, process.Options{Cwd: dir})
	if err != nil {
		var failed *process.CommandFailed
		if errors.As(err, &failed) {
			return "", errs.Beadsf("fix beads: %s", failed.Result.Describe())
		}
		return "", fmt.Errorf("fix beads: bd create: %w", err)
	}
	return createdBeadID(res.Stdout)
}

// createdBeadID reads the id out of `bd create --json`'s stdout: a JSON
// object, or a one-element array of one, whose "id" has the bead-id shape.
func createdBeadID(stdout string) (string, error) {
	raw := strings.TrimSpace(stdout)
	if raw == "" {
		return "", errors.New("fix beads: bd create printed nothing")
	}
	var obj struct {
		ID string `json:"id"`
	}
	switch raw[0] {
	case '[':
		var list []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &list); err != nil || len(list) != 1 {
			return "", errors.New("fix beads: bd create printed an unreadable reply")
		}
		raw = string(list[0])
	}
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return "", errors.New("fix beads: bd create printed an unreadable reply")
	}
	if !beads.ValidID(obj.ID) {
		return "", errors.New("fix beads: bd create reported no valid bead id")
	}
	return obj.ID, nil
}
