package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/telemetry"
)

func claimedPath(journal string) string {
	return filepath.Join(filepath.Dir(journal), usageClaimedFileName)
}

func TestClaimUsageFileMissingIsNotExistAndCreatesNothing(t *testing.T) {
	j := journalPath(t)
	_, err := ClaimUsageFile(j)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Lstat(claimedPath(j)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("claimed file exists after a miss (err=%v)", err)
	}
}

func TestClaimUsageFileMovesTheFileAndClaimsOnce(t *testing.T) {
	j := journalPath(t)
	if err := os.WriteFile(UsageFilePath(j), []byte(`{"persona":"p","input_tokens":9007199254740993}`), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := ClaimUsageFile(j)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := data["input_tokens"].(json.Number); !ok || n.String() != "9007199254740993" {
		t.Fatalf("input_tokens = %#v, want exact json.Number", data["input_tokens"])
	}
	if _, err := os.Lstat(UsageFilePath(j)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("worker-usage.json survives the claim (err=%v)", err)
	}
	if _, err := os.Lstat(claimedPath(j)); err != nil {
		t.Fatalf("claimed file missing: %v", err)
	}
	if _, err := ClaimUsageFile(j); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("second claim err = %v, want fs.ErrNotExist", err)
	}
}

func TestClaimUsageFileSymlinkIsClaimedAndRefused(t *testing.T) {
	j := journalPath(t)
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, []byte(`{"persona":"p"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, UsageFilePath(j)); err != nil {
		t.Fatal(err)
	}
	_, err := ClaimUsageFile(j)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want a non-NotExist refusal", err)
	}
	if body, rerr := os.ReadFile(target); rerr != nil || string(body) != `{"persona":"p"}` {
		t.Fatalf("symlink target disturbed: %q %v", body, rerr)
	}
	if _, err := os.Lstat(UsageFilePath(j)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("symlink still at worker-usage.json (err=%v)", err)
	}
}

func TestClaimUsageFileUnusableFilesAreStillClaimed(t *testing.T) {
	for name, body := range map[string]string{
		"oversized":  paddedObject(usageFileMaxSize + 1),
		"not-object": `[1,2]`,
	} {
		t.Run(name, func(t *testing.T) {
			j := journalPath(t)
			if err := os.WriteFile(UsageFilePath(j), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := ClaimUsageFile(j)
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("err = %v, want a non-NotExist error", err)
			}
			if _, err := os.Lstat(UsageFilePath(j)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("worker-usage.json not claimed (err=%v)", err)
			}
		})
	}
}

func TestFoldUsageAfterAnotherPartyClaimedAppendsNothing(t *testing.T) {
	j := journalPath(t)
	if err := os.WriteFile(UsageFilePath(j), []byte(`{"persona":"p"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimUsageFile(j); err != nil {
		t.Fatal(err)
	}
	var errw bytes.Buffer
	foldUsage(&errw, Options{RunID: "r", JournalFile: j, SpawnToken: "abcd1234"}, frozen)
	if errw.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", errw.String())
	}
	for _, r := range readJournal(t, j) {
		if r.Event == telemetry.WorkerUsageEvent {
			t.Fatalf("worker.usage appended after a prior claim: %+v", r)
		}
	}
}

// foldUsage must CLAIM the file (leave worker-usage.folded.json, no
// worker-usage.json), so a later claimant — a reaping scheduler — finds none.
func TestFoldUsageClaimsTheFile(t *testing.T) {
	j := journalPath(t)
	if err := os.WriteFile(UsageFilePath(j), []byte(`{"persona":"p"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var errw bytes.Buffer
	foldUsage(&errw, Options{RunID: "r", JournalFile: j, SpawnToken: "abcd1234"}, frozen)
	if _, err := os.Lstat(UsageFilePath(j)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("worker-usage.json still present (err=%v)", err)
	}
	if _, err := os.Lstat(claimedPath(j)); err != nil {
		t.Fatalf("worker-usage.folded.json missing: %v", err)
	}
	if _, err := ClaimUsageFile(j); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("second claim err = %v, want fs.ErrNotExist", err)
	}
	n := 0
	for _, r := range readJournal(t, j) {
		if r.Event == telemetry.WorkerUsageEvent {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("worker.usage = %d, want 1", n)
	}
}

// harnessUsageFixture is the usage-format fixture the Lotan harness tests own;
// it is read in place, never copied or edited.
const harnessUsageFixture = "../../.shachar/harness/lotan/test/testdata/worker-usage.json"

// decodeObject decodes a JSON object into the plain types journal.Read yields.
func decodeObject(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatal(err)
	}
	return obj
}

// assertSameJSON compares two decoded values by their canonical JSON (sorted
// keys), so json.Number from the journal reader equals float64 from Unmarshal.
func assertSameJSON(t *testing.T, what string, got, want any) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s differ\n got:  %s\n want: %s", what, gotJSON, wantJSON)
	}
}

// foldedUsageData writes body as the run's usage file, runs the fold and
// returns the one worker.usage event's data.
func foldedUsageData(t *testing.T, j string, body []byte) map[string]any {
	t.Helper()
	if err := os.WriteFile(UsageFilePath(j), body, 0o600); err != nil {
		t.Fatal(err)
	}
	var errw bytes.Buffer
	foldUsage(&errw, Options{RunID: "r", JournalFile: j, SpawnToken: "abcd1234"}, frozen)
	if errw.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", errw.String())
	}
	usage := usageRecords(readJournal(t, j))
	if len(usage) != 1 {
		t.Fatalf("worker.usage records = %d, want 1", len(usage))
	}
	return usage[0].Data
}

// The fold carries every key of the harness usage file verbatim: harness, the
// steps rows, and each subagent's provider, model, effort, token fields and
// complete flag — an absent field stays absent, nothing is summed or filtered.
func TestFoldUsageCarriesTheHarnessUsageFixtureVerbatim(t *testing.T) {
	body, err := os.ReadFile(harnessUsageFixture)
	if err != nil {
		t.Fatal(err)
	}
	j := journalPath(t)
	got := foldedUsageData(t, j, body)

	want := decodeObject(t, body)
	want["spawn"] = "abcd1234"
	assertSameJSON(t, "worker.usage data vs the fixture", got, want)
	rows, ok := got["subagents"].([]any)
	if !ok || len(rows) != 4 {
		t.Fatalf("subagents = %#v, want 4 rows", got["subagents"])
	}
	if _, present := rows[0].(map[string]any)["reasoning_tokens"]; present {
		t.Error("the incomplete row's absent reasoning_tokens was filled in")
	}
	claimed, err := os.ReadFile(claimedPath(j))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(claimed, body) {
		t.Error("worker-usage.folded.json differs from the usage file the agent wrote")
	}
}

// A usage file from before the harness, steps and complete fields yields the
// event it always yielded: its own keys plus the wrapper's spawn token, and
// none of the new fields.
func TestFoldUsageLegacyFileYieldsTheUnchangedEvent(t *testing.T) {
	legacy := `{"persona":"p","input_tokens":5,"subagents":[{"persona":"s","count":2,"input_tokens":1}]}`
	got := foldedUsageData(t, journalPath(t), []byte(legacy))

	want := decodeObject(t, []byte(legacy))
	want["spawn"] = "abcd1234"
	assertSameJSON(t, "legacy worker.usage data", got, want)
	for _, key := range []string{"harness", "steps"} {
		if _, present := got[key]; present {
			t.Errorf("legacy event gained %q", key)
		}
	}
}
