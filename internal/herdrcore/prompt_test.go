package herdrcore

import (
	"reflect"
	"testing"
)

func TestLaunchPromptLabelsTerminalOutsideFleet(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	c.WithSpace("sp-1")
	addr, err := c.LaunchPrompt("sup-1", "decide", "prompt: decide", []string{"pi", "@p"}, "/repo")
	if err != nil {
		t.Fatalf("LaunchPrompt: %v", err)
	}
	got := terminal(t, f, addr)
	want := map[string]string{
		LabelPromptSupervisor: "sup-1", LabelPromptKey: "decide", LabelTask: "prompt: decide",
		LabelSpace: "sp-1", LabelTab: got.Labels[LabelTab],
	}
	if !reflect.DeepEqual(got.Labels, want) || got.Labels[LabelTab] == "" {
		t.Errorf("labels = %v, want %v", got.Labels, want)
	}
	if !got.NoParent || !got.Notify || got.Cwd != "/repo" {
		t.Errorf("terminal = %+v, want no-parent, notify on, in /repo", got)
	}
	if snap := snapshot(t, c); len(snap.Panes) != 0 {
		t.Errorf("Snapshot lists prompt terminal as a pane: %+v", snap.Panes)
	}

	for what, fn := range map[string]func() error{
		"newline key": func() error { _, err := c.LaunchPrompt("sup-1", "a\nb", "n", []string{"x"}, ""); return err },
		"empty argv":  func() error { _, err := c.LaunchPrompt("sup-1", "k", "n", nil, ""); return err },
	} {
		before := len(callsOf(f, "hc", "run"))
		assertHerdrCore(t, what, fn())
		if after := len(callsOf(f, "hc", "run")); after != before {
			t.Errorf("%s: hc run was called", what)
		}
	}
}

func TestPromptTerminalsListsLiveAndFinishedAndPrefersLive(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	a, _ := c.LaunchPrompt("sup-1", "one", "n", []string{"x"}, "")
	b, _ := c.LaunchPrompt("sup-1", "two", "n", []string{"x"}, "")
	other, _ := c.LaunchPrompt("sup-2", "three", "n", []string{"x"}, "")
	f.AddTerminal("", map[string]string{LabelPromptSupervisor: "sup-1"}) // no key: skipped
	f.Finish(b)
	got, err := c.PromptTerminals("sup-1")
	if err != nil || !reflect.DeepEqual(got, map[string]string{"one": a, "two": b}) {
		t.Fatalf("PromptTerminals = %v, %v; want one=%s two=%s", got, err, a, b)
	}

	// A finished duplicate loses to the live one; of two finished the first wins.
	dup, _ := c.LaunchPrompt("sup-1", "two", "n", []string{"x"}, "")
	if got, _ := c.PromptTerminals("sup-1"); got["two"] != dup {
		t.Errorf("two = %q, want live %s", got["two"], dup)
	}
	f.Finish(dup)
	if got, _ := c.PromptTerminals("sup-1"); got["two"] != b {
		t.Errorf("two = %q, want first finished %s", got["two"], b)
	}

	if err := c.ClosePrompt(a); err != nil {
		t.Fatalf("ClosePrompt live: %v", err)
	}
	for _, addr := range []string{b, dup} {
		if err := c.ClosePrompt(addr); err != nil {
			t.Fatalf("ClosePrompt finished: %v", err)
		}
	}
	if got, err := c.PromptTerminals("sup-1"); err != nil || len(got) != 0 {
		t.Errorf("PromptTerminals after close = %v, %v; want empty", got, err)
	}
	if hasTerminal(f, a) || hasTerminal(f, b) || !hasTerminal(f, other) {
		t.Errorf("close removed wrong terminals")
	}
}

func TestClosePromptRefusesNonPromptAndToleratesMissing(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	_, worker := spawn(t, c, "fleet:alpha", "tab", "bead-1")
	assertHerdrCore(t, "ClosePrompt of worker", c.ClosePrompt(worker))
	if live, err := c.PromptLive(worker); err != nil || !live {
		t.Errorf("worker live = %v, %v; want still alive", live, err)
	}
	if err := c.ClosePrompt("t999"); err != nil {
		t.Errorf("ClosePrompt of missing = %v, want nil", err)
	}
	if live, err := c.PromptLive("t999"); err != nil || live {
		t.Errorf("PromptLive missing = %v, %v; want false, nil", live, err)
	}
}
