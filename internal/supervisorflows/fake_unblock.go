package supervisorflows

import (
	"context"
	"slices"
	"sync"
)

// FakeRelay is a scripted ActionRelay that records every action as
// "clear <client> <run>", "drain <client> <bead>" or "kill <client> <run>
// <pane>". Err, when set for an action name (clear, drain, kill), is
// returned by it after recording.
type FakeRelay struct {
	mu    sync.Mutex
	Err   map[string]error
	calls []string
}

func (f *FakeRelay) do(action, call string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	return f.Err[action]
}

// Calls returns the recorded actions in order.
func (f *FakeRelay) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// ClearExhausted implements ActionRelay.
func (f *FakeRelay) ClearExhausted(_ context.Context, client, run, _ string) error {
	return f.do("clear", "clear "+client+" "+run)
}

// DrainAdd implements ActionRelay.
func (f *FakeRelay) DrainAdd(_ context.Context, client, bead, _ string) error {
	return f.do("drain", "drain "+client+" "+bead)
}

// KillPane implements ActionRelay.
func (f *FakeRelay) KillPane(_ context.Context, client, run, pane, _ string) error {
	return f.do("kill", "kill "+client+" "+run+" "+pane)
}

var _ ActionRelay = (*FakeRelay)(nil)

// FakeUnblockSource scripts UnblockSource and records "reset <client> <branch>".
type FakeUnblockSource struct {
	List   []UnblockClient
	Err    error
	Resets []string
}

// Clients implements UnblockSource.
func (f *FakeUnblockSource) Clients(context.Context) ([]UnblockClient, error) {
	return slices.Clone(f.List), f.Err
}

// ResetBranch implements UnblockSource.
func (f *FakeUnblockSource) ResetBranch(_ context.Context, c UnblockClient, branch, _ string) error {
	f.Resets = append(f.Resets, "reset "+c.ClientID+" "+branch)
	return nil
}

var _ UnblockSource = (*FakeUnblockSource)(nil)
