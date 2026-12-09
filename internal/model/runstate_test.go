package model

import (
	"testing"
)

// Every case in this file constructs the RunState directly and asserts a derived
// property on it; the fold's own tests prove how the state gets there.

// liveRun is the shape a fresh spawn folds to: claimed, spawned
// into a pane, with a wrapper that has spoken. It is what Briefable requires,
// so every briefing case starts from it.
func liveRun(spawnFingerprint string) RunState {
	state := NewRunState("tevel-a1")
	state.Lifecycle = LifecycleRunning
	state.PaneID = strp("terminal_11")
	state.TabID = int64p(5)
	state.WorkerStarted = true
	state.SpawnFingerprint = spawnFingerprint
	return state
}

// -- lifecycle views ----------------------------------------------------------

// -- questions ----------------------------------------------------------------

// TestPendingQuestionsAndNeedsInput: a question makes the run need input until
// it is answered.
func TestPendingQuestionsAndNeedsInput(t *testing.T) {
	none := RunState{}
	if none.NeedsInput() {
		t.Error("a run with no questions needs no input")
	}
	if got := none.PendingQuestions(); got == nil || len(got) != 0 {
		t.Errorf("PendingQuestions() = %#v, want a NON-NIL empty slice so callers may range without a nil check", got)
	}

	state := RunState{Questions: []Question{
		{ID: "q1", Text: "which env?"},
		{ID: "q2", Text: "answered", Answer: strp("dev")},
		{ID: "q3", Text: "answered with nothing", Answer: strp("")},
		{ID: "q4", Text: "also open"},
	}}
	if !state.NeedsInput() {
		t.Error("an open question must make the run need input")
	}
	pending := state.PendingQuestions()
	if len(pending) != 2 || pending[0].ID != "q1" || pending[1].ID != "q4" {
		t.Fatalf("PendingQuestions() = %#v, want q1 and q4 IN ASKED ORDER — q3 is answered "+
			"with the empty string, which is an answer", pending)
	}

	answered := RunState{Questions: []Question{{ID: "q1", Answer: strp("dev")}}}
	if answered.NeedsInput() {
		t.Error("a run whose only question is answered needs no input")
	}
}

// -- ownership ----------------------------------------------------------------

// TestAttributedAndOwnedBy: a claim with a domain attributes the run; one with
// none is owned by nobody; ownership matching is case-insensitive both ways; an
// empty domain hands ownership back.
func TestAttributedAndOwnedBy(t *testing.T) {
	attributed := RunState{Domain: "infra"}
	if !attributed.Attributed() {
		t.Error("a claim with a domain attributes the run")
	}

	unattributed := RunState{Domain: ""}
	if unattributed.Attributed() {
		t.Error("an empty domain is not an attribution")
	}
	if unattributed.OwnedBy("infra") || unattributed.OwnedBy("rust") {
		t.Error("AN UNATTRIBUTED RUN IS OWNED BY NOBODY, not by whoever is asking — " +
			"guessing is the bug this field exists to fix")
	}

	if !unattributed.OwnedBy("") || !attributed.OwnedBy("") {
		t.Error("an empty domain is an UN-SCOPED scheduler and owns everything, " +
			"whether the run is attributed or not")
	}

	if !(RunState{Domain: "Infra"}).OwnedBy("INFRA") {
		t.Error("ownership matching is case-insensitive on BOTH sides")
	}
	if (RunState{Domain: "infra"}).OwnedBy("rust") {
		t.Error("a non-empty domain requires an exact match")
	}
}

