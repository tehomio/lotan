// The production ACP session behind an agy worker pane: a thin
// worker.ACPSession adapter over internal/agyacp.Client.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"context"
	"errors"
	"sync"

	"github.com/tehomio/lotan/internal/agyacp"
	"github.com/tehomio/lotan/internal/worker"
)

// newWorkerACPSession is the worker subcommand's worker.ACPSessionFactory.
// The client receives the launch argv, env, and model as given so the agy
// child runs in the exact environment the wrapper built for the agent.
var newWorkerACPSession worker.ACPSessionFactory = func(_ context.Context, launch worker.ACPLaunch) (worker.ACPSession, error) {
	if len(launch.Argv) == 0 {
		return nil, errors.New("acp launch has an empty argv")
	}
	c := agyacp.New(agyacp.Config{
		Argv:          launch.Argv,
		Env:           launch.Env,
		Model:         launch.Model,
		ClientName:    "lotan-worker",
		ClientVersion: "1",
		ProcessGroup:  true,
	})
	s := &agyWorkerSession{client: c, events: make(chan worker.ACPEvent, 64), done: make(chan struct{})}
	go s.pump()
	return s, nil
}

// agyWorkerSession adapts an *agyacp.Client to worker.ACPSession.
type agyWorkerSession struct {
	client *agyacp.Client
	events chan worker.ACPEvent
	done   chan struct{}
	once   sync.Once
}

var _ worker.ACPSession = (*agyWorkerSession)(nil)

// pump converts client events until the client closes its channel (on
// Close) or the session is closed, then closes Events().
func (s *agyWorkerSession) pump() {
	defer close(s.events)
	for ev := range s.client.Events() {
		select {
		case s.events <- workerACPEvent(ev):
		case <-s.done:
			return
		}
	}
}

// workerACPEvent maps an agyacp.Event onto the worker's event shape; both
// use the same kind strings.
func workerACPEvent(ev agyacp.Event) worker.ACPEvent {
	return worker.ACPEvent{
		Kind:              worker.ACPEventKind(ev.Kind),
		Timestamp:         ev.Timestamp,
		Text:              ev.Text,
		ToolName:          ev.ToolName,
		SubagentID:        ev.SubagentID,
		SubagentStatus:    ev.SubagentStatus,
		ContextUsedTokens: ev.ContextUsedTokens,
		Err:               ev.Err,
		ExitCode:          workerExitCode(ev.ExitCode),
	}
}

// workerExitCode maps an agyacp exit code onto worker.ACPSession's
// convention, where negative codes are reserved by worker.RunACP for
// termination signals received by the wrapper itself. A child killed by a
// signal (negative code) maps to 1 so RunACPWithRetry still classifies and
// retries the crash instead of treating it as a wrapper signal.
func workerExitCode(code int) int {
	if code < 0 {
		return 1
	}
	return code
}

func (s *agyWorkerSession) Start(ctx context.Context) error { return s.client.Start(ctx) }

func (s *agyWorkerSession) Prompt(ctx context.Context, text string) error {
	return s.client.Prompt(ctx, text)
}

func (s *agyWorkerSession) Steer(ctx context.Context, text string) error {
	return s.client.Steer(ctx, text)
}

func (s *agyWorkerSession) Abort(ctx context.Context) error { return s.client.Abort(ctx) }

// Close stops the client (gracefully until ctx ends, then by killing the
// child's process group) and retires the event pump.
func (s *agyWorkerSession) Close(ctx context.Context) error {
	err := s.client.Close(ctx)
	s.once.Do(func() { close(s.done) })
	return err
}

func (s *agyWorkerSession) Events() <-chan worker.ACPEvent { return s.events }

// PID returns 0 so RunACP stamps worker-acp.json with the wrapper's own pid,
// the process the scheduler checks for liveness and signals.
func (s *agyWorkerSession) PID() int { return 0 }

func (s *agyWorkerSession) ExitCode() int { return workerExitCode(s.client.ExitCode()) }
