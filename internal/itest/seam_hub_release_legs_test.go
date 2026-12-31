//go:build integration

package itest_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/update"
)

// IT-HUB-24 and the release control leg of IT-HUB-12: only a run the
// release controller walks past its rollout publishes a fleet version
// target, and only a run's approved plan merges its release pull request on
// its own authority, so both drive one on the world of IT-HUB-21 (rcWorld).

// copyExecutable copies the binary src to dst, mode 0755, and returns dst.
func copyExecutable(t testing.TB, src, dst string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return dst
}

// lotanRelease is release v<version> of the lotan release repository as the
// gh shim serves it: the lotan asset (bin itself, which the shim only reads)
// and its sha256sum sidecar, as lotan-release.sh seals them.
func lotanRelease(t testing.TB, e *Env, version, bin string) GhRelease {
	t.Helper()
	name := update.AssetName(version)
	f, err := os.Open(bin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		t.Fatal(err)
	}
	sidecar := filepath.Join(e.Root, "releases", "v"+version, name+".sha256")
	writeFile(t, sidecar, hex.EncodeToString(sum.Sum(nil))+"  "+name+"\n", 0o644)
	return GhRelease{Tag: "v" + version, Assets: map[string]string{name: bin, name + ".sha256": sidecar}}
}

// workerAt waits until the hub lists one live worker of hubRepoName and it
// runs version.
func workerAt(t testing.TB, s *Server, version string) {
	t.Helper()
	var last []string
	WaitFor(t, hubWait, "the worker of "+hubRepoName+" to run lotan "+version, func() bool {
		var list hubpb.ClientList
		hubGet(t, s, "/api/v1/clients", &list)
		last = last[:0]
		for _, c := range list.GetClients() {
			if c.GetStatus() == hubpb.ClientStatus_CLIENT_STATUS_LIVE && c.GetRepoName() == hubRepoName {
				last = append(last, c.GetMode()+"@"+c.GetClientVersion())
			}
		}
		return slices.Equal(last, []string{"worker@" + version})
	})
}

// hostFollow is the host's stored fleet target (update.FleetTargetFile).
func hostFollow(t testing.TB, e *Env) update.FollowState {
	t.Helper()
	var st update.FollowState
	b, err := os.ReadFile(filepath.Join(e.Home, ".lotan", update.FleetTargetFile))
	if err == nil {
		err = json.Unmarshal(b, &st)
	}
	if err != nil {
		t.Fatalf("read the host's fleet target: %v", err)
	}
	return st
}