// TestAttributedAndOwnedByTrimWithTrimSpace pins the trim Attributed and
// OwnedBy apply: strings.TrimSpace, i.e. unicode.IsSpace. U+00A0 (NBSP) and
// U+0085 (NEL) are whitespace to it; U+001C-U+001F (FS/GS/RS/US) are not, so a
// domain made only of them is a real (if odd) owner and is KEPT.
func TestAttributedAndOwnedByTrimWithTrimSpace(t *testing.T) {
	for _, tc := range []struct {
		name           string
		domain         string
		wantAttributed bool
		why            string
	}{
		{name: "NBSP only", domain: "\u00a0", wantAttributed: false},
		{name: "NEL only", domain: "\u0085", wantAttributed: false},
		{name: "NBSP and NEL", domain: "\u00a0\u0085", wantAttributed: false},
		{
			name: "separators only", domain: "\x1c\x1c", wantAttributed: true,
			why: "U+001C is not unicode.IsSpace, so it is not trimmed and the run has an owner",
		},
		{name: "separator wrapped", domain: "\x1crust\x1c", wantAttributed: true},
		{name: "spaces only", domain: "   ", wantAttributed: false},
		{name: "empty", domain: "", wantAttributed: false},
		{name: "plain", domain: "rust", wantAttributed: true},
	} {
		t.Run("attributed/"+tc.name, func(t *testing.T) {
			if got := (RunState{Domain: tc.domain}).Attributed(); got != tc.wantAttributed {
				t.Fatalf("RunState{Domain: %q}.Attributed() = %t, want %t%s",
					tc.domain, got, tc.wantAttributed, modelWhy(tc.why))
			}
		})
	}

	for _, tc := range []struct {
		name    string
		domain  string
		wanted  string
		wantOwn bool
		why     string
	}{
		{name: "padded run domain matches a folded query", domain: " Rust ", wanted: "RUST", wantOwn: true},
		{name: "NBSP-wrapped run domain matches a plain query", domain: "\u00a0rust\u00a0", wanted: "rust", wantOwn: true},
		{name: "NBSP-wrapped query matches a plain run domain", domain: "rust", wanted: "\u00a0RUST\u00a0", wantOwn: true},
		{name: "an NBSP-only query owns everything", domain: "rust", wanted: "\u00a0", wantOwn: true},
		{
			name: "separator-wrapped run domain does not match a plain query", domain: "\x1crust\x1c", wanted: "rust", wantOwn: false,
			why: "U+001C-U+001F are not trimmed, so the domains differ",
		},
		{
			name: "a separators-only query is a real domain", domain: "rust", wanted: "\x1c\x1c", wantOwn: false,
			why: "it does not trim to \"\", so it is not the un-scoped scheduler",
		},
	} {
		t.Run("ownedby/"+tc.name, func(t *testing.T) {
			if got := (RunState{Domain: tc.domain}).OwnedBy(tc.wanted); got != tc.wantOwn {
				t.Fatalf("RunState{Domain: %q}.OwnedBy(%q) = %t, want %t%s",
					tc.domain, tc.wanted, got, tc.wantOwn, modelWhy(tc.why))
			}
		})
	}
}

// -- reapable / merged --------------------------------------------------------

// TestReapable: a run is reapable once its bead is closed, and a merged pull
// request alone is not enough.
func TestReapable(t *testing.T) {
	merged := NewPullRequest(1)
	merged.State = PrMerged

	closed := RunState{Lifecycle: LifecycleRunning, PR: &merged, BeadClosed: true}
	if !closed.Reapable() {
		t.Error("a run is reapable once its bead is closed — that close is the pane's own last act")
	}
	if closed.Stage() != "done" {
		t.Errorf("Stage() = %q, want \"done\"", closed.Stage())
	}

	mergedOnly := RunState{Lifecycle: LifecycleRunning, PR: &merged}
	if !mergedOnly.Merged() {
		t.Error("Merged() must be true for a merged PR")
	}
	if mergedOnly.Reapable() {
		t.Error("MERGING IS NOT FINISHING: the pane still has to close its bead")
	}

	noPane := RunState{Lifecycle: LifecycleReaped, BeadClosed: true}
	if noPane.Reapable() {
		t.Error("an already-reaped run holds no pane and is not reapable again")
	}

	if (RunState{Lifecycle: LifecycleRunning}).Merged() {
		t.Error("a run with no PR is not merged — Merged() must nil-check before dereferencing")
	}
}

// -- briefing -----------------------------------------------------------------

