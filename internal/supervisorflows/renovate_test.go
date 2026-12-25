package supervisorflows

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const renovateRoot = "/repo"

// fakeFixBeads is an in-memory bead store: filed beads are open until a test
// closes them by clearing open.
type fakeFixBeads struct {
	open  []FixBead
	filed []FixBeadSpec
}

func (f *fakeFixBeads) OpenFixBeads(context.Context, string) ([]FixBead, error) {
	return append([]FixBead(nil), f.open...), nil
}

func (f *fakeFixBeads) FileFixBead(_ context.Context, _ string, spec FixBeadSpec) (string, error) {
	f.filed = append(f.filed, spec)
	id := "fix-" + string(rune('a'+len(f.filed)-1))
	f.open = append(f.open, FixBead{ID: id, Title: spec.Title, Description: spec.Description})
	return id, nil
}

// fakeRelay records every bead admitted through DrainAdd.
type fakeRelay struct{ drained []string }

func (f *fakeRelay) ClearExhausted(context.Context, string, string, string) error { return nil }
func (f *fakeRelay) KillPane(context.Context, string, string, string, string) error {
	return nil
}
func (f *fakeRelay) DrainAdd(_ context.Context, _, beadID, _ string) error {
	f.drained = append(f.drained, beadID)
	return nil
}

func renovateConfig(autoMajors bool, maxFix int) config.Supervisor {
	cfg := config.Supervisor{}
	cfg.Renovate = config.DefaultSupervisorRenovate()
	cfg.Renovate.Enabled = true
	cfg.Renovate.AutoMergeMajors = autoMajors
	cfg.Renovate.MaxFixAttempts = maxFix
	return cfg
}

// greenMinor is a clean, passing, minor Renovate PR at sha.
func greenMinor(sha string) supervisorforge.PRSummary {
	return supervisorforge.PRSummary{
		Number: 7, HeadRef: "renovate/left-pad", HeadSHA: sha, Author: "renovate[bot]",
		Title:     "chore(deps): update dependency left-pad to 1.3.0",
		Body:      "| left-pad | `1.2.3` -> `1.3.0` | minor |\n\n- [ ] <!-- rebase-check -->",
		Labels:    []string{"dependencies"},
		Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
		URL: "https://example.test/pr/7",
	}
}

func newRenovate(t *testing.T) (*RenovateFlow, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "supervisor", "renovate-state.json")
	return &RenovateFlow{StatePath: p}, p
}

func tickRenovate(t *testing.T, f *RenovateFlow, fc *supervisorforge.FakeClient, cfg config.Supervisor, relay ActionRelay) []WakeException {
	t.Helper()
	env := Env{
		Config: cfg, Now: testNow, Trigger: TriggerPeriodic, RepoRoot: renovateRoot,
		Forge: fc, Relay: relay, Guardrails: config.DefaultGuardrails(),
	}
	wakes, err := f.Tick(context.Background(), env)
	if err != nil {
		t.Fatalf("Tick() = %v", err)
	}
	return wakes
}

func TestRenovateHappyPathMergesGreenMinorWithoutWakes(t *testing.T) {
	f, _ := newRenovate(t)
	fc := supervisorforge.NewFakeClient()
	fc.PRs = []supervisorforge.PRSummary{greenMinor("abc1234")}

	wakes := tickRenovate(t, f, fc, renovateConfig(false, 2), nil)

	if len(wakes) != 0 {
		t.Fatalf("happy path woke %d times: %+v", len(wakes), wakes)
	}
	if len(fc.Merges) != 1 || fc.Merges[0].HeadSHA != "abc1234" || fc.Merges[0].Method != supervisorforge.MergeSquash {
		t.Fatalf("merges = %+v, want one squash merge at abc1234", fc.Merges)
	}
}

func TestRenovateBehindGreenPRMergesDirectlyWithoutRebase(t *testing.T) {
	f, _ := newRenovate(t)
	fc := supervisorforge.NewFakeClient()
	pr := greenMinor("abc1234")
	pr.MergeStateStatus = "BEHIND"
	fc.PRs = []supervisorforge.PRSummary{pr}

	if wakes := tickRenovate(t, f, fc, renovateConfig(false, 2), nil); len(wakes) != 0 {
		t.Fatalf("behind PR woke: %+v", wakes)
	}
	if len(fc.Merges) != 1 || fc.Merges[0].HeadSHA != "abc1234" {
		t.Fatalf("merges = %+v, want one squash merge at abc1234", fc.Merges)
	}
}

