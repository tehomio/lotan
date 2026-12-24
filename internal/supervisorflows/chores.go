package supervisorflows

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// ChoresFlowName is the registry name of the overdue-chore flow.
const ChoresFlowName = "chores"

// WakeChoreOverdue is the kind of the wake an overdue human chore raises. It
// is sev2 (the digest, never "needs you") and names the chore bead as its
// target and cause, so the escalation closes when the bead closes.
const WakeChoreOverdue = "chore-overdue"

// ChoreLabel marks a bead as a chore only a person can do. `lotan supervisor
// bead create --type chore --due <date>` stamps it with metadata.due_at.
const ChoreLabel = "human-chore"

// ChoresInterval is the flow's cadence.
const ChoresInterval = time.Hour

// ChoreBead is one open human chore as the flow reads it.
type ChoreBead struct {
	ID    string
	Title string
	// DueAt is metadata.due_at: an RFC 3339 time, or a bare YYYY-MM-DD date
	// (due at the end of that UTC day). "" or an unreadable value means no
	// due date, so the chore is never overdue.
	DueAt string
}

// ChoreBeads is the bead capability ChoresFlow needs, and nothing else.
type ChoreBeads interface {
	// OpenChores lists the unfinished beads carrying ChoreLabel in the
	// repository at repo, with their due dates.
	OpenChores(ctx context.Context, repo string) ([]ChoreBead, error)
}

// ChoresFlow turns a chore only a person can do into a bead with a due date
// instead of an escalation: the bead waits quietly, and once it is overdue
// the flow raises one chore-overdue wake. It raises that wake at most once per
// chore, ever (a reset counter records it before the wake is emitted), so a
// chore the person ignores comes back once, not every tick.
type ChoresFlow struct {
	// Beads lists the chores; nil makes the flow a no-op.
	Beads ChoreBeads
	// Repos names the repositories to scan; nil scans Env.RepoRoot.
	Repos func(ctx context.Context) ([]string, error)

	mu sync.Mutex
	// sent backs up Env.Counters when it is nil, for this process only.
	sent map[string]bool
}

var _ Flow = (*ChoresFlow)(nil)

// Name implements Flow.
func (*ChoresFlow) Name() string { return ChoresFlowName }

// Enabled implements Flow. The flow costs one bead listing an hour and
// is a no-op without chores, so it has no switch.
func (*ChoresFlow) Enabled(config.Supervisor) bool { return true }

// Interval implements Flow.
func (*ChoresFlow) Interval(config.Supervisor) time.Duration { return ChoresInterval }

// Tick implements Flow.
func (c *ChoresFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	if c.Beads == nil {
		return nil, nil
	}
	now := env.Now
	if now.IsZero() {
		now = time.Now()
	}
	repos, err := c.repos(ctx, env)
	if err != nil {
		return nil, err
	}
	var (
		wakes []WakeException
		errs  []error
	)
	for _, repo := range repos {
		open, err := c.Beads.OpenChores(ctx, repo)
		if err != nil {
			logf(env, "chores: listing chores in %s: %v", repo, err)
			errs = append(errs, fmt.Errorf("chores in %s: %w", repo, err))
			continue
		}
		for _, ch := range open {
			due, ok := choreDue(ch.DueAt)
			if !ok || now.Before(due) || !c.claim(env, repo, ch.ID) {
				continue
			}
			wakes = append(wakes, WakeException{
				Kind:     WakeChoreOverdue,
				Severity: WakeEscalate,
				Repo:     repo,
				Target:   ch.ID,
				Summary:  fmt.Sprintf("Chore %s is overdue (due %s): %s", ch.ID, due.UTC().Format("2006-01-02"), Scrub(ch.Title, 160)),
				Facts: map[string]any{
					FactBead:  ch.ID,
					FactCause: "bead:" + ch.ID,
					"due_at":  ch.DueAt,
					"title":   Scrub(ch.Title, 160),
				},
				DedupKey: strings.Join([]string{ChoresFlowName, WakeChoreOverdue, repo, ch.ID}, "|"),
			})
		}
	}
	if len(wakes) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return wakes, nil
}

func (c *ChoresFlow) repos(ctx context.Context, env Env) ([]string, error) {
	if c.Repos == nil {
		if env.RepoRoot == "" {
			return nil, nil
		}
		return []string{env.RepoRoot}, nil
	}
	repos, err := c.Repos(ctx)
	if err != nil {
		return nil, fmt.Errorf("chores: resolving repositories: %w", err)
	}
	repos = slices.Clone(repos)
	slices.Sort(repos)
	return slices.Compact(repos), nil
}

// claim records that the chore's one overdue wake is being raised and reports
// whether this call may raise it. It counts before the wake goes out, so a
// store that fails reads as spent: a chore never wakes twice.
func (c *ChoresFlow) claim(env Env, repo, bead string) bool {
	key := "chore-overdue:" + repo + ":" + bead
	if env.Counters != nil {
		if env.Counters.Get(key) > 0 {
			return false
		}
		if _, err := env.Counters.Add(key, 1); err != nil {
			logf(env, "chores: recording %s: %v", key, err)
			return false
		}
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sent[key] {
		return false
	}
	if c.sent == nil {
		c.sent = map[string]bool{}
	}
	c.sent[key] = true
	return true
}

// choreDue reads a due date: RFC 3339, or YYYY-MM-DD meaning the end of that
// UTC day.
func choreDue(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	if d, err := time.Parse(time.DateOnly, s); err == nil {
		return d.AddDate(0, 0, 1), true
	}
	return time.Time{}, false
}
