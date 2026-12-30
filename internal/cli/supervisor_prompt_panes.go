package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/worker"
)

// supervisorPromptLauncher builds the multiplexer launcher of the interactive
// prompt panes `supervisor run` opens, or nil when they are off. A package
// var so tests never reach a real multiplexer.
var supervisorPromptLauncher = func(cfg config.Config, home, supervisorID string, logf func(string, ...any)) supervisorrun.PromptLauncher {
	return buildPromptLauncher(cfg, home, supervisorID, processEnvIfNil(nil), logf)
}

// buildPromptLauncher is the prompt-pane launcher for cfg, or nil. Panes are
// off when [supervisor.runtime] interactive_prompt_enabled is false, and
// whenever the backend is not an explicit choice: it must come from
// [supervisor] multiplexer, [multiplexer] backend, or a multiplexer marker in
// env, never the bare zellij fallback, and never headless. Outside a
// repository the [multiplexer] table is the user-global one. It runs no
// multiplexer command: the client dials only when a pane is opened.
func buildPromptLauncher(cfg config.Config, home, supervisorID string, env map[string]string, logf func(string, ...any)) supervisorrun.PromptLauncher {
	if !cfg.Supervisor.Runtime.InteractivePromptEnabled {
		return nil
	}
	off := func(reason string) supervisorrun.PromptLauncher {
		if logf != nil {
			logf("interactive prompt panes off: %s", reason)
		}
		return nil
	}
	if cfg.RepoRoot == "" {
		mux, err := config.LoadMultiplexer(home)
		if err != nil {
			return off(err.Error())
		}
		cfg.Multiplexer = mux
	}
	backend, source, err := multiplexer.DetectWithSource(cfg.Supervisor.Multiplexer, cfg.Multiplexer.Backend, env)
	switch {
	case err != nil:
		return off(err.Error())
	case backend == multiplexer.BackendHeadless:
		return off("the headless backend has no panes")
	case source == multiplexer.SourceDefault:
		return off("no multiplexer configured or detected; set [multiplexer] backend or [supervisor] multiplexer")
	}
	client, err := newMultiplexer(cfg, backend, cfg.Supervisor.Session, env)
	if err != nil {
		return off(err.Error())
	}
	l, err := newMuxPromptLauncher(client, backend, supervisorID)
	if err != nil {
		return off(err.Error())
	}
	return l
}

// herdrCorePrompts is the herdr-core client's labelled prompt-terminal API
// (*herdrcore.CLI).
type herdrCorePrompts interface {
	LaunchPrompt(supervisorID, key, name string, argv []string, cwd string) (string, error)
	PromptLive(paneID string) (bool, error)
	ClosePrompt(paneID string) error
	PromptTerminals(supervisorID string) (map[string]string, error)
}

// muxPromptLauncher is the supervisorrun.PromptLauncher over a multiplexer
// client. On herdr-core a prompt is a detached labelled terminal outside the
// fleet tabs, listed by its key; elsewhere it is a pane in a tab of its own
// (a workspace on herdr), which cannot be listed by key.
type muxPromptLauncher struct {
	client       multiplexer.Client
	hc           herdrCorePrompts // set on herdr-core only
	supervisorID string
}

var _ supervisorrun.PromptLauncher = (*muxPromptLauncher)(nil)

func newMuxPromptLauncher(client multiplexer.Client, backend multiplexer.Backend, supervisorID string) (*muxPromptLauncher, error) {
	l := &muxPromptLauncher{client: client, supervisorID: supervisorID}
	if backend == multiplexer.BackendHerdrCore {
		hc, ok := client.(herdrCorePrompts)
		if !ok {
			return nil, errors.New("the herdr-core client cannot launch prompt terminals")
		}
		l.hc = hc
	}
	return l, nil
}