// TestBriefing covers when a pane needs a briefing. The fold facts behind them
// (which event writes which stamp) belong to the fold's tests.
func TestBriefing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		state   RunState
		current string
		want    bool
		why     string
	}{
		{
			name:  "a pane older than the running scheduler needs briefing",
			state: liveRun("old-hash"), current: "new-hash", want: true,
		},
		{
			name:  "a pane this scheduler spawned is already current",
			state: liveRun("same-hash"), current: "same-hash", want: false,
		},
		{
			name:  "a pane is briefed once per scheduler version not once per tick",
			state: briefedAt(liveRun("old-hash"), "new-hash"), current: "new-hash", want: false,
			why: "one notice per pane per version",
		},
		{
			name:  "a pane is briefed once per scheduler version not once per tick (second half)",
			state: briefedAt(liveRun("old-hash"), "new-hash"), current: "newer-hash", want: true,
			why: "the next update is a new fact and gets its own notice",
		},
		{
			name:  "a pane whose wrapper never spoke is never typed into",
			state: withoutWorker(liveRun("")), current: "new-hash", want: false,
			why: "an adopted pane may be a bare shell, where a line plus Enter is a command " +
				"nobody typed — silence from the wrapper is a HARD VETO",
		},
		{
			name:  "an adopted pane inherits no version and reads as stale",
			state: liveRun(""), current: "new-hash", want: true,
			why: "AN UNKNOWN SPAWN STAMP COUNTS AS STALE, deliberately: a pane whose spawner's " +
				"source is unknowable has by definition not been told",
		},
		{
			name:  "a scheduler with no fingerprint briefs nothing",
			state: liveRun("old-hash"), current: "", want: false,
			why: "nothing to compare against; never guess and type into a live pane",
		},
		{
			name:  "a hand pushed brief does not satisfy the automatic notice",
			state: liveRun("old-hash"), current: "new-hash", want: true,
			why: "`brief` records no fingerprint on purpose, so BriefedFingerprint is still " +
				"empty and the notice is still owed",
		},
		{
			name:  "a finished run is never briefed",
			state: reaped(liveRun("old-hash")), current: "new-hash", want: false,
			why: "Briefable requires an ACTIVE lifecycle",
		},
		{
			name:  "a revived pane is current again",
			state: liveRun("new-hash"), current: "new-hash", want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.state.NeedsBriefing(tc.current); got != tc.want {
				t.Fatalf("NeedsBriefing(%q) = %t, want %t%s", tc.current, got, tc.want, modelWhy(tc.why))
			}
		})
	}
}

func briefedAt(state RunState, fingerprint string) RunState {
	state.BriefedFingerprint = fingerprint
	return state
}

func withoutWorker(state RunState) RunState {
	state.WorkerStarted = false
	return state
}

func reaped(state RunState) RunState {
	state.Lifecycle = LifecycleReaped
	return state
}

// TestBriefable pins each of the three conditions independently, including the
// empty-string pane id, which Briefable rejects.
func TestBriefable(t *testing.T) {
	base := liveRun("old-hash")
	if !base.Briefable() {
		t.Fatal("a live, spawned pane whose wrapper has spoken must be briefable")
	}

	for _, tc := range []struct {
		name  string
		state RunState
		why   string
	}{
		{name: "queued", state: func() RunState { s := base; s.Lifecycle = LifecycleQueued; return s }()},
		{name: "reaped", state: reaped(base)},
		{name: "no pane", state: func() RunState { s := base; s.PaneID = nil; return s }()},
		{
			name:  "empty pane id",
			state: func() RunState { s := base; s.PaneID = strp(""); return s }(),
			why:   "Briefable tests the pane id for NON-EMPTINESS, so \"\" is as good as absent",
		},
		{name: "wrapper never spoke", state: withoutWorker(base)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.state.Briefable() {
				t.Fatalf("Briefable() = true, want false%s", modelWhy(tc.why))
			}
		})
	}
}

// TestNeedsPromptBriefingIsIndependentOfTheSourceStamp is the reason the two
// methods are two methods rather than one parameterised one: a workflow document
// edited in another terminal moves the prompt stamp and not the source, and
// sharing one stamp would let either notice silence the other.
func TestNeedsPromptBriefingIsIndependentOfTheSourceStamp(t *testing.T) {
	state := liveRun("current-source")
	state.SpawnPromptFingerprint = "old-prompt"
	state.BriefedFingerprint = "current-source"

	if state.NeedsBriefing("current-source") {
		t.Error("the source notice is settled")
	}
	if !state.NeedsPromptBriefing("new-prompt") {
		t.Error("A SETTLED SOURCE NOTICE MUST NOT SILENCE A PROMPT NOTICE — that is the " +
			"whole reason there are two stamps")
	}

	// And the reverse.
	other := liveRun("old-source")
	other.SpawnPromptFingerprint = "current-prompt"
	other.BriefedPromptFingerprint = "current-prompt"
	if other.NeedsPromptBriefing("current-prompt") {
		t.Error("the prompt notice is settled")
	}
	if !other.NeedsBriefing("new-source") {
		t.Error("a settled prompt notice must not silence a source notice")
	}

	// The same three conditions apply on this side too.
	if state.NeedsPromptBriefing("") {
		t.Error("an empty prompt fingerprint briefs nothing")
	}
	if withoutWorker(state).NeedsPromptBriefing("new-prompt") {
		t.Error("Briefable vetoes the prompt notice exactly as it vetoes the source notice")
	}
	empty := liveRun("current-source")
	if !empty.NeedsPromptBriefing("new-prompt") {
		t.Error("AN UNKNOWN (EMPTY) PROMPT STAMP READS AS STALE, deliberately: every pane " +
			"already running when the field was introduced was spawned without one")
	}
}

// -- worker exit --------------------------------------------------------------