// @spec-drift-reviewed: lotan-cxpa7.20
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Release actions respect the recorded owner
func TestRenovateSkipsMergesWhileReleaseOwnerHolds(t *testing.T) {
	unlisted := greenMinor("bbb2222")
	unlisted.Number, unlisted.HeadRef = 8, "renovate/right-pad"
	releasePlease := greenMinor("ccc3333")
	releasePlease.Number, releasePlease.HeadRef, releasePlease.Labels = 9, "release-please--branches--main", []string{"autorelease: pending"}

	tick := func(t *testing.T, f *RenovateFlow, fc *supervisorforge.FakeClient, tgt RenovateTarget) {
		t.Helper()
		tgt.RepoRoot, tgt.Forge = renovateRoot, fc
		tgt.Renovate, tgt.Guardrails = renovateConfig(false, 2).Renovate, config.DefaultGuardrails()
		f.Targets = func(context.Context) ([]RenovateTarget, error) { return []RenovateTarget{tgt}, nil }
		wakes, err := f.Tick(context.Background(), Env{Config: renovateConfig(false, 2), Now: testNow, Trigger: TriggerPeriodic})
		if err != nil {
			t.Fatalf("Tick() = %v", err)
		}
		if len(wakes) != 0 {
			t.Fatalf("a skipped merge woke: %+v", wakes)
		}
	}
	merged := func(fc *supervisorforge.FakeClient) []int {
		var n []int
		for _, m := range fc.Merges {
			n = append(n, m.Number)
		}
		return n
	}

	t.Run("listed PR waits for the owner, then merges once unheld", func(t *testing.T) {
		f, _ := newRenovate(t)
		fc := supervisorforge.NewFakeClient()
		fc.PRs = []supervisorforge.PRSummary{greenMinor("aaa1111"), unlisted}
		tick(t, f, fc, RenovateTarget{ReleaseOwnerHeld: true, ReleaseOwnerPRs: []int{7}})
		if got := merged(fc); !slices.Equal(got, []int{8}) {
			t.Fatalf("merged %v while held, want only the unlisted PR #8", got)
		}
		fc.PRs = []supervisorforge.PRSummary{greenMinor("aaa1111")}
		tick(t, f, fc, RenovateTarget{})
		if got := merged(fc); !slices.Equal(got, []int{8, 7}) {
			t.Fatalf("merged %v after release, want #8 then #7", got)
		}
	})
	t.Run("Release Please PR is held", func(t *testing.T) {
		f, _ := newRenovate(t)
		fc := supervisorforge.NewFakeClient()
		fc.PRs = []supervisorforge.PRSummary{releasePlease}
		tick(t, f, fc, RenovateTarget{ReleaseOwnerHeld: true})
		if got := merged(fc); len(got) != 0 {
			t.Fatalf("merged %v, want none", got)
		}
	})
	t.Run("unreadable owner record merges nothing", func(t *testing.T) {
		f, _ := newRenovate(t)
		fc := supervisorforge.NewFakeClient()
		fc.PRs = []supervisorforge.PRSummary{greenMinor("aaa1111"), unlisted}
		tick(t, f, fc, RenovateTarget{ReleaseOwnerHoldAll: true})
		if got := merged(fc); len(got) != 0 {
			t.Fatalf("merged %v, want none", got)
		}
	})
}

func TestRenovateMajorGating(t *testing.T) {
	cases := []struct {
		name      string
		title     string
		body      string
		labels    []string
		autoMajor bool
		wantMerge bool
	}{
		{name: "bang marker", title: "feat!: update left-pad to 2.0.0", autoMajor: false},
		{name: "major word", title: "chore(deps): update dependency x (major)"},
		{name: "update major", title: "chore(deps): Update Major x"},
		{name: "major label", title: "chore(deps): update x", labels: []string{"type/major"}},
		{name: "semver table", title: "chore(deps): update x", body: "| x | `1.4.0` -> `2.0.0` | major |"},
		{name: "unparsable bump is ambiguous", title: "chore(deps): update x", body: "| x | `a` -> `b` |"},
		{name: "auto merge allows major", title: "chore(deps): update x", body: "| x | `1.4.0` -> `2.0.0` | major |", autoMajor: true, wantMerge: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newRenovate(t)
			fc := supervisorforge.NewFakeClient()
			pr := greenMinor("aaa1111")
			pr.Title = tc.title
			if tc.body != "" {
				pr.Body = tc.body
			}
			if tc.labels != nil {
				pr.Labels = tc.labels
			}
			fc.PRs = []supervisorforge.PRSummary{pr}
			if tc.autoMajor {
				fc.Files[pr.Number] = []string{"package.json"}
			}
			cfg := renovateConfig(tc.autoMajor, 2)

			first := tickRenovate(t, f, fc, cfg, nil)
			if tc.wantMerge {
				if len(first) != 0 || len(fc.Merges) != 1 {
					t.Fatalf("auto-merged major: wakes=%d merges=%d, want 0 wakes and 1 merge", len(first), len(fc.Merges))
				}
				return
			}
			if len(first) != 1 || first[0].Kind != RenovateWakeMajorApproval || first[0].Severity != WakeApproval {
				t.Fatalf("first tick wakes = %+v, want one renovate-major-approval", first)
			}
			if len(fc.Merges) != 0 {
				t.Fatalf("major merged without approval: %+v", fc.Merges)
			}
			if again := tickRenovate(t, f, fc, cfg, nil); len(again) != 0 {
				t.Fatalf("same SHA woke again: %+v", again)
			}
			fc.PRs[0].HeadSHA = "bbb2222"
			if next := tickRenovate(t, f, fc, cfg, nil); len(next) != 1 || next[0].Kind != RenovateWakeMajorApproval {
				t.Fatalf("new SHA wakes = %+v, want one renovate-major-approval", next)
			}
		})
	}
}

