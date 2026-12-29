// The production ACP session behind an agy worker pane: a thin
// worker.ACPSession adapter over supervisorrun.AgyACPDriver, the repository's
// one ACP JSON-RPC client. It stands in until that client moves to
// internal/agyacp (lotan-6e8w6.20), which will replace the driver here
// without touching worker.RunACP.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"context"
	"errors"
	"sync"

	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/worker"
)

// newWorkerACPSession is the worker subcommand's worker.ACPSessionFactory.
// The driver gets the launch argv and model as given and PassEnv, so the
// agy child runs in exactly the environment the wrapper built for the agent
// (no credential stripping, no supervisor runtime variables).
var newWorkerACPSession worker.ACPSessionFactory = func(_ context.Context, launch worker.ACPLaunch) (worker.ACPSession, error) {
	if len(launch.Argv) == 0 {
		return nil, errors.New("acp launch has an empty argv")
	}
	d := supervisorrun.NewAgyACPDriver(supervisorrun.AgyACPConfig{
		Command: launch.Argv,
		Model:   launch.Model,
		PassEnv: true,
	})
	s := &agyWorkerSession{driver: d, env: launch.Env, events: make(chan worker.ACPEvent, 64), done: make(chan struct{})}
	go s.pump()
	return s, nil
}

// agyWorkerSession adapts an AgyACPDriver to worker.ACPSession.
type agyWorkerSession struct {
	driver *supervisorrun.AgyACPDriver
	env    []string
	events chan worker.ACPEvent
	done   chan struct{}
	once   sync.Once
}

var _ worker.ACPSession = (*agyWorkerSession)(nil)

// pump converts driver events until the driver closes its channel (on
// Close) or the session is closed, then closes Events().
func (s *agyWorkerSession) pump() {
	defer close(s.events)
	for ev := range s.driver.Events() {
		select {
		case s.events <- workerACPEvent(ev):
		case <-s.done:
			return
		}
	}
}

// workerACPEvent maps a driver event onto the worker's event shape; both
// use the same kind strings.
func workerACPEvent(ev supervisorrun.DriverEvent) worker.ACPEvent {
	out := worker.ACPEvent{
		Kind:       worker.ACPEventKind(ev.Kind),
		Timestamp:  ev.Timestamp,
		Text:       ev.Text,
		ToolName:   ev.ToolName,
		SubagentID: ev.SubagentID,
		Err:        ev.Err,
	}
	if ev.SubagentInfo != nil {
		out.SubagentStatus = ev.SubagentInfo.Status
	}
	if ev.Context != nil {
		out.ContextUsedTokens = ev.Context.EstimatedTokens
	}
	return out
}

func (s *agyWorkerSession) Start(ctx context.Context) error { return s.driver.Start(ctx, s.env) }

func (s *agyWorkerSession) Prompt(ctx context.Context, text string) error {
	return s.driver.Prompt(ctx, text)
}

func (s *agyWorkerSession) Steer(ctx context.Context, text string) error {
	return s.driver.Steer(ctx, text)
}

func (s *agyWorkerSession) Abort(ctx context.Context) error { return s.driver.Abort(ctx) }

// Close stops the driver (gracefully until ctx ends, then by killing the
// child's process group) and retires the event pump.
func (s *agyWorkerSession) Close(ctx context.Context) error {
	err := s.driver.Close(ctx)
	s.once.Do(func() { close(s.done) })
	return err
}

func (s *agyWorkerSession) Events() <-chan worker.ACPEvent { return s.events }

// PID is 0: the driver does not expose its child's pid, so RunACP stamps
// worker-acp.json with the wrapper's own pid, the process the scheduler
// signals.
func (s *agyWorkerSession) PID() int { return 0 }

// ExitCode is 0 (unknown); RunACP then reports a crash as exit 1.
func (s *agyWorkerSession) ExitCode() int { return 0 }