// TestWorkerExited: WorkerExited is false until the worker reports finishing or
// failing.
func TestWorkerExited(t *testing.T) {
	if (RunState{Lifecycle: LifecycleRunning}).WorkerExited() {
		t.Error("no exit code and no failure is silence, not an exit")
	}
	if !(RunState{ExitCode: int64p(0)}).WorkerExited() {
		t.Error("EXIT CODE 0 IS A REPORT: this is ExitCode != nil, so a POINTER TO 0 " +
			"counts. The row a naive `ExitCode != 0` fails.")
	}
	if !(RunState{ExitCode: int64p(1)}).WorkerExited() {
		t.Error("a nonzero exit code is an exit")
	}
	if !(RunState{Failure: "command not found"}).WorkerExited() {
		t.Error("a failure with no exit code is an exit too — worker.failed sets only this")
	}
}

// -- stage --------------------------------------------------------------------

// TestStage walks every rung and, separately, the precedence pairs one by one:
// exhausted outranks blocked and needs-input; blocked outranks needs-input;
// stalled is the stage word unless a report explains the silence; stalled
// outranks bead-closed, a phase and a green PR; an exhausted run does not read
// as the phase it died in.
func TestStage(t *testing.T) {
	openGreen := NewPullRequest(1)
	openGreen.CI = CiSuccess
	mergedPR := NewPullRequest(1)
	mergedPR.State = PrMerged
	closedPR := NewPullRequest(1)
	closedPR.State = PrClosed
	withQuestion := []Question{{ID: "q1", Text: "which env?"}}

	for _, tc := range []struct {
		name  string
		state RunState
		want  string
		why   string
	}{
		// Terminal lifecycles answer first, whatever else is set.
		{name: "archived", state: RunState{Lifecycle: LifecycleArchived, Exhausted: true, Stalled: true}, want: "archived"},
		{name: "reaped", state: RunState{Lifecycle: LifecycleReaped, Blocked: true}, want: "reaped"},
		{name: "released", state: RunState{Lifecycle: LifecycleReleased, Questions: withQuestion}, want: "released"},

		{name: "exhausted", state: RunState{Lifecycle: LifecycleRunning, Exhausted: true}, want: "exhausted"},
		{name: "blocked", state: RunState{Lifecycle: LifecycleRunning, Blocked: true}, want: "blocked"},
		{name: "needs-input", state: RunState{Lifecycle: LifecycleRunning, Questions: withQuestion}, want: "needs-input"},
		{name: "stalled", state: RunState{Lifecycle: LifecycleRunning, Stalled: true}, want: "stalled"},
		{name: "done", state: RunState{Lifecycle: LifecycleRunning, BeadClosed: true}, want: "done"},
		{name: "lost", state: RunState{Lifecycle: LifecycleRunning, Lost: true}, want: "lost"},
		{name: "failed", state: RunState{Lifecycle: LifecycleRunning, Failure: "boom"}, want: "failed"},
		{name: "merged", state: RunState{Lifecycle: LifecycleRunning, PR: &mergedPR}, want: "merged"},
		{name: "pr-closed", state: RunState{Lifecycle: LifecycleRunning, PR: &closedPR}, want: "pr-closed"},
		{name: "phase", state: RunState{Lifecycle: LifecycleRunning, Phase: "verifying"}, want: "verifying"},
		{
			name: "lifecycle as the last resort", state: RunState{Lifecycle: LifecycleClaimed}, want: "claimed",
			why: "the enum's VALUE, not its Go identifier",
		},

		// Precedence.
		{
			name:  "exhausted outranks blocked and needs-input",
			state: RunState{Lifecycle: LifecycleRunning, Exhausted: true, Blocked: true, Questions: withQuestion},
			want:  "exhausted",
			why: "ranked by how little resolves them alone: a question has an answer, a block " +
				"has a bead that will land, an exhausted run has neither",
		},
		{
			name:  "blocked outranks needs-input",
			state: RunState{Lifecycle: LifecycleRunning, Blocked: true, Questions: withQuestion},
			want:  "blocked",
		},
		{
			name:  "needs-input outranks stalled",
			state: RunState{Lifecycle: LifecycleRunning, Questions: withQuestion, Stalled: true},
			want:  "needs-input",
			why:   "a report with a reason attached outranks the one fact the scheduler merely INFERS",
		},
		{
			name:  "stalled outranks bead_closed, the one adjacent rung below it",
			state: RunState{Lifecycle: LifecycleRunning, Stalled: true, BeadClosed: true},
			want:  "stalled",
		},
		{
			name:  "stalled outranks a green PR and a reported phase",
			state: RunState{Lifecycle: LifecycleRunning, Stalled: true, Phase: "verifying", PR: &openGreen},
			want:  "stalled",
			why:   "a stalled pane reading as pr-success is the lie this whole fact exists to stop",
		},
		{
			name:  "an exhausted run does not read as the phase it died in",
			state: RunState{Lifecycle: LifecycleRunning, Exhausted: true, Phase: "verifying"},
			want:  "exhausted",
			why: "the 3rr bug: the last reported phase was whatever it was doing when the " +
				"bound ran out, and the board showed that as if it were progress",
		},
		{
			name:  "done outranks lost, failed and a PR",
			state: RunState{Lifecycle: LifecycleRunning, BeadClosed: true, Lost: true, Failure: "boom", PR: &openGreen},
			want:  "done",
		},
		{
			name:  "lost outranks failed and a PR",
			state: RunState{Lifecycle: LifecycleRunning, Lost: true, Failure: "boom", PR: &openGreen},
			want:  "lost",
		},
		{
			name:  "failed outranks a PR",
			state: RunState{Lifecycle: LifecycleRunning, Failure: "boom", PR: &openGreen},
			want:  "failed",
		},
		{
			name:  "a PR outranks the reported phase",
			state: RunState{Lifecycle: LifecycleRunning, PR: &openGreen, Phase: "verifying"},
			want:  "pr-success",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.state.Stage(); got != tc.want {
				t.Fatalf("Stage() = %q, want %q%s", got, tc.want, modelWhy(tc.why))
			}
		})
	}
}