func TestRenovateRebaseCheckboxToggledOncePerSHA(t *testing.T) {
	cases := []struct {
		name      string
		mergeable string
		status    string
		body      string
		wantBody  string
		wantWakes int
	}{
		{name: "conflicting ticks box", mergeable: "CONFLICTING", status: "DIRTY",
			body: "x\n- [ ] <!-- rebase-check -->", wantBody: "x\n- [x] <!-- rebase-check -->"},
		{name: "dirty ticks box", mergeable: "MERGEABLE", status: "dirty",
			body: "x\n- [ ] <!-- rebase-check -->", wantBody: "x\n- [x] <!-- rebase-check -->"},
		{name: "conflict without checkbox wakes once", mergeable: "CONFLICTING", status: "DIRTY",
			body: "no box here", wantBody: "no box here", wantWakes: 1},
		{name: "dirty without checkbox wakes once", mergeable: "MERGEABLE", status: "DIRTY",
			body: "no box here", wantBody: "no box here", wantWakes: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newRenovate(t)
			fc := supervisorforge.NewFakeClient()
			pr := greenMinor("aaa1111")
			pr.Mergeable, pr.MergeStateStatus, pr.Body = tc.mergeable, tc.status, tc.body
			fc.PRs = []supervisorforge.PRSummary{pr}
			cfg := renovateConfig(false, 2)

			first := tickRenovate(t, f, fc, cfg, nil)
			if len(first) != tc.wantWakes {
				t.Fatalf("first tick wakes = %d, want %d", len(first), tc.wantWakes)
			}
			if fc.PRs[0].Body != tc.wantBody {
				t.Fatalf("body = %q, want %q", fc.PRs[0].Body, tc.wantBody)
			}
			// Renovate re-rendering the box on the same SHA must not re-toggle it.
			fc.PRs[0].Body = tc.body
			second := tickRenovate(t, f, fc, cfg, nil)
			if len(second) != 0 {
				t.Fatalf("same SHA woke again: %+v", second)
			}
			if fc.PRs[0].Body != tc.body {
				t.Fatalf("checkbox toggled again on the same SHA: %q", fc.PRs[0].Body)
			}
		})
	}
}

func TestRenovateGuardrailWakesOncePerSHAAndNeverMerges(t *testing.T) {
	cases := []struct {
		name   string
		files  []string
		labels []string
	}{
		{name: "secrets path", files: []string{"deploy/secrets/prod.env"}},
		{name: "terraform file", files: []string{"infra/main.tf"}},
		{name: "destructive label", files: []string{"package.json"}, labels: []string{"destructive"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newRenovate(t)
			fc := supervisorforge.NewFakeClient()
			pr := greenMinor("aaa1111")
			if tc.labels != nil {
				pr.Labels = append(pr.Labels, tc.labels...)
			}
			fc.PRs = []supervisorforge.PRSummary{pr}
			fc.Files[7] = tc.files
			cfg := renovateConfig(true, 2)

			first := tickRenovate(t, f, fc, cfg, nil)
			if len(first) != 1 || first[0].Kind != RenovateWakeGuardrail {
				t.Fatalf("first tick wakes = %+v, want one renovate-guardrail", first)
			}
			if again := tickRenovate(t, f, fc, cfg, nil); len(again) != 0 {
				t.Fatalf("same SHA woke again: %+v", again)
			}
			if len(fc.Merges) != 0 {
				t.Fatalf("guarded PR was merged: %+v", fc.Merges)
			}
		})
	}
}

func TestRenovateRedCIFilesOneFixBeadThenExhausts(t *testing.T) {
	f, _ := newRenovate(t)
	fc := supervisorforge.NewFakeClient()
	pr := greenMinor("aaa1111")
	pr.ChecksState = "FAILURE"
	fc.PRs = []supervisorforge.PRSummary{pr}
	beads := &fakeFixBeads{}
	f.Beads = beads
	relay := &fakeRelay{}
	cfg := renovateConfig(false, 1)

	if w := tickRenovate(t, f, fc, cfg, relay); len(w) != 0 {
		t.Fatalf("filing tick woke: %+v", w)
	}
	if len(beads.filed) != 1 || len(relay.drained) != 1 || relay.drained[0] != "fix-a" {
		t.Fatalf("filed=%d drained=%v, want one bead admitted", len(beads.filed), relay.drained)
	}
	if !strings.Contains(beads.filed[0].Title, "PR #7") || !slices.Contains(beads.filed[0].Labels, renovateFixLabel) {
		t.Fatalf("fix bead spec = %+v", beads.filed[0])
	}

	if w := tickRenovate(t, f, fc, cfg, relay); len(w) != 0 || len(beads.filed) != 1 {
		t.Fatalf("open fix bead not deduplicated: wakes=%+v filed=%d", w, len(beads.filed))
	}

	beads.open = nil // the fix bead closed while CI stays red
	w := tickRenovate(t, f, fc, cfg, relay)
	if len(w) != 1 || w[0].Kind != RenovateWakeFixExhausted || len(beads.filed) != 1 {
		t.Fatalf("exhaustion wakes=%+v filed=%d, want one renovate-fix-exhausted and no new bead", w, len(beads.filed))
	}
	if again := tickRenovate(t, f, fc, cfg, relay); len(again) != 0 {
		t.Fatalf("exhaustion woke again on the same SHA: %+v", again)
	}
}