// TestITHubFollowerWorkerMovesWithFleetTarget is IT-HUB-24, once the hub
// follow leg of IT-HUB-03, which it left because it restarts the hub and
// swaps the worker's binary twice and so took most of that scenario's
// budget (and, on a slow runner, more). A [server] mode = "worker" loop with
// [update] follow = "hub", running a private copy of the seam lotan built as
// release 0.20.0, follows the fleet version target the release controller
// publishes for the plan's early host group once its rollout of 0.21.0 is
// verified: it drains, downloads release v0.21.0
// through gh, checks its sha256 sidecar, swaps its own binary and restarts
// onto it. The hub refuses the repository's asset pull request for 0.21.0
// while the worker runs 0.20.0 and merges it once the worker reports 0.21.0.
// The supervisor fails the soak; once the run's rollback pull request
// merged, the hub publishes the rollback target and the worker goes back to
// 0.20.0 from its own snapshot, holding 0.21.0. The shared binaries are
// never touched.
func TestITHubFollowerWorkerMovesWithFleetTarget(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=lotan-o9e6p
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-24",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/worker/execution/spec.md#Hosts follow the hub-approved version safely",
			"openspec/specs/lotan/worker/execution/spec.md#Asset updates wait for the repository's workers",
			"openspec/specs/lotan/testing/spec.md#Release control integration journey",
		},
	})
	e := NewEnv(t)
	dolt := StartDolt(t)
	host := filepath.Join(e.Root, "host", "bin", "lotan")
	copyExecutable(t, bins.SeamLotan, host)
	// The hub must never run gh; the host lists and downloads releases with
	// it.
	e.InstallShim("gh", &GhState{Releases: []GhRelease{lotanRelease(t, e, seamLotanNextVersion, bins.SeamLotanNext)}})
	e.InstallShim("bd", &BdState{Actor: "itest"})
	shared := map[string]os.FileInfo{}
	for _, bin := range []string{bins.SeamLotan, bins.SeamLotanNext} {
		fi, err := os.Stat(bin)
		if err != nil {
			t.Fatal(err)
		}
		shared[bin] = fi
	}

	w := newRCWorld(t, e, dolt, rcWorldOptions{Control: "fleet = true\n"})
	gh, forge := w.gh, w.forge
	s := w.start(seamLotanVersion)

	// The worker: a worker-mode loop of org/app on this hub that follows it.
	workerToken := filepath.Join(e.Root, "worker.token")
	writeFile(t, workerToken, mintWorkerToken(t, s, "w1", hubRepoName)+"\n", 0o600)
	hubLoop{e: e, Address: s.Addr, TokenFile: workerToken, Worker: true, Dolt: dolt}.configure()
	cfg := filepath.Join(e.Home, ".lotan", "config.toml")
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, cfg, string(b)+"\n[update]\nfollow = \"hub\"\n", 0o600)
	// configure committed the worker's tracker identity to main.
	gh.setMain(e.Git("rev-parse", "main"))

	featSHA := w.featureBranch("feat/widget", "docs/widget.md")
	rolloutMerge := w.commitRollout("v0.21.0")
	relSHA, fluxSHA := fmt.Sprintf("%040x", 0x03000030), fmt.Sprintf("%040x", 0x03000005)
	assetSHA := fmt.Sprintf("%040x", 0x03000040)
	gh.add(forgePR{Number: 21, Title: "feat: ship the widget", Ref: "feat/widget", SHA: featSHA, Files: []string{"docs/widget.md"}})
	gh.add(releasePR(30, "0.21.0", relSHA))
	// The repository's asset pull request for 0.21.0, on the
	// lotan/update-assets-<version> branch the hub's asset gate recognizes.
	gh.add(forgePR{Number: 40, Title: "chore(lotan): update repo assets to " + seamLotanNextVersion, Ref: "lotan/update-assets-" + seamLotanNextVersion,
		SHA: assetSHA, Files: []string{".lotan/adapters/lifecycle.toml"}})
	forge.gitops.add(fluxPR(5, "v0.21.0", fluxSHA, rolloutMerge))
	forge.setFile(fluxSHA, rolloutFile("v0.21.0"))

	// The loop's own tick interval: a step reads the repository with three git
	// processes, so a shorter one only burns CPU (the leg takes no less time).
	// Shorten the hub reconnect backoff so hub restart does not stall on
	// production exponential backoff, and skip the redundant 342-file
	// user-asset reconciliation on each binary swap/rollback (this scenario
	// verifies fleet-target upgrade, asset-PR gating, and rollback holds).
	e.Setenv(seamEnvFollowInterval, "200ms")
	e.Setenv(seamEnvHubBackoff, "50ms")
	e.Setenv(seamEnvSkipAssetReconcile, "1")
	e.Start("lotan loop (worker, follow = hub)", e.Repo, host, "loop", "--interval", "0.2")
	workerAt(t, s, seamLotanVersion)

	run := w.approvedRun("plan-follow", "0.21.0", "feat: ship the widget", map[string]any{
		"items": []map[string]any{{"pr": 21, "coupling": "none"}}, "databaseRollback": "proven", "earlyHostGroup": "default",
	})
	WaitFor(t, hubWait, "the run to merge #21 and reach qualification", func() bool { return w.readRun(run).State == hubstore.ReleaseRunQualifying })
	w.qualify(run, relSHA, "v0.21.0-rc.1")
	w.release(30, "0.21.0")
	w.waitRollout(run, "0.21.0")

	// Asset updates wait for the repository's workers.
	mergeAssets := func() (int, []byte) {
		return hubCall(t, w.s, http.MethodPost, hubRepoPath+"/prs/40/merge", w.s.Token, map[string]string{"headSha": assetSHA})
	}
	if code, body := mergeAssets(); code != http.StatusConflict || gateError(body) != "asset-workers-behind" {
		t.Fatalf("merge the asset PR for 0.21.0 while the worker runs 0.20.0 = %d %s; want 409 asset-workers-behind", code, body)
	}

	// The hub runs 0.21.0: the verified rollout gives the early host group
	// the version, and the worker follows it up.
	s = w.restart(seamLotanNextVersion)
	var gen uint32
	WaitFor(t, hubWait, "the early host group's fleet target", func() bool {
		doc := w.readRun(run)
		gen = doc.step("soak").Detail.EarlyGeneration
		return doc.soaking() && gen > 0
	})
	workerAt(t, s, seamLotanNextVersion)
	// Settled: the worker on the new binary takes work again.
	var st update.FollowState
	WaitFor(t, hubWait, "the host to settle the update", func() bool {
		st = hostFollow(t, e)
		return st.Settled != 0 && st.Settled == st.Target.Generation
	})
	if st.Target.Version != seamLotanNextVersion || st.Target.Rollback || !st.Target.Early || st.Target.Generation != gen || st.Applied != gen {
		t.Fatalf("host fleet target after the update = %+v; want the early %s target of generation %d applied", st, seamLotanNextVersion, gen)
	}
	if code, body := mergeAssets(); code != http.StatusOK {
		t.Fatalf("merge the asset PR for 0.21.0 once the worker runs it = %d %s; want 200", code, body)
	}

	// A failed soak: the run rolls back, and the early host group with it.
	w.passRollback(w.failSoak(run))
	WaitFor(t, hubWait, "the early host group's rollback target", func() bool {
		return w.readRun(run).step("rollback").Detail.RolloutMergeSHA != ""
	})
	workerAt(t, s, seamLotanVersion)
	st = hostFollow(t, e)
	if st.Target.Version != seamLotanVersion || !st.Target.Rollback || st.Target.Generation <= gen || st.Applied != st.Target.Generation || st.Failed != 0 {
		t.Fatalf("host fleet target after the rollback = %+v; want the %s rollback above generation %d applied", st, seamLotanVersion, gen)
	}
	// The host's rollback hold ($XDG_STATE_HOME/lotan/rollback/hold.json).
	var hold update.RollbackHold
	if b, err := os.ReadFile(filepath.Join(e.Home, ".local", "state", "lotan", "rollback", "hold.json")); err != nil || json.Unmarshal(b, &hold) != nil ||
		hold.BlockedVersion != seamLotanNextVersion || hold.FailedRollback {
		t.Fatalf("host rollback hold = %+v (%v); want %s blocked after a healthy rollback", hold, err, seamLotanNextVersion)
	}
	if res := e.Run(ctx, e.Repo, host, "--version"); strings.TrimSpace(res.Stdout) != seamLotanVersion {
		t.Fatalf("the worker's lotan reports %q after the rollback; want %s", res.Stdout, seamLotanVersion)
	}
	for bin, before := range shared {
		if fi, err := os.Stat(bin); err != nil || fi.Size() != before.Size() || !fi.ModTime().Equal(before.ModTime()) {
			t.Fatalf("the shared %s changed during the leg", bin)
		}
	}
	var ghState GhState
	e.ReadShimState("gh", &ghState)
	for _, c := range ghState.Calls {
		if len(c.Args) < 2 || c.Args[0] != "release" {
			t.Errorf("gh %v: want only the host's release list and download", c.Args)
		}
	}
	if merges := mergedPRs(gh); !slices.Equal(merges, []string{"21", "30", "40"}) {
		t.Errorf("org/app merges = %v; want #21, #30 and the asset PR #40", merges)
	}
}