// -- per-domain reads ---------------------------------------------------------

// TestCompactedFor pins the fallback, which is the point of the method.
func TestCompactedFor(t *testing.T) {
	state := RunState{
		CompactedAt:  "2026-07-28T12:00:00Z",
		CompactNonce: "nonce-scalar",
		Compactions: []Compaction{
			{Domain: "rust", At: "2026-07-28T13:00:00Z", Nonce: "nonce-rust"},
			{Domain: "infra", At: "2026-07-28T14:00:00Z", Nonce: "nonce-infra"},
		},
	}

	if got := state.CompactedFor(""); got != (Compaction{At: "2026-07-28T12:00:00Z", Nonce: "nonce-scalar"}) {
		t.Errorf("CompactedFor(\"\") = %#v, want THE SCALARS — they keep folding on every "+
			"scheduler.compacted regardless of domain, so they are the one read guaranteed "+
			"to agree with a pre-domain journal", got)
	}
	if got := state.CompactedFor("rust"); got.Nonce != "nonce-rust" || got.At != "2026-07-28T13:00:00Z" {
		t.Errorf("CompactedFor(\"rust\") = %#v, want the slice entry", got)
	}
	if got := state.CompactedFor("agentic"); got != (Compaction{Domain: "agentic"}) {
		t.Errorf("CompactedFor(\"agentic\") = %#v, want an EMPTY compaction naming the domain — "+
			"a domain with no entry reads as never having been reset, and must NOT fall "+
			"back to another domain's reset or to the scalars", got)
	}
}

// TestPromptsSeenFor pins the same fallback for the prompt fingerprint.
func TestPromptsSeenFor(t *testing.T) {
	state := RunState{
		PromptsSupervisor: "scalar-hash",
		PromptsSeen: []PromptsSeen{
			{Domain: "rust", Supervisor: "rust-hash"},
		},
	}

	if got := state.PromptsSeenFor(""); got != (PromptsSeen{Supervisor: "scalar-hash"}) {
		t.Errorf("PromptsSeenFor(\"\") = %#v, want the SCALAR", got)
	}
	if got := state.PromptsSeenFor("rust"); got != (PromptsSeen{Domain: "rust", Supervisor: "rust-hash"}) {
		t.Errorf("PromptsSeenFor(\"rust\") = %#v, want the slice entry", got)
	}
	if got := state.PromptsSeenFor("agentic"); got != (PromptsSeen{Domain: "agentic"}) {
		t.Errorf("PromptsSeenFor(\"agentic\") = %#v, want an EMPTY reading naming the domain", got)
	}
	// An empty scalar with a populated slice must still answer "" from the
	// scalar rather than reaching for the only entry there is.
	if got := (RunState{PromptsSeen: []PromptsSeen{{Domain: "rust", Supervisor: "rust-hash"}}}).PromptsSeenFor(""); got.Supervisor != "" {
		t.Errorf("PromptsSeenFor(\"\") = %#v, want an empty supervisor: domain \"\" is answered "+
			"from the scalar even when the scalar is empty", got)
	}
}