// Launch implements supervisorrun.PromptLauncher.
func (l *muxPromptLauncher) Launch(_ context.Context, p supervisorrun.PromptLaunch) (string, error) {
	if l.hc != nil {
		return l.hc.LaunchPrompt(l.supervisorID, p.Key, p.Name, p.Argv, p.Cwd)
	}
	var tab multiplexer.TabID
	if l.client.Layout().Grouped {
		g, err := l.client.NewGroup(p.Name, p.Cwd)
		if err != nil {
			return "", err
		}
		snap, err := l.client.Snapshot()
		if err != nil {
			return "", err
		}
		tabs := snap.TabsInGroup(g)
		if len(tabs) == 0 {
			return "", fmt.Errorf("new group %s has no tab", g)
		}
		first := tabs[0]
		for _, t := range tabs[1:] {
			if t.Position < first.Position {
				first = t
			}
		}
		tab = first.TabID
	} else {
		t, err := l.client.NewTab("", p.Name, p.Cwd)
		if err != nil {
			return "", err
		}
		tab = t
	}
	return l.client.NewPane(tab, p.Name, p.Argv, p.Cwd, true)
}

// Live implements supervisorrun.PromptLauncher: outside herdr-core a pane
// closes with its program, so a pane present in the snapshot is live.
func (l *muxPromptLauncher) Live(_ context.Context, paneID string) (bool, error) {
	if l.hc != nil {
		return l.hc.PromptLive(paneID)
	}
	snap, err := l.client.Snapshot()
	if err != nil {
		return false, err
	}
	_, ok := snap.Pane(paneID)
	return ok, nil
}

// Close implements supervisorrun.PromptLauncher; a pane already gone is
// success.
func (l *muxPromptLauncher) Close(_ context.Context, paneID string) error {
	if l.hc != nil {
		return l.hc.ClosePrompt(paneID)
	}
	snap, err := l.client.Snapshot()
	if err != nil {
		return err
	}
	if _, ok := snap.Pane(paneID); !ok {
		return nil
	}
	return l.client.ClosePane(paneID, "")
}

// List implements supervisorrun.PromptLauncher.
func (l *muxPromptLauncher) List(context.Context) (map[string]string, error) {
	if l.hc != nil {
		return l.hc.PromptTerminals(l.supervisorID)
	}
	return nil, supervisorrun.ErrPromptListUnsupported
}

// prodPendingQuestions is the supervisorrun.PendingQuestionSource over the
// supervisor's repositories: a local one's board, else its Hub client's
// state.
type prodPendingQuestions struct {
	targets targetResolver
	// hub is nil when [server] is not enabled.
	hub  *hubAPIClient
	logf func(string, ...any)
}

var _ supervisorrun.PendingQuestionSource = (*prodPendingQuestions)(nil)

// PendingQuestions implements supervisorrun.PendingQuestionSource. A
// repository that cannot be read is warned about and skipped; when none can
// be read the set is unknown and it fails.
func (s *prodPendingQuestions) PendingQuestions(ctx context.Context) ([]supervisorrun.PendingQuestion, error) {
	targets, err := s.targets.Resolve(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve repositories: %w", err)
	}
	var (
		out        []supervisorrun.PendingQuestion
		read       int
		failures   []error
		unreadable []string
	)
	for _, t := range targets {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		qs, err := s.questionsOf(ctx, t)
		if err != nil {
			label := promptRepoID(t)
			if s.logf != nil {
				s.logf("pending questions for %s unavailable: %v", label, err)
			}
			failures = append(failures, fmt.Errorf("%s: %w", label, err))
			unreadable = append(unreadable, label)
			if t.ClientID != "" && t.ClientID != label {
				unreadable = append(unreadable, t.ClientID)
			}
			continue
		}
		read++
		out = append(out, qs...)
	}
	if read == 0 && len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	if len(failures) > 0 {
		return out, &supervisorrun.PartialPendingQuestionsError{
			UnreadableRepoIDs: unreadable,
			Err:               errors.Join(failures...),
		}
	}
	return out, nil
}

