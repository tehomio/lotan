package hubclient

import (
	"crypto/sha256"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/hubpb"
)

// @spec-ref: openspec/specs/lotan/bench/spec.md#Read-Only Hub Inspection Relay & UI
func TestBenchRelayReadsSnapshotsAndStoreReadOnly(t *testing.T) {
	f := newFixture(t)
	addr := startHub(t)
	base := "http://" + addr
	f.run(addr, nil)
	api := base + "/api/v1/clients/" + f.connected(base) + "/benchmarks"
	get := func(path string, into proto.Message) int {
		t.Helper()
		code, body := call(t, "GET", api+path, "")
		if code == http.StatusOK {
			if err := protojson.Unmarshal([]byte(body), into); err != nil {
				t.Fatalf("%s: %v in %s", path, err, body)
			}
		}
		return code
	}

	// No snapshots directory and no bench.sqlite: empty lists, nothing created.
	var list hubpb.BenchListResult
	if code := get("", &list); code != http.StatusOK || len(list.GetSnapshots()) != 0 || len(list.GetRuns()) != 0 {
		t.Fatalf("empty repo list = %d %v", code, &list)
	}
	if _, err := os.Stat(bench.StorePath(f.cfg.StateDir)); !os.IsNotExist(err) {
		t.Fatalf("listing created bench.sqlite: %v", err)
	}

	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	storeFakeBenchRun(t, f.cfg.StateDir, fakeBenchRun("run-a", "golden", t0, 1))
	storeFakeBenchRun(t, f.cfg.StateDir, fakeBenchRun("run-b", "golden", t0.Add(time.Hour), 2))
	storeFakeBenchRun(t, f.cfg.StateDir, fakeBenchRun("run-other", "other", t0.Add(2*time.Hour), 2))
	writeFakeBenchSnapshot(t, f.cfg.RepoRoot, "baseline-1", fakeBenchRun("snap-src", "golden", t0.Add(-time.Hour), 1))
	if err := os.WriteFile(f.cfg.RepoRoot+"/"+benchSnapshotsDir+"/broken.json", []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	dbBefore := dbDigest(t, f.cfg.StateDir)

	list.Reset()
	if code := get("?limit=2", &list); code != http.StatusOK || len(list.GetSnapshots()) != 1 ||
		list.GetSnapshots()[0].GetId() != "baseline-1" || list.GetSnapshots()[0].GetHarnessVersion() != "1.11.0" {
		t.Fatalf("snapshots = %d %v", code, &list)
	}
	if runs := list.GetRuns(); len(runs) != 2 || runs[0].GetId() != "run-other" || runs[1].GetId() != "run-b" ||
		runs[0].GetSource() != "run" || runs[0].GetHarnessVersion() != "1.11.0" {
		t.Fatalf("runs = %v, want the two newest, newest first", runs)
	}

	for _, tc := range []struct{ path, source, status string }{
		{"/runs/run-a?kind=run", "run", "complete"},
		{"/runs/run-a", "run", "complete"},
		{"/runs/baseline-1?kind=snapshot", "snapshot", ""},
		{"/runs/baseline-1", "snapshot", ""},
	} {
		var d hubpb.BenchRunDetail
		if code := get(tc.path, &d); code != http.StatusOK || d.GetSummary().GetSource() != tc.source ||
			d.GetSummary().GetStatus() != tc.status || d.GetSummary().GetHarnessVersion() != "1.11.0" {
			t.Fatalf("%s = %d %v", tc.path, code, &d)
		}
		if len(d.GetArms()) != 2 || len(d.GetTasks()) != 4 || d.GetArms()[0].GetArm() != "bare" || d.GetArms()[0].GetUsdKnown() || !d.GetArms()[1].GetUsdKnown() {
			t.Fatalf("%s detail = %v", tc.path, &d)
		}
		bare, full := d.GetArms()[0], d.GetArms()[1]
		if !bare.GetMedianKnown() || bare.GetMedianTokens() != 95 || bare.GetCostPerPassKnown() || bare.GetEfficiencyKnown() {
			t.Fatalf("%s bare arm = %v", tc.path, bare)
		}
		if !full.GetMedianKnown() || full.GetMedianTokens() != 90 || full.GetMedianUsd() != 0.009 ||
			!full.GetCostPerPassKnown() || full.GetCostPerPassUsd() != 0.02 ||
			!full.GetEfficiencyKnown() || full.GetEfficiencyPassRate() != 0.75 {
			t.Fatalf("%s full arm = %v", tc.path, full)
		}
		for _, tm := range d.GetTasks() {
			if !tm.GetMedianKnown() || tm.GetMedianTokens() != 100 || (tm.GetUsdKnown() && tm.GetMedianUsd() != 0.01) {
				t.Fatalf("%s task metric = %v", tc.path, tm)
			}
		}
	}

	var cmp hubpb.BenchCompareResult
	if code := get("/compare?base=baseline-1&head=run-b", &cmp); code != http.StatusOK || cmp.GetBaseId() != "baseline-1" || cmp.GetHeadId() != "run-b" ||
		cmp.GetVerdict() == "" || cmp.GetWins() != 1 || len(cmp.GetArmDeltas()) != 2 || len(cmp.GetTaskDeltas()) == 0 ||
		cmp.GetBaseDatasetVersion() != "1" || cmp.GetHeadDatasetVersion() != "1" || cmp.GetWarning() != "" {
		t.Fatalf("compare = %d %v", code, &cmp)
	}
	for _, ad := range cmp.GetArmDeltas() {
		if !ad.GetMedianKnown() {
			t.Fatalf("arm delta %s median_known = false", ad.GetArm())
		}
	}
	if cmp.GetSignTestP() <= 0 || cmp.GetSignTestP() > 1 {
		t.Fatalf("sign_test_p = %v", cmp.GetSignTestP())
	}

	for path, want := range map[string]int{
		"/runs/ghost":                              http.StatusNotFound,
		"/runs/baseline-1?kind=run":                http.StatusNotFound,
		"/runs/run-a?kind=snapshot":                http.StatusNotFound,
		"/compare?base=run-a&head=ghost":           http.StatusNotFound,
		"/compare?base=run-a&head=run-other":       http.StatusBadRequest, // different datasets
		"/compare?base=ghost&head=run-b":           http.StatusNotFound,
		"/compare?base=run-a&head=baseline-1":      http.StatusOK,
		"/runs/..%2f..%2fbaseline-1?kind=snapshot": http.StatusNotFound,
	} {
		if code, body := call(t, "GET", api+path, ""); code != want {
			t.Errorf("GET %s = %d %s, want %d", path, code, body, want)
		}
	}

	if dbDigest(t, f.cfg.StateDir) != dbBefore {
		t.Fatal("reading benchmarks modified bench.sqlite")
	}
}

func TestBenchCompareGuardrailsAndVersionMismatch(t *testing.T) {
	f := newFixture(t)
	addr := startHub(t)
	base := "http://" + addr
	f.run(addr, nil)
	api := base + "/api/v1/clients/" + f.connected(base) + "/benchmarks"
	getCompare := func(query string) (int, *hubpb.BenchCompareResult) {
		t.Helper()
		code, body := call(t, "GET", api+"/compare?"+query, "")
		cmp := &hubpb.BenchCompareResult{}
		if code == http.StatusOK {
			if err := protojson.Unmarshal([]byte(body), cmp); err != nil {
				t.Fatalf("%s: %v in %s", query, err, body)
			}
		}
		return code, cmp
	}

	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	storeFakeBenchRun(t, f.cfg.StateDir, fakeBenchRun("run-v1", "golden", t0, 1))
	headSameVer := fakeBenchRun("run-v1-head", "golden", t0.Add(time.Hour), 2)
	storeFakeBenchRun(t, f.cfg.StateDir, headSameVer)
	headDiffVer := fakeBenchRun("run-v2", "golden", t0.Add(2*time.Hour), 2)
	headDiffVer.DatasetVersion = "2"
	storeFakeBenchRun(t, f.cfg.StateDir, headDiffVer)
	headLowCache := fakeBenchRun("run-v1-low-cache", "golden", t0.Add(3*time.Hour), 2)
	headLowCache.Arms[0].MeanCacheHitRatio = 0.2
	storeFakeBenchRun(t, f.cfg.StateDir, headLowCache)

	// Dataset version mismatch is refused unless allow_version_mismatch is true.
	if code, _ := getCompare("base=run-v1&head=run-v2"); code != http.StatusBadRequest {
		t.Fatalf("version mismatch without flag = %d, want 400", code)
	}
	code, cmp := getCompare("base=run-v1&head=run-v2&allow_version_mismatch=true")
	if code != http.StatusOK || cmp.GetBaseDatasetVersion() != "1" || cmp.GetHeadDatasetVersion() != "2" || cmp.GetWarning() == "" {
		t.Fatalf("version mismatch with flag = %d %v", code, cmp)
	}

	// Without bench.toml, default guardrails apply (min_cache_hit_ratio=0.25).
	code, cmp = getCompare("base=run-v1&head=run-v1-low-cache")
	if code != http.StatusOK || cmp.GetVerdict() != "revise" || !strings.Contains(cmp.GetVerdictReason(), "min_cache_hit_ratio 0.25") {
		t.Fatalf("default guardrails = %d verdict=%q reason=%q, want revise for min_cache_hit_ratio 0.25", code, cmp.GetVerdict(), cmp.GetVerdictReason())
	}

	// A golden bench.toml with a different dataset_id falls back to default guardrails.
	writeFakeBenchManifest(t, f.cfg.RepoRoot, "other", 0.9)
	code, cmp = getCompare("base=run-v1&head=run-v1-head")
	if code != http.StatusOK || cmp.GetVerdict() == "revise" {
		t.Fatalf("mismatched manifest dataset_id = %d verdict=%q reason=%q", code, cmp.GetVerdict(), cmp.GetVerdictReason())
	}

	// A golden bench.toml with matching dataset_id enforces its stricter guardrail.
	writeFakeBenchManifest(t, f.cfg.RepoRoot, "golden", 0.9)
	code, cmp = getCompare("base=run-v1&head=run-v1-head")
	if code != http.StatusOK || cmp.GetVerdict() != "revise" || !strings.Contains(cmp.GetVerdictReason(), "min_cache_hit_ratio 0.9") {
		t.Fatalf("matching manifest guardrails = %d verdict=%q reason=%q, want revise for min_cache_hit_ratio 0.9", code, cmp.GetVerdict(), cmp.GetVerdictReason())
	}
}

func dbDigest(t *testing.T, stateDir string) [sha256.Size]byte {
	t.Helper()
	b, err := os.ReadFile(bench.StorePath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}