// planCardLeg is the release control leg of IT-HUB-12: under
// release_pr_merge = "human", the approved plan of a release run is the
// authority for its minor Release Please pull request, which the hub merges
// at the qualified head with no release-pr-merge card, auditing the plan;
// the run of a major version still opens the card and merges nothing until
// a person approves it.
func planCardLeg(t *testing.T) {
	e := NewEnv(t)
	// Poisoned: the hub must never run gh.
	e.InstallShim("gh", &GhState{})
	dolt := StartDolt(t)
	w := newRCWorld(t, e, dolt, rcWorldOptions{ReleasePRMerge: "human"})
	gh := w.gh
	widget := w.featureBranch("feat/widget", "docs/widget.md")
	gadget := w.featureBranch("feat/gadget", "docs/gadget.md")
	minorSHA, majorSHA := fmt.Sprintf("%040x", 0x12000030), fmt.Sprintf("%040x", 0x12000031)
	gh.add(forgePR{Number: 21, Title: "feat: ship the widget", Ref: "feat/widget", SHA: widget, Files: []string{"docs/widget.md"}})
	gh.add(forgePR{Number: 23, Title: "feat: ship the gadget", Ref: "feat/gadget", SHA: gadget, Files: []string{"docs/gadget.md"}})
	// pendingCI is release PR n of version whose checks still run.
	pendingCI := func(n int, version, sha string) forgePR {
		p := releasePR(n, version, sha)
		p.CI = "pending"
		return p
	}
	gh.add(pendingCI(30, "0.21.0", minorSHA))
	s := w.start("0.20.0")
	// qualified waits for p's run to qualify and qualifies head.
	qualified := func(p rcPlan, head, rcTag string, extra ...map[string]any) {
		t.Helper()
		WaitFor(t, hubWait, "run "+p.RunID+" to reach qualification", func() bool { return w.readRun(p).State == hubstore.ReleaseRunQualifying })
		w.qualify(p, head, rcTag, extra...)
	}
	// greenOnceReleasing turns release PR n's checks green once p's run
	// releases, so the hub first sees it ready as the run's release PR: the
	// release PR pass reads the plan before it lists the pull requests, so
	// once the release step runs, a pass already under way must finish (the
	// list-poll barrier) before the checks turn green.
	greenOnceReleasing := func(p rcPlan, n int) {
		t.Helper()
		WaitFor(t, hubWait, "run "+p.RunID+"'s release step to run", func() bool {
			d := w.readRun(p)
			st := d.step("release").Status
			return d.State == hubstore.ReleaseRunReleasing && (st == hubstore.ReleaseStepRunning || st == hubstore.ReleaseStepDispatched)
		})
		polls := gh.count("GET /repos/org/app/pulls")
		WaitFor(t, hubWait, "the release PR pass to see run "+p.RunID+"'s release step", func() bool {
			return gh.count("GET /repos/org/app/pulls") >= polls+3
		})
		gh.edit(t, n, func(p *forgePR) { p.CI = "success" })
	}

	// The minor release: the plan's authority replaces the card.
	minor := w.approvedRun("plan-minor", "0.21.0", "feat: ship the widget", map[string]any{"items": []map[string]any{{"pr": 21, "coupling": "none"}}, "databaseRollback": "proven"})
	qualified(minor, minorSHA, "v0.21.0-rc.1")
	greenOnceReleasing(minor, 30)
	w.releaseMerge(30)
	if cards := w.cards("release-pr-merge", ""); len(cards) != 0 {
		t.Fatalf("release-pr-merge cards = %+v; want none: the approved plan merges its minor release PR", cards)
	}
	if !slices.ContainsFunc(gateAudit(t, s, "release_pr.merge"), func(r gateAuditRow) bool {
		var d struct {
			Authority string `json:"authority"`
			PlanID    string `json:"plan_id"`
		}
		return r.Target == "#30" && r.Outcome == "ok" && json.Unmarshal(r.Detail, &d) == nil && d.Authority == "release-plan" && d.PlanID == minor.PlanID
	}) {
		t.Fatalf("release_pr.merge audit = %+v; want #30 merged on the authority of %s", gateAudit(t, s, "release_pr.merge"), minor.PlanID)
	}
	if code, body := hubCall(t, s, http.MethodPost, minor.RunPath+"/cancel", s.Token, map[string]any{"reason": "the next plan is a major release"}); code != http.StatusOK {
		t.Fatalf("cancel run %s = %d %s; want 200", minor.RunID, code, body)
	}

	// The major release: its run still asks a person.
	gh.add(pendingCI(31, "1.0.0", majorSHA))
	major := w.approvedRun("plan-major", "1.0.0", "feat!: ship the gadget, dropping the v0 API", map[string]any{"items": []map[string]any{{"pr": 23, "coupling": "none"}}, "databaseRollback": "proven"})
	// The breaking plan is solo: its RC is staged, and a person promotes it
	// before its run releases.
	qualified(major, majorSHA, "v1.0.0-rc.1", map[string]any{"stagingStatus": "passed"})
	var promote string
	WaitFor(t, hubWait, "the release-promote card of "+major.PlanID, func() bool {
		cards := w.cards("release-promote", "pending")
		if len(cards) == 1 {
			promote = cards[0].ApprovalID
		}
		return promote != ""
	})
	if code, body := w.decide(promote); code != http.StatusOK {
		t.Fatalf("promote %s = %d %s; want 200", major.PlanID, code, body)
	}
	greenOnceReleasing(major, 31)
	card := w.waitCard("release-pr-merge", "#31")
	if merges := mergedPRs(gh); !slices.Equal(merges, []string{"21", "30", "23"}) {
		t.Fatalf("org/app merges = %v; want #21, #30 and #23, and not the major #31 before its card is decided", merges)
	}
	if d := w.readRun(major); d.State != hubstore.ReleaseRunReleasing || d.step("release").Status == hubstore.ReleaseStepSucceeded {
		t.Fatalf("major run = %s, release step %+v; want it releasing, waiting for card %s", d.State, d.step("release"), card)
	}
}