func (s *prodPendingQuestions) questionsOf(ctx context.Context, t supervisorTarget) ([]supervisorrun.PendingQuestion, error) {
	repoID := promptRepoID(t)
	var out []supervisorrun.PendingQuestion
	switch {
	case t.Local:
		board, err := store.New(t.Config, nil).LoadBoard()
		if err != nil {
			return nil, err
		}
		for _, p := range board.PendingQuestions() {
			out = append(out, supervisorrun.PendingQuestion{
				RepoID: repoID, RepoName: t.RepoName, RepoRoot: t.RepoRoot, RunID: p.RunID, BeadID: board.Runs[p.RunID].BeadID, QuestionID: p.Question.ID,
				Question: p.Question.Text, AskedBy: p.Question.Actor, Options: p.Question.Options, AdminOnly: p.Question.AdminOnly,
			})
		}
	case s.hub != nil && t.ClientID != "":
		hctx, cancel := context.WithTimeout(ctx, supervisorHubQueryTimeout)
		state, err := s.hub.State(hctx, t.ClientID)
		cancel()
		if err != nil {
			return nil, err
		}
		fleet := state.GetBoard().GetFleet()
		beads := map[string]string{}
		for _, r := range append(fleet.GetInProgress(), fleet.GetAttention()...) {
			if r.GetBead() != "" {
				beads[r.GetRun()] = r.GetBead()
			}
		}
		for _, q := range fleet.GetQuestions() {
			out = append(out, supervisorrun.PendingQuestion{
				RepoID: repoID, RepoName: t.RepoName, ClientID: t.ClientID, RunID: q.GetRun(), BeadID: beads[q.GetRun()], QuestionID: q.GetQuestionId(),
				Question: q.GetQuestion(), AskedBy: q.GetAskedBy(), Options: q.GetOptions(), AdminOnly: q.GetAdminOnly(),
			})
		}
	default:
		return nil, errors.New("no hub client for a remote repository")
	}
	return out, nil
}

// prodQuestionAnswerer is the supervisorrun.QuestionAnswerer for deterministic
// mechanical worker question answers: local repositories write directly to the
// run's journal with the supervisor role, and remote Hub clients relay through
// POST /api/v1/clients/{clientId}/answers.
type prodQuestionAnswerer struct {
	targets targetResolver
	hub     *hubAPIClient
	actor   string
}

var _ supervisorrun.QuestionAnswerer = (*prodQuestionAnswerer)(nil)

// AnswerQuestion implements supervisorrun.QuestionAnswerer.
func (a *prodQuestionAnswerer) AnswerQuestion(ctx context.Context, q supervisorrun.PendingQuestion, answer string) error {
	if q.AdminOnly {
		return errors.New("admin-only question requires an admin")
	}
	runID := q.RunID
	if runID == "" {
		runID = config.SchedulerRunID
	}
	switch {
	case q.RepoRoot != "":
		if a.targets == nil {
			return errors.New("no target resolver for local repository")
		}
		targets, err := a.targets.Resolve(ctx)
		if err != nil {
			return fmt.Errorf("resolve repositories: %w", err)
		}
		for _, t := range targets {
			if t.Local && t.RepoRoot == q.RepoRoot {
				st := store.New(t.Config, nil)
				actor := a.actor
				if actor == "" {
					actor = events.RoleSupervisor
				}
				return worker.AnswerBy(st.JournalPath(runID), runID, q.QuestionID, answer, events.ActorHuman, actor, events.RoleSupervisor, nil)
			}
		}
		return fmt.Errorf("local repository %s not in scope", q.RepoRoot)
	case q.ClientID != "" && a.hub != nil:
		hctx, cancel := context.WithTimeout(ctx, supervisorHubQueryTimeout)
		defer cancel()
		return a.hub.AnswerQuestion(hctx, q.ClientID, runID, q.QuestionID, answer)
	default:
		return errors.New("no answer path for question")
	}
}

// promptRepoID is the repository part of a question's prompt key: the
// layout repository key, else the Hub client id, else a hash of the root.
func promptRepoID(t supervisorTarget) string {
	switch {
	case t.RepoKey != "":
		return t.RepoKey
	case t.ClientID != "":
		return t.ClientID
	}
	sum := sha256.Sum256([]byte(t.RepoRoot))
	return "root-" + hex.EncodeToString(sum[:])[:12]
}
