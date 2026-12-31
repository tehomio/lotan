package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/disk"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worktreesweep"
)

const gib = 1 << 30

func diskMount(roles []string, path string, availGiB, totalGiB uint64) disk.MountInfo {
	return disk.MountInfo{
		Role: roles[0], Roles: roles, Path: path, Device: 1,
		TotalBytes: totalGiB * gib, AvailBytes: availGiB * gib, FreeBytes: availGiB * gib,
		TotalInodes: 1000, FreeInodes: 900, InodesMeasured: true,
	}
}

func diskInspectReport() disk.InspectReport {
	mount := diskMount([]string{"repo", "state"}, "/work", 100, 500)
	return disk.InspectReport{
		Schema: disk.InspectSchema,
		Mounts: []disk.MountInfo{mount},
		Decision: disk.PolicyDecision{Tier: disk.TierOK, Mounts: []disk.MountEval{
			{Mount: mount},
		}},
		Categories: []disk.CategoryReport{
			{Category: disk.CategoryWorktree, BytesBefore: 3 * gib},
			{Category: disk.CategoryGoCache, Path: "/home/u/.cache/go-build", BytesBefore: 12 * gib},
			{Category: disk.CategoryBench, Skipped: true, SkipReason: "not present"},
		},
	}
}

func diskGCReport(applied bool) disk.GCReport {
	mount := diskMount([]string{"repo"}, "/work", 40, 500)
	after := disk.PolicyDecision{Tier: disk.TierSoft, SoftPressure: true, Mounts: []disk.MountEval{{Mount: mount, SoftTriggered: true}}}
	return disk.GCReport{
		Schema: disk.GCSchema, Applied: applied, Tier: "soft", After: after,
		Categories: []disk.CategoryReport{
			{Category: disk.CategoryGoCache, BytesBefore: 12 * gib, BytesAfter: 7 * gib, ReclaimedBytes: 5 * gib, ItemsRemoved: 40},
		},
		TotalReclaimedBytes: 5 * gib,
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#`lotan disk` reports disk breakdown and runs manual reclaim
func TestDiskReportsJSONAndTextWithoutReclaiming(t *testing.T) {
	globals := diskArgs(t)
	fake := &fakeDiskEngine{inspect: diskInspectReport()}
	swapDiskEngine(t, fake)

	code, out, errs := runCapture(t, append(append([]string{}, globals...), "--json", "disk")...)
	if code != exitOK || errs != "" {
		t.Fatalf("disk --json code = %d, stderr %q", code, errs)
	}
	var doc struct {
		Schema     string `json:"schema"`
		Mounts     []any  `json:"mounts"`
		Categories []struct {
			Category    string `json:"category"`
			BytesBefore int64  `json:"bytes_before"`
		} `json:"categories"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	if doc.Schema != "lotan.disk/v1" || len(doc.Mounts) != 1 || len(doc.Categories) != 3 || doc.Categories[1].BytesBefore != 12*gib {
		t.Fatalf("document = %+v, want the lotan.disk/v1 report", doc)
	}

	// Without --json the text rendering names what it measured.
	code, out, errs = runCapture(t, append(append([]string{}, globals...), "disk")...)
	if code != exitOK || errs != "" {
		t.Fatalf("disk code = %d, stderr %q", code, errs)
	}
	for _, want := range []string{"repo+state", "100.0 GiB free of 500.0 GiB", "hold: none", "gocache", "12.0 GiB", "(skipped: not present)"} {
		if !strings.Contains(out, want) {
			t.Errorf("text rendering lacks %q:\n%s", want, out)
		}
	}
	if len(fake.gcCalls) != 0 {
		t.Fatalf("disk ran GC %v, want a read-only report", fake.gcCalls)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#`lotan disk` reports disk breakdown and runs manual reclaim
func TestDiskGCPlansUnlessApplied(t *testing.T) {
	globals := diskArgs(t)
	fake := &fakeDiskEngine{gc: diskGCReport(false)}
	swapDiskEngine(t, fake)

	code, out, errs := runCapture(t, append(append([]string{}, globals...), "disk", "gc")...)
	if code != exitOK || errs != "" {
		t.Fatalf("disk gc code = %d, stderr %q", code, errs)
	}
	for _, want := range []string{"planned (no --apply", "total reclaimable: 5.0 GiB", "soft warning"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan rendering lacks %q:\n%s", want, out)
		}
	}

	fake.gc = diskGCReport(true)
	code, out, errs = runCapture(t, append(append([]string{}, globals...), "disk", "gc", "--apply", "--json")...)
	if code != exitOK || errs != "" {
		t.Fatalf("disk gc --apply --json code = %d, stderr %q", code, errs)
	}
	var doc struct {
		Schema    string `json:"schema"`
		Applied   bool   `json:"applied"`
		Reclaimed int64  `json:"total_reclaimed_bytes"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, out)
	}
	if doc.Schema != "lotan.disk.gc/v1" || !doc.Applied || doc.Reclaimed != 5*gib {
		t.Fatalf("document = %+v, want the applied lotan.disk.gc/v1 report", doc)
	}
	if len(fake.gcCalls) != 2 || fake.gcCalls[0].Apply || !fake.gcCalls[1].Apply {
		t.Fatalf("GC calls = %+v, want a plan then an apply", fake.gcCalls)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#`lotan disk` reports disk breakdown and runs manual reclaim
func TestDiskGCExitsNonZeroWhenAReclaimActionFails(t *testing.T) {
	globals := diskArgs(t)
	failed := diskGCReport(true)
	failed.Errors = []string{"artifact strip: remove /w/target: permission denied"}
	fake := &fakeDiskEngine{gc: failed, gcErr: errors.New("artifact strip: remove /w/target: permission denied")}
	swapDiskEngine(t, fake)

	code, out, errs := runCapture(t, append(append([]string{}, globals...), "disk", "gc", "--apply")...)
	if code != 2 {
		t.Fatalf("code = %d, want 2", code)
	}
	if !strings.Contains(out, "error: artifact strip") || !strings.Contains(errs, "1 reclaim action(s) failed") {
		t.Fatalf("stdout %q stderr %q, want the report with the failure and a diagnostic", out, errs)
	}

	// With --json the document still reaches stdout and stderr stays clean.
	code, out, errs = runCapture(t, append(append([]string{}, globals...), "--json", "disk", "gc", "--apply")...)
	if code != 2 || errs != "" || !strings.Contains(out, `"errors"`) {
		t.Fatalf("--json: code %d stdout %q stderr %q, want exit 2 with the document and no stderr", code, out, errs)
	}
}

func TestDiskGCWithoutAReportFailsOnStderr(t *testing.T) {
	globals := diskArgs(t)
	swapDiskEngine(t, &fakeDiskEngine{gcErr: errors.New("disk: gc lock is held by another process"), inspectErr: errors.New("disk: probe repo: boom")})

	code, out, errs := runCapture(t, append(append([]string{}, globals...), "disk", "gc", "--apply")...)
	if code != exitError || out != "" || !strings.Contains(errs, "gc lock is held") {
		t.Fatalf("gc: code %d stdout %q stderr %q", code, out, errs)
	}
	code, out, errs = runCapture(t, append(append([]string{}, globals...), "disk")...)
	if code != exitError || out != "" || !strings.Contains(errs, "probe repo: boom") {
		t.Fatalf("inspect: code %d stdout %q stderr %q", code, out, errs)
	}
}

func TestDiskRefusesPositionalArguments(t *testing.T) {
	globals := diskArgs(t)
	swapDiskEngine(t, &fakeDiskEngine{})
	for _, argv := range [][]string{{"disk", "extra"}, {"disk", "gc", "extra"}, {"disk", "--apply"}} {
		if code, _, _ := runCapture(t, append(append([]string{}, globals...), argv...)...); code != exitUsage {
			t.Errorf("%v: code = %d, want %d", argv, code, exitUsage)
		}
	}
}

func TestDiskSweepHookMeasuresThenReapsWhatTheSweepPlans(t *testing.T) {
	tree := filepath.Join(t.TempDir(), "tevel-sched-a")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "big"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	plan := worktreesweep.Report{Entries: []worktreesweep.Entry{
		{Kind: worktreesweep.KindSchedulerTree, Path: tree, Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonMerged},
		{Kind: worktreesweep.KindHiddenRef, Path: "refs/lotan/reaped/old", Verdict: worktreesweep.VerdictReap, Reason: worktreesweep.ReasonRefExpired},
		{Kind: worktreesweep.KindSchedulerTree, Path: "/w/live", Verdict: worktreesweep.VerdictKeep, Reason: worktreesweep.ReasonLiveRun},
	}}
	applied := worktreesweep.Report{Entries: []worktreesweep.Entry{
		{Kind: worktreesweep.KindSchedulerTree, Path: tree, Verdict: worktreesweep.VerdictReap, Outcome: worktreesweep.OutcomeRemoved},
		{Kind: worktreesweep.KindHiddenRef, Path: "refs/lotan/reaped/old", Verdict: worktreesweep.VerdictReap, Outcome: worktreesweep.OutcomeRemoved},
	}}
	cfg := config.DefaultConfig(t.TempDir())

	dry := &fakeWorktreeSweeper{plan: plan, apply: applied}
	rep, err := diskSweepHook(&cfg, dry)(t.Context(), true)
	if err != nil || dry.applyCalls != 0 {
		t.Fatalf("dry run: err %v, Apply calls %d; want a plan only", err, dry.applyCalls)
	}
	if rep.Category != disk.CategoryWorktree || rep.BytesBefore != 2048 || rep.ReclaimedBytes != 2048 || rep.BytesAfter != 0 || rep.ItemsRemoved != 1 {
		t.Fatalf("dry-run report = %+v, want the one reapable tree (2048 B) counted, never the hidden ref", rep)
	}

	live := &fakeWorktreeSweeper{plan: plan, apply: applied}
	rep, err = diskSweepHook(&cfg, live)(t.Context(), false)
	if err != nil || live.applyCalls != 1 || rep.ReclaimedBytes != 2048 || rep.ItemsRemoved != 1 {
		t.Fatalf("apply: err %v, Apply calls %d, report %+v; want 2048 B reclaimed from one tree", err, live.applyCalls, rep)
	}

	applied.Entries[0].Outcome, applied.Entries[0].Err = worktreesweep.OutcomeFailed, "busy"
	failing := &fakeWorktreeSweeper{plan: plan, apply: applied}
	rep, err = diskSweepHook(&cfg, failing)(t.Context(), false)
	if err == nil || !strings.Contains(err.Error(), "busy") || rep.ReclaimedBytes != 0 {
		t.Fatalf("failed removal: err %v, report %+v; want an error naming the failure and nothing reclaimed", err, rep)
	}

	cfg.Worktree.SweepEnabled = false
	off := &fakeWorktreeSweeper{plan: plan}
	if rep, err = diskSweepHook(&cfg, off)(t.Context(), false); err != nil || !rep.Skipped || off.planCalls != 0 {
		t.Fatalf("sweep_enabled off: err %v, report %+v, Plan calls %d; want a skip that plans nothing", err, rep, off.planCalls)
	}
}

func TestDiskStripHookSkipsWhenStrippingIsOff(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.Worktree.StripArtifactsEnabled = false
	rep, err := diskStripHook(&cfg, store.New(cfg, nil))(t.Context(), false)
	if err != nil || !rep.Skipped || rep.Category != disk.CategoryArtifacts {
		t.Fatalf("report %+v, err %v; want a skipped artifacts category", rep, err)
	}
}

func TestDirectSchedulerWiresTheDiskHygiene(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	e := tickExecution{cfg: cfg, commandOptions: options{multiplexer: "herdr"}, session: "s", store: store.New(cfg, nil)}
	built, err := e.directScheduler(map[string]string{})
	if err != nil {
		t.Fatalf("directScheduler: %v", err)
	}
	if built.Disk == nil {
		t.Fatal("the one-shot tick's scheduler has no DiskHygiene wired")
	}
}

// diskArgs isolates the environment and returns the global options that point
// the command at a temp repo and state directory.
func diskArgs(t *testing.T) []string {
	t.Helper()
	_, globals := worktreesRepoArgs(t, minimalSchedulerTOML)
	return globals
}