func TestRenovateZeroAttemptsEscalatesWithoutFiling(t *testing.T) {
	f, _ := newRenovate(t)
	fc := supervisorforge.NewFakeClient()
	pr := greenMinor("aaa1111")
	pr.ChecksState = "FAILURE"
	fc.PRs = []supervisorforge.PRSummary{pr}
	beads := &fakeFixBeads{}
	f.Beads = beads

	w := tickRenovate(t, f, fc, renovateConfig(false, 0), &fakeRelay{})
	if len(w) != 1 || w[0].Kind != RenovateWakeFixExhausted || len(beads.filed) != 0 {
		t.Fatalf("max_fix_attempts 0: wakes=%+v filed=%d, want escalation and no bead", w, len(beads.filed))
	}
}

func TestRenovateStateFileIsPrivateJSON(t *testing.T) {
	f, p := newRenovate(t)
	fc := supervisorforge.NewFakeClient()
	pr := greenMinor("aaa1111")
	pr.ChecksState = "FAILURE"
	fc.PRs = []supervisorforge.PRSummary{pr}
	f.Beads = &fakeFixBeads{}

	tickRenovate(t, f, fc, renovateConfig(false, 2), &fakeRelay{})

	info, err := os.Stat(p)
	if err != nil {
		t.Fatalf("state file not written: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("state file mode = %o, want 0600", mode)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Repos map[string]struct {
			PRs map[string]struct {
				FixAttempts int `json:"fix_attempts"`
			} `json:"prs"`
		} `json:"repos"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("state file is not JSON: %v", err)
	}
	if got := st.Repos[renovateRoot].PRs["7"].FixAttempts; got != 1 {
		t.Fatalf("fix_attempts = %d, want 1", got)
	}
	entries, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestRenovateSkipsDraftsAndHeldPRs(t *testing.T) {
	f, _ := newRenovate(t)
	fc := supervisorforge.NewFakeClient()
	draft := greenMinor("bbb2222")
	draft.Number, draft.Draft = 8, true
	held := greenMinor("ccc3333")
	held.Number, held.Labels = 9, []string{"needs-human"}
	fc.PRs = []supervisorforge.PRSummary{draft, held}

	if w := tickRenovate(t, f, fc, renovateConfig(false, 2), nil); len(w) != 0 || len(fc.Merges) != 0 {
		t.Fatalf("draft or needs-human PR acted on: wakes=%+v merges=%+v", w, fc.Merges)
	}
}

func TestRenovateIteratesTargetsWithTheirOwnConfigAndClientID(t *testing.T) {
	major := greenMinor("1111111111111111111111111111111111111111")
	major.Title = "chore(deps): update dependency left-pad to 2.0.0"
	major.Body = "| left-pad | `1.2.3` -> `2.0.0` | major |"
	red := greenMinor("2222222222222222222222222222222222222222")
	red.Number, red.HeadRef, red.ChecksState = 8, "renovate/right-pad", "FAILURE"

	fcA, fcB := supervisorforge.NewFakeClient(), supervisorforge.NewFakeClient()
	fcA.PRs = []supervisorforge.PRSummary{major}
	fcA.Files[major.Number] = []string{"package.json"}
	fcB.PRs = []supervisorforge.PRSummary{major, red}
	fcB.Files[major.Number] = []string{"package.json"}

	targets := []RenovateTarget{
		{RepoRoot: "/repo-a", Renovate: renovateConfig(false, 3).Renovate, Guardrails: config.DefaultGuardrails(), Forge: fcA, ClientID: "client-a"},
		{RepoRoot: "/repo-b", Renovate: renovateConfig(true, 3).Renovate, Guardrails: config.DefaultGuardrails(), Forge: fcB, ClientID: "client-b"},
	}
	f, statePath := newRenovate(t)
	f.Beads = &fakeFixBeads{}
	f.Targets = func(context.Context) ([]RenovateTarget, error) { return targets, nil }
	relay := &FakeRelay{}

	// env.Forge and env.RepoRoot are deliberately unset: Targets supplies them.
	wakes, err := f.Tick(context.Background(), Env{Config: renovateConfig(false, 3), Now: testNow, Trigger: TriggerPeriodic, Relay: relay})
	if err != nil {
		t.Fatalf("Tick() = %v", err)
	}

	// Repo A does not auto-merge majors: it asks for approval and merges nothing.
	if len(fcA.Merges) != 0 {
		t.Errorf("repo-a merged %v, want none (auto_merge_majors off there)", fcA.Merges)
	}
	if len(wakes) != 1 || wakes[0].Kind != RenovateWakeMajorApproval || wakes[0].Repo != "/repo-a" {
		t.Fatalf("wakes = %+v, want one major-approval for /repo-a", wakes)
	}
	// Repo B auto-merges majors, and drains its fix bead on its own client.
	if len(fcB.Merges) != 1 || fcB.Merges[0].Number != 7 {
		t.Errorf("repo-b merges = %+v, want PR #7", fcB.Merges)
	}
	if got, want := relay.Calls(), []string{"drain client-b fix-a"}; !slices.Equal(got, want) {
		t.Errorf("relay calls = %v, want %v", got, want)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var st renovateState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.Repos["/repo-a"] == nil || st.Repos["/repo-b"] == nil {
		t.Errorf("state repos = %v, want one entry per target", st.Repos)
	}
}

func TestRenovateStateStoreRoundTrip(t *testing.T) {
	store := &FakeRenovateStateStore{}
	fc := supervisorforge.NewFakeClient()
	pr := greenMinor("aaa1111")
	pr.ChecksState = "FAILURE"
	fc.PRs = []supervisorforge.PRSummary{pr}
	beads := &fakeFixBeads{}
	cfg := renovateConfig(false, 1)

	// First flow instance files one fix bead and persists state to StateStore.
	f1 := &RenovateFlow{StateStore: store, Beads: beads}
	if w := tickRenovate(t, f1, fc, cfg, &fakeRelay{}); len(w) != 0 || len(beads.filed) != 1 {
		t.Fatalf("tick 1 wakes=%+v filed=%d, want 0 wakes and 1 fix bead", w, len(beads.filed))
	}
	if store.Saves != 1 || len(store.Data) == 0 {
		t.Fatalf("saves=%d len(data)=%d, want state persisted to StateStore", store.Saves, len(store.Data))
	}

	// Second flow instance sharing StateStore sees fix_attempts=1 and exhausts without re-filing.
	beads.open = nil
	f2 := &RenovateFlow{StateStore: store, Beads: beads}
	w := tickRenovate(t, f2, fc, cfg, &fakeRelay{})
	if len(w) != 1 || w[0].Kind != RenovateWakeFixExhausted || len(beads.filed) != 1 {
		t.Fatalf("tick 2 wakes=%+v filed=%d, want renovate-fix-exhausted and no new bead", w, len(beads.filed))
	}
	if store.Saves != 2 {
		t.Fatalf("saves=%d, want 2 after recording exhaustion", store.Saves)
	}
}

func TestRenovateSecretsGuardrailPathMatching(t *testing.T) {
	cases := []struct {
		name      string
		file      string
		wantGuard bool
	}{
		{name: "vault-secrets-operator values", file: "infra/instances/infra/vault-secrets-operator/values.yaml", wantGuard: false},
		{name: "secret directory segment", file: "deploy/secret/app.yaml", wantGuard: true},
		{name: "secret basename", file: "infra/app/db-secret.yaml", wantGuard: true},
		{name: "sops middle extension", file: "infra/app/values.sops.yaml", wantGuard: true},
		{name: "sops suffix", file: "infra/app/env.sops", wantGuard: true},
		{name: "pem key file", file: "certs/ca.pem", wantGuard: true},
		{name: "private key file", file: "certs/tls.key", wantGuard: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newRenovate(t)
			fc := supervisorforge.NewFakeClient()
			fc.PRs = []supervisorforge.PRSummary{greenMinor("aaa1111")}
			fc.Files[7] = []string{tc.file}
			wakes := tickRenovate(t, f, fc, renovateConfig(false, 2), nil)
			if tc.wantGuard {
				if len(wakes) != 1 || wakes[0].Kind != RenovateWakeGuardrail || len(fc.Merges) != 0 {
					t.Fatalf("path %q: wakes=%+v merges=%+v, want guardrail wake and no merge", tc.file, wakes, fc.Merges)
				}
				return
			}
			if len(wakes) != 0 || len(fc.Merges) != 1 {
				t.Fatalf("path %q: wakes=%+v merges=%+v, want clean auto-merge without guardrail", tc.file, wakes, fc.Merges)
			}
		})
	}
}

func TestRenovateApprovalCardLifecycleAndDetailsValidation(t *testing.T) {
	f, _ := newRenovate(t)
	approvals := &FakeRenovateApprovals{}
	f.Approvals = approvals
	fc := supervisorforge.NewFakeClient()

	// Guardrail PR starts with CI pending, then becomes green on the next tick.
	guardPR := greenMinor("sha-guard-1")
	guardPR.Number = 10
	guardPR.ChecksState = "PENDING"
	fc.Files[10] = []string{"deploy/secrets/prod.env"}

	// Green major PR.
	majorPR := greenMinor("sha-major-1")
	majorPR.Number = 11
	majorPR.Title = "chore(deps): update foo to 2.0.0"
	majorPR.Body = "| foo | `1.0.0` -> `2.0.0` | major |"

	fc.PRs = []supervisorforge.PRSummary{guardPR, majorPR}
	cfg := renovateConfig(false, 2)
	cfg.Renovate.MergeMethod = string(supervisorforge.MergeRebase)

	w1 := tickRenovate(t, f, fc, cfg, nil)
	if len(w1) != 0 {
		t.Fatalf("tick 1 wakes = %+v, want none: the approval cards already cover both PRs", w1)
	}
	guardCardID := RenovateMergeCardID(renovateRoot, 10, "sha-guard-1")
	majorCardID := RenovateMergeCardID(renovateRoot, 11, "sha-major-1")
	pending := approvals.Pending()
	if len(pending) != 2 || pending[guardCardID].TargetRef != "#10" || pending[majorCardID].TargetRef != "#11" {
		t.Fatalf("cards after tick 1 = %+v, want cards for #10 and #11", pending)
	}
	raw, err := json.Marshal(pending[guardCardID].Details)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseRenovateApprovalDetails(string(raw))
	if err != nil || parsed.Repo != renovateRoot || parsed.PRNumber != 10 || parsed.HeadSHA != "sha-guard-1" ||
		parsed.MergeMethod != string(supervisorforge.MergeRebase) || parsed.Gate != RenovateWakeGuardrail || parsed.Path != "deploy/secrets/prod.env" {
		t.Fatalf("parsed guardrail details = %+v, %v", parsed, err)
	}

	// Tick 2: guardrail PR becomes green on the same SHA; wakes are deduped,
	// both cards stay pending and neither PR is merged.
	fc.PRs[0].ChecksState = "SUCCESS"
	w2 := tickRenovate(t, f, fc, cfg, nil)
	if len(w2) != 0 {
		t.Fatalf("tick 2 wakes = %+v, want 0 (same SHAs deduped)", w2)
	}
	pending = approvals.Pending()
	if len(pending) != 2 || pending[guardCardID].TargetRef != "#10" || pending[majorCardID].TargetRef != "#11" ||
		approvals.Withdrawn(guardCardID) || approvals.Withdrawn(majorCardID) || len(fc.Merges) != 0 {
		t.Fatalf("after tick 2 pending=%+v withdrawn=(%v,%v) merges=%+v, want both cards pending and no merges",
			pending, approvals.Withdrawn(guardCardID), approvals.Withdrawn(majorCardID), fc.Merges)
	}

	// Tick 3: #10 moves to a new SHA and #11 closes; old cards are withdrawn
	// and #10 gets a card for the new SHA.
	fc.PRs = []supervisorforge.PRSummary{fc.PRs[0]}
	fc.PRs[0].HeadSHA = "sha-guard-2"
	w3 := tickRenovate(t, f, fc, cfg, nil)
	if len(w3) != 0 {
		t.Fatalf("tick 3 wakes = %+v, want none: the new SHA's card covers the PR", w3)
	}
	newGuardCardID := RenovateMergeCardID(renovateRoot, 10, "sha-guard-2")
	pending = approvals.Pending()
	if len(pending) != 1 || pending[newGuardCardID].Details.HeadSHA != "sha-guard-2" ||
		!approvals.Withdrawn(guardCardID) || !approvals.Withdrawn(majorCardID) {
		t.Fatalf("cards after SHA move + close = %+v, want only %s (old cards withdrawn)", pending, newGuardCardID)
	}

	// ParseRenovateApprovalDetails fails closed on missing or invalid fields.
	for _, bad := range []string{
		"",
		"[]",
		`{}`,
		`{"repo":"o/r","pr_number":0,"head_sha":"a","merge_method":"squash","gate":"renovate-guardrail"}`,
		`{"repo":"o/r","pr_number":7,"head_sha":"","merge_method":"squash","gate":"renovate-guardrail"}`,
		`{"repo":"o/r","pr_number":7,"head_sha":"a","merge_method":"fast-forward","gate":"renovate-guardrail"}`,
		`{"repo":"o/r","pr_number":7,"head_sha":"a","merge_method":"squash","gate":"unknown"}`,
	} {
		if _, err := ParseRenovateApprovalDetails(bad); err == nil {
			t.Errorf("ParseRenovateApprovalDetails(%q) = nil error, want failure", bad)
		}
	}
}

func TestRenovateApprovalCardSurvivesTransientNonGreenTickOnSameSHA(t *testing.T) {
	f, _ := newRenovate(t)
	approvals := &FakeRenovateApprovals{}
	f.Approvals = approvals
	fc := supervisorforge.NewFakeClient()

	majorPR := greenMinor("sha-major-1")
	majorPR.Number = 12
	majorPR.Title = "chore(deps): update foo to 2.0.0"
	majorPR.Body = "| foo | `1.0.0` -> `2.0.0` | major |"
	fc.PRs = []supervisorforge.PRSummary{majorPR}
	cfg := renovateConfig(false, 2)
	cardID := RenovateMergeCardID(renovateRoot, 12, "sha-major-1")

	// Tick 1: green major PR opens a pending approval card and raises no
	// escalation wake: the card is the one place the operator sees it.
	if w := tickRenovate(t, f, fc, cfg, nil); len(w) != 0 {
		t.Fatalf("tick 1 wakes = %+v, want none", w)
	}
	if _, ok := approvals.Pending()[cardID]; !ok {
		t.Fatalf("tick 1 pending = %+v, want %s", approvals.Pending(), cardID)
	}

	// Tick 2: transient non-green state (ChecksState=PENDING) on the same SHA
	// leaves the card pending rather than withdrawing and tombstoning it.
	fc.PRs[0].ChecksState = "PENDING"
	if w := tickRenovate(t, f, fc, cfg, nil); len(w) != 0 {
		t.Fatalf("tick 2 wakes = %+v, want 0", w)
	}
	if _, ok := approvals.Pending()[cardID]; !ok || approvals.Withdrawn(cardID) {
		t.Fatalf("tick 2 pending=%+v withdrawn=%v, want %s still pending", approvals.Pending(), approvals.Withdrawn(cardID), cardID)
	}

	// Tick 3: PR returns to green on the same SHA; the same pending card remains.
	fc.PRs[0].ChecksState = "SUCCESS"
	if w := tickRenovate(t, f, fc, cfg, nil); len(w) != 0 {
		t.Fatalf("tick 3 wakes = %+v, want 0 (same SHA deduped)", w)
	}
	if _, ok := approvals.Pending()[cardID]; !ok || approvals.Withdrawn(cardID) || len(fc.Merges) != 0 {
		t.Fatalf("tick 3 pending=%+v withdrawn=%v merges=%+v, want %s still pending and no merge", approvals.Pending(), approvals.Withdrawn(cardID), fc.Merges, cardID)
	}
}

func TestRenovateApprovalCardFailureFallsBackToEscalationWake(t *testing.T) {
	f, _ := newRenovate(t)
	approvals := &FakeRenovateApprovals{EnsureErr: errors.New("hub down")}
	f.Approvals = approvals
	fc := supervisorforge.NewFakeClient()
	majorPR := greenMinor("sha-major-1")
	majorPR.Number = 13
	majorPR.Title = "chore(deps): update foo to 2.0.0"
	majorPR.Body = "| foo | `1.0.0` -> `2.0.0` | major |"
	fc.PRs = []supervisorforge.PRSummary{majorPR}
	cfg := renovateConfig(false, 2)

	// No card covers the PR, so the operator would never hear of it; wake.
	if w := tickRenovate(t, f, fc, cfg, nil); len(w) != 1 || w[0].Kind != RenovateWakeMajorApproval {
		t.Fatalf("wakes without a card = %+v, want one renovate-major-approval", w)
	}
}

func TestRenovateFixBeadCarriesReadyPRGateAndNoMergeInstruction(t *testing.T) {
	f, _ := newRenovate(t)
	beads := &fakeFixBeads{}
	f.Beads = beads
	fc := supervisorforge.NewFakeClient()
	pr := greenMinor("red1234")
	pr.ChecksState = "FAILURE"
	fc.PRs = []supervisorforge.PRSummary{pr}

	if w := tickRenovate(t, f, fc, renovateConfig(false, 2), &fakeRelay{}); len(w) != 0 {
		t.Fatalf("red tick wakes = %+v, want none", w)
	}
	if len(beads.filed) != 1 {
		t.Fatalf("filed beads = %d, want 1", len(beads.filed))
	}
	spec := beads.filed[0]
	if !slices.Contains(spec.Labels, defects.LabelGateReadyPR) || !slices.Contains(spec.Labels, RenovateFixLabel) || !slices.Contains(spec.Labels, "no-spec") {
		t.Fatalf("fix bead labels = %v, want no-spec, renovate-fix, and %s", spec.Labels, defects.LabelGateReadyPR)
	}
	if !strings.Contains(strings.ToLower(spec.Description), "do not merge") {
		t.Fatalf("fix bead description = %q, want explicit do-not-merge instruction", spec.Description)
	}
}

func TestRenovateStatefulOrLiveMajorRequiresApprovalEvenWithAutoMergeMajors(t *testing.T) {
	cases := []struct {
		name           string
		pr             supervisorforge.PRSummary
		files          []string
		deploysOnMerge bool
		wantMerged     bool
	}{
		{
			name: "deploy-on-merge repo forces approval for any major",
			pr: supervisorforge.PRSummary{
				Number: 21, HeadRef: "renovate/left-pad-2.x", HeadSHA: "sha-live", Author: "renovate[bot]",
				Title: "chore(deps): update dependency left-pad to 2.0.0", Body: "| left-pad | `1.0.0` -> `2.0.0` | major |",
				Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
			},
			deploysOnMerge: true,
			wantMerged:     false,
		},
		{
			name: "stateful postgres major forces approval even without deploysOnMerge",
			pr: supervisorforge.PRSummary{
				Number: 22, HeadRef: "renovate/postgres-19.x", HeadSHA: "sha-pg", Author: "renovate[bot]",
				Title: "chore(deps): update postgres Docker tag to v19", Body: "| postgres | `16` -> `19` | major |",
				Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
			},
			wantMerged: false,
		},
		{
			name: "stateful redis major forces approval",
			pr: supervisorforge.PRSummary{
				Number: 23, HeadRef: "renovate/redis-8.x", HeadSHA: "sha-redis", Author: "renovate[bot]",
				Title: "chore(deps): update redis to 8.12.0", Body: "| redis | `7.4.0` -> `8.12.0` | major |",
				Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
			},
			wantMerged: false,
		},
		{
			name: "grouped observability major (grafana/mimir/tempo/pyroscope) forces approval",
			pr: supervisorforge.PRSummary{
				Number: 24, HeadRef: "renovate/monitoring-major", HeadSHA: "sha-obs", Author: "renovate[bot]",
				Title: "chore(deps): update monitoring stack (major)", Body: "| grafana | `11.0.0` -> `13.0.0` | major |\n| mimir | `2.0.0` -> `3.0.0` | major |",
				Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
			},
			wantMerged: false,
		},
		{
			name: "live helmrelease path forces approval",
			pr: supervisorforge.PRSummary{
				Number: 25, HeadRef: "renovate/some-chart-2.x", HeadSHA: "sha-helm", Author: "renovate[bot]",
				Title: "chore(deps): update some-chart to 2.0.0", Body: "| some-chart | `1.0.0` -> `2.0.0` | major |",
				Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
			},
			files:      []string{"apps/demo/helmrelease.yaml"},
			wantMerged: false,
		},
		{
			name: "stateless library major auto-merges when auto_merge_majors is true and repo does not deploy on merge",
			pr: supervisorforge.PRSummary{
				Number: 26, HeadRef: "renovate/left-pad-2.x", HeadSHA: "aabbcc1", Author: "renovate[bot]",
				Title: "chore(deps): update dependency left-pad to 2.0.0", Body: "| left-pad | `1.0.0` -> `2.0.0` | major |",
				Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
			},
			files:      []string{"package.json"},
			wantMerged: true,
		},
		{
			name: "memcached docker-compose major fails closed to approval card",
			pr: supervisorforge.PRSummary{
				Number: 27, HeadRef: "renovate/memcached-2.x", HeadSHA: "sha-mem", Author: "renovate[bot]",
				Title: "chore(deps): update memcached docker tag to v2", Body: "| memcached | `1.6.0` -> `2.0.0` | major |",
				Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
			},
			files:      []string{"docker-compose.prod.yml"},
			wantMerged: false,
		},
		{
			name: "versioned stateful token postgres16 in library manifest fails closed",
			pr: supervisorforge.PRSummary{
				Number: 28, HeadRef: "renovate/postgres16-major", HeadSHA: "sha-pg16", Author: "renovate[bot]",
				Title: "chore(deps): update postgres16 client to 2.0.0", Body: "| postgres16 | `1.0.0` -> `2.0.0` | major |",
				Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
			},
			files:      []string{"go.mod", "go.sum"},
			wantMerged: false,
		},
		{
			name: "non-library file or empty changed file list fails closed",
			pr: supervisorforge.PRSummary{
				Number: 29, HeadRef: "renovate/tool-2.x", HeadSHA: "sha-unk", Author: "renovate[bot]",
				Title: "chore(deps): update custom-tool to 2.0.0", Body: "| custom-tool | `1.0.0` -> `2.0.0` | major |",
				Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
			},
			files:      nil,
			wantMerged: false,
		},
		{
			name: "github workflow major auto-merges on non-deploying repo",
			pr: supervisorforge.PRSummary{
				Number: 30, HeadRef: "renovate/actions-checkout-5.x", HeadSHA: "aabbcc2", Author: "renovate[bot]",
				Title: "chore(deps): update actions/checkout action to v5", Body: "| actions/checkout | `4.0.0` -> `5.0.0` | major |",
				Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
			},
			files:      []string{".github/workflows/ci.yml"},
			wantMerged: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newRenovate(t)
			approvals := &FakeRenovateApprovals{}
			f.Approvals = approvals
			fc := supervisorforge.NewFakeClient()
			fc.PRs = []supervisorforge.PRSummary{tc.pr}
			if len(tc.files) > 0 {
				fc.Files[tc.pr.Number] = tc.files
			}
			cfg := renovateConfig(true, 2)
			f.Targets = func(context.Context) ([]RenovateTarget, error) {
				return []RenovateTarget{{
					RepoRoot: renovateRoot, Renovate: cfg.Renovate, Guardrails: config.DefaultGuardrails(),
					Forge: fc, DeploysOnMerge: tc.deploysOnMerge,
				}}, nil
			}
			wakes, err := f.Tick(context.Background(), Env{Config: cfg, Now: testNow, Trigger: TriggerPeriodic})
			if err != nil {
				t.Fatalf("Tick() = %v", err)
			}
			if len(wakes) != 0 {
				t.Fatalf("wakes = %+v, want none (card handles gated majors)", wakes)
			}
			if tc.wantMerged {
				if len(fc.Merges) != 1 || len(approvals.Pending()) != 0 {
					t.Fatalf("merges=%+v cards=%+v, want 1 merge and 0 cards", fc.Merges, approvals.Pending())
				}
				return
			}
			cardID := RenovateMergeCardID(renovateRoot, tc.pr.Number, tc.pr.HeadSHA)
			if len(fc.Merges) != 0 {
				t.Fatalf("merges = %+v, want 0 (stateful/live major must not auto-merge)", fc.Merges)
			}
			if _, ok := approvals.Pending()[cardID]; !ok {
				t.Fatalf("pending cards = %+v, want %s", approvals.Pending(), cardID)
			}
		})
	}
}

func TestRenovateSkipsMergeWhileRolloutHoldIsActive(t *testing.T) {
	f, _ := newRenovate(t)
	fc := supervisorforge.NewFakeClient()
	fc.PRs = []supervisorforge.PRSummary{greenMinor("deadbeef")}
	cfg := renovateConfig(false, 2)

	held := true
	f.Targets = func(context.Context) ([]RenovateTarget, error) {
		return []RenovateTarget{{
			RepoRoot: renovateRoot, Renovate: cfg.Renovate, Guardrails: config.DefaultGuardrails(),
			Forge: fc, DeploysOnMerge: true, RolloutHold: held, RolloutHoldReason: "release run r-1 is soaking",
		}}, nil
	}
	if wakes, err := f.Tick(context.Background(), Env{Config: cfg, Now: testNow, Trigger: TriggerPeriodic}); err != nil || len(wakes) != 0 {
		t.Fatalf("held tick = wakes %+v err %v, want quiet skip", wakes, err)
	}
	if len(fc.Merges) != 0 {
		t.Fatalf("merges while rollout held = %+v, want none", fc.Merges)
	}

	held = false
	if wakes, err := f.Tick(context.Background(), Env{Config: cfg, Now: testNow, Trigger: TriggerPeriodic}); err != nil || len(wakes) != 0 {
		t.Fatalf("unheld tick = wakes %+v err %v, want quiet merge", wakes, err)
	}
	if len(fc.Merges) != 1 || fc.Merges[0].HeadSHA != "deadbeef" {
		t.Fatalf("merges after rollout cleared = %+v, want 1 merge", fc.Merges)
	}
}
