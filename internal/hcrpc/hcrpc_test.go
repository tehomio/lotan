package hcrpc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func newFake(t *testing.T) (*FakeHC, *Client) {
	t.Helper()
	// A short dir: unix socket paths are limited to ~100 bytes.
	f, err := NewFakeHC(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	return f, New(f.Path)
}

func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestSocketPath(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if got := SocketPath(env(map[string]string{EnvSocket: "/x/hc.sock"})); got != "/x/hc.sock" {
		t.Errorf("explicit socket: %s", got)
	}
	if got := SocketPath(env(map[string]string{envRuntimeDir: "/run/user/7", EnvSession: "work"})); got != "/run/user/7/herdr-core/work.sock" {
		t.Errorf("session socket: %s", got)
	}
	if got := SocketPath(env(map[string]string{envRuntimeDir: "/r"})); got != "/r/herdr-core/default.sock" {
		t.Errorf("default socket: %s", got)
	}
}

func TestCallsAndErrors(t *testing.T) {
	f, c := newFake(t)
	f.AddMachine(Machine{Name: "rohan", ID: "m2", State: "connected"})
	started, err := c.Run(ctx(t), RunParams{Cwd: "/src", Name: "shell", Labels: map[string]string{LabelFleet: "tevel"}})
	if err != nil || started.Address != "t1" || started.Cwd != "/src" || started.Labels[LabelFleet] != "tevel" {
		t.Fatalf("Run = %+v, %v", started, err)
	}
	remote, err := c.Run(ctx(t), RunParams{On: "rohan"})
	if err != nil || remote.Address != "rohan/t2" {
		t.Fatalf("Run on rohan = %+v, %v", remote, err)
	}
	if _, err := c.Run(ctx(t), RunParams{On: "gondor"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Run on unknown machine: %v, want ErrNotFound", err)
	}
	list, err := c.List(ctx(t))
	if err != nil || len(list.Terminals) != 2 || len(list.Machines) != 1 || list.Machines[0].Name != "rohan" {
		t.Fatalf("List = %+v, %v", list, err)
	}
	var he *Error
	if err := c.Remove(ctx(t), "t1"); !errors.As(err, &he) || he.Kind != "live" || errors.Is(err, ErrNotFound) {
		t.Errorf("Remove live = %v, want kind live", err)
	}
	if err := c.Kill(ctx(t), "t1"); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if err := c.Remove(ctx(t), "t1"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := c.Kill(ctx(t), "t1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Kill gone = %v, want ErrNotFound", err)
	}
}

func TestMissingSocketIsUnavailable(t *testing.T) {
	c := New(filepath.Join(t.TempDir(), "absent.sock"))
	if _, err := c.List(ctx(t)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("List = %v, want ErrUnavailable", err)
	}
	if _, err := c.Attach(ctx(t), "t1", 80, 24); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Attach = %v, want ErrUnavailable", err)
	}
}

func TestSubscribeStreamsEvents(t *testing.T) {
	f, c := newFake(t)
	events, err := c.Subscribe(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	f.AddTerminal(Terminal{Address: "t9"})
	select {
	case ev := <-events:
		if ev.Type != "created" || ev.Terminal != "t9" {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
}

func TestAttachRelaysBothWaysAndReportsExit(t *testing.T) {
	f, c := newFake(t)
	if _, err := c.Attach(ctx(t), "t5", 80, 24); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Attach unknown = %v, want ErrNotFound", err)
	}
	f.AddTerminal(Terminal{Address: "t5"})
	a, err := c.Attach(ctx(t), "t5", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Write([]byte("echo me")); err != nil {
		t.Fatal(err)
	}
	if got := <-a.Output(); string(got) != "echo me" {
		t.Fatalf("output = %q", got)
	}
	if err := a.Resize(120, 40); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { return slices.Contains(f.Resizes(), "t5 120x40") })
	f.Exit("t5", 3)
	<-a.Done()
	if e := a.Exit(); e.Reason != "exited" || e.Code != 3 {
		t.Fatalf("exit = %+v", e)
	}
}

func TestAttachCloseDetachesWithoutKilling(t *testing.T) {
	f, c := newFake(t)
	f.AddTerminal(Terminal{Address: "t5"})
	a, err := c.Attach(ctx(t), "t5", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
	if e := a.Exit(); e.Reason != "detached" {
		t.Fatalf("exit = %+v", e)
	}
	waitUntil(t, func() bool { return !f.Attached("t5") })
	if term, _ := f.Terminal("t5"); term.State != "live" {
		t.Fatalf("terminal state = %s, want live", term.State)
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 5s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestTerminalFleetAndBeadPreferLotanLabels pins the Expand dual-read: a
// terminal labelled lotan.* reports those, one labelled only shachar.*
// (a legacy fleet) still reports its fleet and bead.
func TestTerminalFleetAndBeadPreferLotanLabels(t *testing.T) {
	for _, tc := range []struct {
		labels      map[string]string
		fleet, bead string
	}{
		{map[string]string{LabelFleet: "old", LabelBead: "b-old"}, "old", "b-old"},
		{map[string]string{LotanLabelFleet: "new", LotanLabelBead: "b-new", LabelFleet: "old", LabelBead: "b-old"}, "new", "b-new"},
		{map[string]string{"task": "x"}, "", ""},
	} {
		term := Terminal{Labels: tc.labels}
		if term.Fleet() != tc.fleet || term.Bead() != tc.bead {
			t.Errorf("labels %v: fleet %q bead %q, want %q %q", tc.labels, term.Fleet(), term.Bead(), tc.fleet, tc.bead)
		}
	}
}
