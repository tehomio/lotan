package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/update"
)

// TestUpdateRefusesAnUnsafeHome: `update` and `update --assets-only` with a
// HOME needing shell quoting exit 1, name the path and write nothing.
func TestUpdateRefusesAnUnsafeHome(t *testing.T) {
	home, outside := unsafeHomeEnv(t)
	wantUnsafeHomeRefused(t, home, outside, "--repo", outside, "update", "--assets-only")
	wantUnsafeHomeRefused(t, home, outside, "--repo", outside, "update")
}

// TestUpdateFailScrubsTerminalControls pins that updateFail scrubs the error text,
// which names filesystem-derived paths, as verify's does.
func TestUpdateFailScrubsTerminalControls(t *testing.T) {
	var b bytes.Buffer
	code := updateFail(&b, errors.New("bad \x1b]0;title\x07 path\x1b[31m"))
	if code != exitError {
		t.Errorf("code = %d, want exitError", code)
	}
	if strings.Contains(b.String(), "\x1b") || strings.Contains(b.String(), "\x07") {
		t.Errorf("updateFail output keeps control bytes: %q", b.String())
	}
	if !strings.HasPrefix(b.String(), config.Program+": update: ") || !strings.Contains(b.String(), "bad ") {
		t.Errorf("updateFail output = %q", b.String())
	}
}

func updateSetVersion(t *testing.T, v string) {
	t.Helper()
	old := version
	version = v
	t.Cleanup(func() { version = old })
}

func updateStub(t *testing.T, res update.Result, err error) *[]update.Request {
	t.Helper()
	var got []update.Request
	old := applyUpdate
	applyUpdate = func(r update.Request) (update.Result, error) { got = append(got, r); return res, err }
	t.Cleanup(func() { applyUpdate = old })
	return &got
}

func updateDecodeAssets(t *testing.T, s string) updateAssetsDocument {
	t.Helper()
	var d updateAssetsDocument
	if err := json.Unmarshal([]byte(s), &d); err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}
	return d
}

func TestUpdateAssetsOnlyRestoresMissingAndModified(t *testing.T) {
	repo, _ := verifyEnv(t)
	target := targetFor(t, repo, true)
	installPayload(t, target)
	entries, err := install.ExpectedEntries(target)
	if err != nil {
		t.Fatal(err)
	}
	missing, modified := entries[0].Path, entries[1].Path
	if err := os.Remove(target.Path(missing)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target.Path(modified), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	if code != exitOK {
		t.Fatalf("code %d stderr %q", code, errs)
	}
	d := updateDecodeAssets(t, out)
	if !d.Installed || !d.OK || len(d.Written) != 2 {
		t.Fatalf("doc %+v", d)
	}
	for _, e := range entries[:2] {
		b, err := os.ReadFile(target.Path(e.Path))
		if err != nil || !bytes.Equal(b, e.Content) {
			t.Errorf("%s not restored: %v", e.Path, err)
		}
	}
	if code, _, errs := runCapture(t, "--repo", repo, "verify"); code != exitOK {
		t.Fatalf("verify %d %q", code, errs)
	}
}

func TestUpdateAssetsOnlyEmptyScopeWritesNothing(t *testing.T) {
	repo, _ := verifyEnv(t)
	code, out, _ := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	d := updateDecodeAssets(t, out)
	if code != exitOK || d.Installed || !d.OK || d.Written == nil || d.Refused == nil || d.Unexpected == nil {
		t.Fatalf("code %d doc %+v", code, d)
	}
	raw := strings.Join(strings.Fields(out), "")
	for _, want := range []string{`"written":[]`, `"refused":[]`, `"unexpected":[]`} {
		if !strings.Contains(raw, want) {
			t.Errorf("raw output lacks %s: %q", want, out)
		}
	}
	if d.Root == "" {
		t.Errorf("empty root: %+v", d)
	}
	code, text, _ := runCapture(t, "--repo", repo, "update", "--assets-only")
	if code != exitOK || !strings.Contains(text, "installing is `init`'s job") {
		t.Fatalf("text %q", text)
	}
	if entries, _ := os.ReadDir(repo); len(entries) != 0 {
		t.Errorf("created %v", entries)
	}
}

func TestUpdateAssetsOnlyRefusesSymlinkedRoot(t *testing.T) {
	repo, _ := verifyEnv(t)
	target := targetFor(t, repo, true)
	installPayload(t, target)
	skills := target.Path(".lotan/skills")
	if err := os.RemoveAll(skills); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, skills); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	d := updateDecodeAssets(t, out)
	if code != update.ExitRefused || d.OK || len(d.Refused) == 0 {
		t.Fatalf("code %d doc %+v stderr %q", code, d, errs)
	}
	for _, r := range d.Refused {
		if !strings.Contains(r.Reason, "is a symlink") {
			t.Errorf("reason %q", r.Reason)
		}
		if !strings.Contains(filepath.ToSlash(r.Path), ".lotan/skills") {
			t.Errorf("refused path %q not under .lotan/skills", r.Path)
		}
	}
	if es, _ := os.ReadDir(outside); len(es) != 0 {
		t.Errorf("outside dir written: %v", es)
	}
}

func TestUpdateDevBuildRefuses(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "dev")
	got := updateStub(t, update.Result{}, nil)
	code, _, errs := runCapture(t, "--repo", repo, "update")
	if code != exitError || !strings.Contains(errs, "--assets-only") || len(*got) != 0 {
		t.Fatalf("code %d stderr %q calls %d", code, errs, len(*got))
	}
}

func TestUpdateForwardsRequest(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateGit(t, repo, "init", "--quiet", "-b", "main")
	updateSetVersion(t, "1.2.0")
	got := updateStub(t, update.Result{From: "1.2.0", To: "1.2.0"}, nil)
	runCapture(t, "--repo", repo, "--json", "update")
	runCapture(t, "--repo", repo, "update")
	if len(*got) != 2 {
		t.Fatalf("calls %d", len(*got))
	}
	if (*got)[1].JSON {
		t.Errorf("JSON=false not forwarded: %+v", (*got)[1])
	}
	r := (*got)[0]
	want := targetFor(t, repo, true)
	if r.Current != "1.2.0" || r.RepoRoot != targetFor(t, repo, false).Root || !r.JSON ||
		len(r.Targets) != 1 || r.Targets[0] != want || r.Channel != update.ChannelStable {
		t.Errorf("request %+v", r)
	}
}

func TestUpdateNotSwappedReconcilesInProcess(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.2.0")
	updateStub(t, update.Result{From: "1.2.0", To: "1.2.0", Exe: "/x"}, nil)
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update")
	if code != exitOK {
		t.Fatalf("code %d %q", code, errs)
	}
	var d updateDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil || d.Swapped || len(d.Assets) != 1 {
		t.Fatalf("doc %q: %v", out, err)
	}
	if a := updateDecodeAssets(t, string(d.Assets[0])); a.Installed {
		t.Errorf("assets %+v", a)
	}
	_, text, _ := runCapture(t, "--repo", repo, "update")
	if !strings.HasPrefix(text, "shachar 1.2.0 is current: no newer stable release is published\n") {
		t.Errorf("text %q", text)
	}
}

func TestUpdateSwappedReportsChildren(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.2.0")
	child := `{"scope":"repo","installed":true}` + "\n"
	res := update.Result{From: "1.2.0", To: "1.3.0", Exe: "/bin/shachar", Swapped: true,
		Assets: []update.AssetRun{{Stdout: child}}}
	updateStub(t, res, nil)
	code, out, _ := runCapture(t, "--repo", repo, "--json", "update")
	var d updateDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil || code != exitOK || !d.Swapped ||
		len(d.Assets) != 1 || !bytes.Contains(bytes.Join(bytes.Fields(d.Assets[0]), nil), []byte(`"installed":true`)) {
		t.Fatalf("code %d out %q err %v", code, out, err)
	}
	res.Assets = []update.AssetRun{{Stdout: "not json", Stderr: "bo\x1b]0;pwned\x07om\n", ExitCode: 1}}
	updateStub(t, res, nil)
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update")
	if code != exitDrift || !strings.Contains(errs, "bo]0;pwnedom") || strings.ContainsAny(errs, "\x1b\x07") || !strings.Contains(out, "null") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	code, text, _ := runCapture(t, "--repo", repo, "update")
	if code != exitDrift || !strings.Contains(text, "updated shachar 1.2.0 -> 1.3.0 at /bin/shachar\n") {
		t.Errorf("text %q", text)
	}
	res.Assets = []update.AssetRun{{Stdout: `{"scope":"repo","ok":false}` + "\n", ExitCode: 1}}
	updateStub(t, res, nil)
	code, out, _ = runCapture(t, "--repo", repo, "--json", "update")
	d = updateDocument{}
	if err := json.Unmarshal([]byte(out), &d); err != nil || code != exitDrift || len(d.Assets) != 1 ||
		!bytes.Contains(bytes.Join(bytes.Fields(d.Assets[0]), nil), []byte(`"ok":false`)) {
		t.Fatalf("code %d out %q err %v", code, out, err)
	}
	code, text, _ = runCapture(t, "--repo", repo, "update")
	if code != exitDrift || !strings.Contains(text, "note: a running loop with [reload] enabled") ||
		!strings.Contains(text, `{"scope":"repo","ok":false}`) {
		t.Errorf("text %q", text)
	}
	updateStub(t, update.Result{}, errors.New("offline"))
	if code, _, errs := runCapture(t, "--repo", repo, "update"); code != exitError || !strings.Contains(errs, "update: offline") {
		t.Fatalf("code %d %q", code, errs)
	}
}

func TestUpdateChildContract(t *testing.T) {
	repo, _ := verifyEnv(t)
	target := targetFor(t, repo, true)
	installPayload(t, target)
	argv := update.AssetsArgv("x", repo, target, true)[1:]
	code, out, errs := runCapture(t, argv...)
	if code != exitOK {
		t.Fatalf("code %d %q", code, errs)
	}
	if d := updateDecodeAssets(t, out); !d.Installed || d.Scope != string(target.Scope) || d.Root == "" {
		t.Errorf("doc %+v", d)
	}
	skills := target.Path(".lotan/skills")
	if err := os.RemoveAll(skills); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), skills); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runCapture(t, argv...)
	d := updateDecodeAssets(t, out)
	if code != update.ExitRefused || d.OK || len(d.Refused) == 0 || d.Root == "" {
		t.Errorf("refusal: code %d doc %+v stderr %q", code, d, errs)
	}
}

func TestUpdateHelpAndExtras(t *testing.T) {
	repo, _ := verifyEnv(t)
	code, out, _ := runCapture(t, "--repo", repo, "update", "-h")
	if code != exitOK || !strings.Contains(out, "--assets-only") {
		t.Fatalf("help %d %q", code, out)
	}
	if code, _, _ := runCapture(t, "--repo", repo, "update", "extra"); code != exitError {
		t.Errorf("extra code %d", code)
	}
}

// updateRecorded is the release recorded for target, "" when none.
func updateRecorded(t *testing.T, target install.Target) string {
	t.Helper()
	dir, err := update.RecordDir()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, update.RecordName(target)+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("record %q: %v", b, err)
	}
	return rec.Version
}

func TestUpdateAssetsOnlyRecordsTheRelease(t *testing.T) {
	repo, home := verifyEnv(t)
	updateSetVersion(t, "1.3.0")
	target := targetFor(t, repo, true)
	installPayload(t, target)
	argv := update.AssetsArgv("x", repo, target, true)[1:]
	if code, _, errs := runCapture(t, argv...); code != exitOK {
		t.Fatalf("code %d %q", code, errs)
	}
	if got := updateRecorded(t, target); got != "1.3.0" {
		t.Fatalf("record = %q, want 1.3.0", got)
	}
	dir, _ := update.RecordDir()
	if !strings.HasPrefix(dir, filepath.Join(home, ".local", "state")+string(filepath.Separator)) {
		t.Fatalf("record dir %q not under %s/.local/state", dir, home)
	}
	// The record sits under HOME (the user scope root) yet is no drift.
	code, p := runVerifyJSON(t, repo, false)
	if code != exitOK || p.Counts.Unexpected != 0 {
		t.Fatalf("verify %d %+v", code, p.Counts)
	}
}

func TestUpdateNotSwappedRecordsTheRelease(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.2.0")
	target := targetFor(t, repo, true)
	installPayload(t, target)
	updateStub(t, update.Result{From: "1.2.0", To: "1.2.0", Exe: "/x"}, nil)
	if code, _, errs := runCapture(t, "--repo", repo, "update"); code != exitOK {
		t.Fatalf("code %d %q", code, errs)
	}
	if got := updateRecorded(t, target); got != "1.2.0" {
		t.Fatalf("record = %q", got)
	}
}

func TestUpdateDevAssetsOnlyRecordsNothing(t *testing.T) {
	repo, home := verifyEnv(t)
	updateSetVersion(t, "dev")
	target := targetFor(t, repo, true)
	installPayload(t, target)
	if code, _, errs := runCapture(t, "--repo", repo, "update", "--assets-only"); code != exitOK {
		t.Fatalf("code %d %q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(home, ".local")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dev build created state: %v", err)
	}
}

// TestUpdateChildErrorExitRecordsNothing pins the third leg of the
// cross-version child contract (see update.ExitRefused): a child that exits
// with any status other than 0 or ExitRefused recorded nothing, so the parent
// may not treat the scope as reconciled. It drives the exact AssetsArgv argv
// of a release build into two hard failures — a record directory that cannot
// be created, and a record lock that cannot be opened over an existing record.
func TestUpdateChildErrorExitRecordsNothing(t *testing.T) {
	notRecorded := func(t *testing.T, user bool, code int, errs string) {
		t.Helper()
		if code == exitOK || code == update.ExitRefused {
			t.Fatalf("user=%v code %d, want neither 0 nor update.ExitRefused; stderr %q", user, code, errs)
		}
		if !strings.Contains(errs, "reconcile record") {
			t.Errorf("user=%v stderr %q lacks the record failure", user, errs)
		}
	}
	for _, user := range []bool{true} {
		// No record directory: XDG_STATE_HOME is a regular file.
		repo, home := verifyEnv(t)
		updateSetVersion(t, "1.3.0")
		target := targetFor(t, repo, user)
		installPayload(t, target)
		state := filepath.Join(t.TempDir(), "state")
		if err := os.WriteFile(state, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_STATE_HOME", state)
		argv := update.AssetsArgv("x", repo, target, true)[1:]
		code, _, errs := runCapture(t, argv...)
		notRecorded(t, user, code, errs)
		// Nothing may land anywhere: the state "file" is untouched and the
		// child did not fall back to ~/.local/state (verifyEnv's empty HOME).
		if b, err := os.ReadFile(state); err != nil || len(b) != 0 {
			t.Errorf("user=%v state file changed: %q %v", user, b, err)
		}
		if _, err := os.Lstat(filepath.Join(home, ".local", "state")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("user=%v a failed child created ~/.local/state: %v", user, err)
		}

		// An existing record stays as it was when the child fails.
		repo, _ = verifyEnv(t)
		updateSetVersion(t, "1.2.0")
		target = targetFor(t, repo, user)
		installPayload(t, target)
		argv = update.AssetsArgv("x", repo, target, true)[1:]
		if code, _, errs := runCapture(t, argv...); code != exitOK {
			t.Fatalf("user=%v seed code %d %q", user, code, errs)
		}
		if got := updateRecorded(t, target); got != "1.2.0" {
			t.Fatalf("user=%v seed record = %q", user, got)
		}
		dir, err := update.RecordDir()
		if err != nil {
			t.Fatal(err)
		}
		lock := filepath.Join(dir, update.RecordName(target)+".lock")
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}
		elsewhere := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.Symlink(elsewhere, lock); err != nil {
			t.Fatal(err)
		}
		updateSetVersion(t, "1.3.0")
		code, _, errs = runCapture(t, argv...)
		notRecorded(t, user, code, errs)
		if got := updateRecorded(t, target); got != "1.2.0" {
			t.Errorf("user=%v record = %q after a failed child, want 1.2.0 unchanged", user, got)
		}
		if _, err := os.Lstat(elsewhere); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("user=%v the lock symlink was followed: %v", user, err)
		}
	}
}

// updateLocalLayer writes repo's home-local config layer: the file the layout
// actually resolves under the test's private HOME (verifyEnv), with the
// private modes the loader requires. An explicit --config or
// LOTAN_CONFIG file is not a stand-in for it: the release-channel
// fallback and precedence checks below are about this layer.
func updateLocalLayer(t *testing.T, repo, body string) {
	t.Helper()
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(layout.LocalConfigPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.LocalConfigPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateChannelFlag(t *testing.T) {
	for _, tc := range []struct {
		flag string
		want update.Channel
	}{{"nightly", update.ChannelNightly}, {"stable", update.ChannelStable}} {
		repo, _ := verifyEnv(t)
		updateSetVersion(t, "1.2.0")
		got := updateStub(t, update.Result{From: "1.2.0", To: "1.2.0"}, nil)
		if code, _, errs := runCapture(t, "--repo", repo, "update", "--channel", tc.flag); code != exitOK {
			t.Fatalf("%s: code %d %q", tc.flag, code, errs)
		}
		if len(*got) != 1 || (*got)[0].Channel != tc.want {
			t.Errorf("%s: requests %+v", tc.flag, *got)
		}
	}
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.2.0")
	got := updateStub(t, update.Result{}, nil)
	code, _, errs := runCapture(t, "--repo", repo, "update", "--channel", "beta")
	if code != exitUsage || !strings.Contains(errs, "beta") || len(*got) != 0 {
		t.Fatalf("code %d %q calls %d", code, errs, len(*got))
	}
}

func TestUpdateChannelFromConfigAndFlagWins(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.2.0")
	updateLocalLayer(t, repo, "[update]\nchannel = \"nightly\"\n")
	got := updateStub(t, update.Result{From: "1.2.0", To: "1.2.0"}, nil)
	if code, _, errs := runCapture(t, "--repo", repo, "update"); code != exitOK {
		t.Fatalf("code %d %q", code, errs)
	}
	if code, _, errs := runCapture(t, "--repo", repo, "update", "--channel", "stable"); code != exitOK {
		t.Fatalf("code %d %q", code, errs)
	}
	if len(*got) != 2 || (*got)[0].Channel != update.ChannelNightly || (*got)[1].Channel != update.ChannelStable {
		t.Fatalf("requests %+v", *got)
	}
}

// TestUpdatePassesRollbackSettingsAndReportsTheSnapshot pins that the [update]
// soak window and snapshot retention reach the swap (with the post-swap health
// gate on), and that the pre-upgrade snapshot id is reported.
func TestUpdatePassesRollbackSettingsAndReportsTheSnapshot(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.2.0")
	updateLocalLayer(t, repo, "[update]\nsoak_seconds = 90\nrollback_keep_snapshots = 5\n")
	got := updateStub(t, update.Result{From: "1.2.0", To: "1.3.0", Exe: "/x", Swapped: true, SnapshotID: "20260102T030405Z-1.2.0"}, nil)
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update")
	var d updateDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil || code != exitOK || d.SnapshotID != "20260102T030405Z-1.2.0" || d.RolledBack {
		t.Fatalf("code %d doc %q err %v stderr %q", code, out, err, errs)
	}
	r := (*got)[0]
	if !r.VerifyHealth || r.SoakDuration != 90*time.Second || r.KeepSnapshots != 5 {
		t.Errorf("request = %+v, want VerifyHealth=true, a 90s soak and 5 snapshots", r)
	}
}

// TestUpdateReportsARolledBackSwap pins the outcome of a swapped binary that
// failed its health check: the host was restored, so it exits 2 with the cause
// on stderr and, with --json, a document naming the snapshot and the rollback.
func TestUpdateReportsARolledBackSwap(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.2.0")
	for _, tc := range []struct {
		name       string
		res        update.Result
		wantRolled bool
		wantErr    string
	}{
		{"rolled back", update.Result{From: "1.2.0", To: "1.3.0", SnapshotID: "snap-1", RolledBack: true}, true, ""},
		{"rollback failed", update.Result{From: "1.2.0", To: "1.3.0", SnapshotID: "snap-1", RollbackError: "restore refused"}, false, "restore refused"},
	} {
		updateStub(t, tc.res, errors.New("post-update health check failed: verify --user exited 1"))
		code, out, errs := runCapture(t, "--repo", repo, "--json", "update")
		var d updateDocument
		if err := json.Unmarshal([]byte(out), &d); err != nil || code != exitError || d.Swapped || d.SnapshotID != "snap-1" ||
			d.RolledBack != tc.wantRolled || d.RollbackError != tc.wantErr || !strings.Contains(errs, "post-update health check failed") {
			t.Fatalf("%s: code %d doc %q err %v stderr %q", tc.name, code, out, err, errs)
		}
	}
}

// TestUpdateBrokenConfigFallsBackToStable pins update as the repair path: a
// configuration this binary cannot load (an unknown key a newer binary
// wrote, or an unknown channel) must not stop update. Without --channel it
// warns on stderr and follows stable; --channel still wins without warning.
func TestUpdateBrokenConfigFallsBackToStable(t *testing.T) {
	const warning = "warning: cannot load the configuration for the release channel; falling back to the stable channel (pass --channel to choose one)"
	for _, layer := range []string{
		"[update]\nchannel = \"beta\"\n",
		"[update]\nchannel = \"nightly\"\nfrom_the_future = true\n",
	} {
		repo, _ := verifyEnv(t)
		updateSetVersion(t, "1.2.0")
		updateLocalLayer(t, repo, layer)
		got := updateStub(t, update.Result{From: "1.2.0", To: "1.2.0"}, nil)
		code, out, errs := runCapture(t, "--repo", repo, "--json", "update")
		if code != exitOK || strings.Count(errs, warning) != 1 || len(*got) != 1 || (*got)[0].Channel != update.ChannelStable {
			t.Fatalf("layer %q: code %d %q requests %+v", layer, code, errs, *got)
		}
		var d updateDocument
		if err := json.Unmarshal([]byte(out), &d); err != nil || d.Channel != string(update.ChannelStable) {
			t.Fatalf("layer %q: doc %q: %v", layer, out, err)
		}
		code, _, errs = runCapture(t, "--repo", repo, "update", "--channel", "nightly")
		if code != exitOK || strings.Contains(errs, warning) || len(*got) != 2 || (*got)[1].Channel != update.ChannelNightly {
			t.Fatalf("layer %q with --channel: code %d %q requests %+v", layer, code, errs, *got)
		}
	}
}

func TestUpdateAssetsOnlyRefusesChannelAndSkipsConfig(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.2.0")
	updateLocalLayer(t, repo, "[update]\nchannel = \"beta\"\n")
	got := updateStub(t, update.Result{}, nil)
	code, out, errs := runCapture(t, "--repo", repo, "update", "--assets-only", "--channel", "nightly")
	if code != exitUsage || !strings.Contains(errs, "--channel has no effect with --assets-only") || out != "" || len(*got) != 0 {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	if code, _, errs := runCapture(t, "--repo", repo, "update", "--assets-only"); code != exitOK {
		t.Fatalf("assets-only with broken config: code %d %q", code, errs)
	}
}

func TestUpdateChannelTextAndJSON(t *testing.T) {
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.2.0")
	updateStub(t, update.Result{From: "1.2.0", To: "1.2.0", Exe: "/x"}, nil)
	_, text, _ := runCapture(t, "--repo", repo, "update", "--channel", "nightly")
	if !strings.HasPrefix(text, "shachar 1.2.0 is current: no newer stable or nightly release is published\n") {
		t.Errorf("text %q", text)
	}
	for _, ch := range []string{"stable", "nightly"} {
		for _, swapped := range []bool{false, true} {
			updateStub(t, update.Result{From: "1.2.0", To: "1.3.0", Exe: "/x", Swapped: swapped}, nil)
			_, out, _ := runCapture(t, "--repo", repo, "--json", "update", "--channel", ch)
			var d updateDocument
			if err := json.Unmarshal([]byte(out), &d); err != nil || d.Channel != ch || d.Swapped != swapped {
				t.Errorf("%s swapped=%v: doc %q: %v", ch, swapped, out, err)
			}
		}
	}
}

func TestUpdateNightlyOnStableNotice(t *testing.T) {
	const nightly = "0.4.1-nightly.20261010031500.def5678"
	const wording = "running nightly " + nightly + " on the stable channel; it stays until a newer stable release is published (updates never downgrade)"
	for _, tc := range []struct {
		name, ver, ch, cfg string
		swapped            bool
		wantCh             string
		want               int
	}{
		{"stable channel, nightly binary", nightly, "stable", "", false, "stable", 1},
		{"stable channel, stable binary", "1.2.0", "stable", "", false, "stable", 0},
		{"nightly channel, nightly binary", nightly, "nightly", "", false, "nightly", 0},
		{"default channel, nightly binary", nightly, "", "", false, "stable", 1},
		{"config nightly, nightly binary", nightly, "", "[update]\nchannel = \"nightly\"\n", false, "nightly", 0},
		{"stable channel, swapped to newer stable", nightly, "stable", "", true, "stable", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := verifyEnv(t)
			updateSetVersion(t, tc.ver)
			if tc.cfg != "" {
				updateLocalLayer(t, repo, tc.cfg)
			}
			res := update.Result{From: tc.ver, To: tc.ver, Exe: "/x"}
			if tc.swapped {
				res = update.Result{From: tc.ver, To: "0.5.0", Exe: "/x", Swapped: true}
			}
			updateStub(t, res, nil)
			args := []string{"--repo", repo, "--json", "update"}
			if tc.ch != "" {
				args = append(args, "--channel", tc.ch)
			}
			code, out, errs := runCapture(t, args...)
			if code != exitOK {
				t.Fatalf("code %d %q", code, errs)
			}
			var d updateDocument
			if err := json.Unmarshal([]byte(out), &d); err != nil || d.Swapped != tc.swapped {
				t.Fatalf("stdout doc %q: %v", out, err)
			}
			if tc.swapped && d.To != "0.5.0" {
				t.Fatalf("swapped doc To = %q, want 0.5.0", d.To)
			}
			if d.Channel != tc.wantCh {
				t.Fatalf("channel = %q, want %q", d.Channel, tc.wantCh)
			}
			if n := strings.Count(errs, wording); n != tc.want {
				t.Fatalf("notice count = %d, want %d; stderr %q", n, tc.want, errs)
			}
		})
	}
}

// updateGit runs git in dir with a pinned test identity and returns trimmed stdout.
func updateGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// updateFakeGH puts a gh on PATH that logs its calls to the returned file
// and opens pull request 7.
func updateFakeGH(t *testing.T) string {
	t.Helper()
	bin, calls := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	const url = "https://github.test/o/r/pull/7"
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> '%s'\ncase \"$1 $2\" in\n\"pr list\") echo '[]' ;;\n\"pr create\") echo '%s' ;;\nesac\n", calls, url)
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// In a consumer git checkout `update --assets-only` reconciles the user scope
// only, never runs gh or pushes, never writes the checkout, and retires
// untracked checkout formulas when idle.
func TestUpdateAssetsOnlyNeverRunsGHOrWritesCheckout(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
	oldRunner := initRunner
	initRunner = &install.FakeBDInit{}
	t.Cleanup(func() { initRunner = oldRunner })
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.3.0")
	updateGit(t, repo, "init", "--quiet", "-b", "main")
	writeStatusTiersFile(t, repo, "README.md", "hello\n")
	updateGit(t, repo, "add", "-A")
	updateGit(t, repo, "commit", "--quiet", "-m", "initial")
	calls := updateFakeGH(t)

	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d: %s", c, e)
	}
	// Drop an untracked checkout formula that would shadow ~/.beads/formulas.
	untrackedFormula := filepath.Join(repo, ".beads", "formulas", "lotan-build.formula.toml")
	writeStatusTiersFile(t, repo, ".beads/formulas/lotan-build.formula.toml", "formula = 'stale'\n")

	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	d := updateDecodeAssets(t, out)
	if code != exitOK || d.Scope != string(install.ScopeUser) || !d.Installed || !d.OK {
		t.Fatalf("code %d stderr %q doc %+v", code, errs, d)
	}
	if !slices.Contains(d.CheckoutRetired, ".beads/formulas/lotan-build.formula.toml") {
		t.Fatalf("checkout_retired = %v (deferred=%v, out=%s), want untracked formula retired", d.CheckoutRetired, d.CheckoutDeferred, out)
	}
	if _, err := os.Stat(untrackedFormula); !os.IsNotExist(err) {
		t.Fatalf("untracked formula still exists: %v", err)
	}
	if s := updateGit(t, repo, "status", "--porcelain"); s != "" {
		t.Fatalf("checkout dirtied:\n%s", s)
	}
	if logged, _ := os.ReadFile(calls); len(logged) != 0 {
		t.Fatalf("update --assets-only called gh: %q", logged)
	}

	// While a run is live, an untracked checkout formula is kept and reported deferred.
	writeStatusTiersFile(t, repo, ".beads/formulas/lotan-build.formula.toml", "formula = 'live-stale'\n")
	cfg, err := config.Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(cfg, nil).Record("live-1", "run.claimed", map[string]any{"bead": "live-1"}, "test"); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	d = updateDecodeAssets(t, out)
	if code != exitOK || !slices.Contains(d.CheckoutDeferred, ".beads/formulas/lotan-build.formula.toml") || len(d.CheckoutRetired) != 0 {
		t.Fatalf("live run: code=%d stderr=%q doc=%+v", code, errs, d)
	}
	if _, err := os.Stat(untrackedFormula); err != nil {
		t.Fatalf("untracked formula was removed while run was live: %v", err)
	}
}

// In a consumer repository a ~/.lotan that is not private (0755) is refused by
// `update --assets-only` exactly as by `init`: the same exit status and message.
func TestUpdateAssetsOnlyRefusesANonPrivateRootLikeInit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
	oldRunner := initRunner
	initRunner = &install.FakeBDInit{}
	t.Cleanup(func() { initRunner = oldRunner })
	repo, home := verifyEnv(t)
	updateGit(t, repo, "init", "--quiet", "-b", "main")
	writeStatusTiersFile(t, repo, "README.md", "hello\n")
	updateGit(t, repo, "add", "-A")
	updateGit(t, repo, "commit", "--quiet", "-m", "initial")
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d: %s", c, e)
	}
	root := filepath.Join(home, ".lotan")
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}

	initCode, _, initErr := runCapture(t, "--repo", repo, "init", "--yes")
	code, out, errs := runCapture(t, "--repo", repo, "update", "--assets-only")
	want := "mode 0755 is broader than owner-only"
	if initCode != exitError || !strings.Contains(initErr, want) {
		t.Fatalf("init: exit %d stderr %q, want %d naming %q", initCode, initErr, exitError, want)
	}
	if code != initCode || !strings.Contains(errs, want) || !strings.Contains(errs, root) || out != "" {
		t.Fatalf("update --assets-only: exit %d stdout %q stderr %q, want init's exit %d naming %s", code, out, errs, initCode, root)
	}
}

// TestUpdateAssetsOnlyMigratesLegacyHostAndFillsUserCore verifies that on a host
// with only the legacy ~/.lotan/skills layout and legacy ~/.lotan/tiers.toml,
// `lotan update --assets-only` creates and fills ~/.lotan/user-assets and
// migrates the user layers.
func TestUpdateAssetsOnlyMigratesLegacyHostAndFillsUserCore(t *testing.T) {
	_, home := verifyEnv(t)
	t.Chdir(t.TempDir())
	writeStatusTiersFile(t, home, ".lotan/skills/lotan-build.md", "legacy skill\n")
	writeStatusTiersFile(t, home, ".lotan/tiers.toml", "[personas.mid-engineer]\ntier = \"balanced\"\n")

	code, out, errs := runCapture(t, "--json", "update", "--assets-only")
	d := updateDecodeAssets(t, out)
	if code != exitOK || !d.Installed || !d.OK || len(d.Written) == 0 {
		t.Fatalf("code=%d stderr=%q doc=%+v", code, errs, d)
	}
	if _, err := os.Stat(filepath.Join(config.UserLayout(home).UserCoreRoot, ".lotan", "workflows", "lotan-build.md")); err != nil {
		t.Fatalf("user-assets not filled: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".lotan", "overlay", "tiers.toml")); err != nil {
		t.Fatalf("user layer tiers.toml not migrated: %v", err)
	}
}

// TestUpdateAssetsOnlyBrokenConfigWithLiveRunDefersCheckoutRetirement verifies
// that when a consumer repository's config fails to load (e.g. an unknown TOML
// key) while a run is live, `update --assets-only` fails closed on liveness and
// keeps + defers untracked checkout assets rather than deleting them.
func TestUpdateAssetsOnlyBrokenConfigWithLiveRunDefersCheckoutRetirement(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
	oldRunner := initRunner
	initRunner = &install.FakeBDInit{}
	t.Cleanup(func() { initRunner = oldRunner })
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.3.0")
	updateGit(t, repo, "init", "--quiet", "-b", "main")
	writeStatusTiersFile(t, repo, "README.md", "hello\n")
	updateGit(t, repo, "add", "-A")
	updateGit(t, repo, "commit", "--quiet", "-m", "initial")

	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d: %s", c, e)
	}
	cfg, err := config.Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(cfg, nil).Record("live-1", "run.claimed", map[string]any{"bead": "live-1"}, "test"); err != nil {
		t.Fatal(err)
	}

	// Break config load with an unknown key while keeping the live run in the
	// layout's real state dir.
	writeStatusTiersFile(t, repo, ".agents/lotan.toml", "[worker]\nfuture_key_from_newer_release = true\n")
	updateGit(t, repo, "add", ".agents/lotan.toml")
	updateGit(t, repo, "commit", "--quiet", "-m", "add unknown config key")

	untrackedFormula := filepath.Join(repo, ".beads", "formulas", "lotan-build.formula.toml")
	untrackedSkill := filepath.Join(repo, ".lotan", "skills", "x.md")
	writeStatusTiersFile(t, repo, ".beads/formulas/lotan-build.formula.toml", "formula = 'live-stale'\n")
	writeStatusTiersFile(t, repo, ".lotan/skills/x.md", "stale skill\n")
	// An older repo-scope install ignored its .lotan/; only an ignored one is retirable.
	writeStatusTiersFile(t, repo, ".git/info/exclude", "/.lotan/\n")

	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	d := updateDecodeAssets(t, out)
	if code != exitOK || len(d.CheckoutRetired) != 0 ||
		!slices.Contains(d.CheckoutDeferred, ".beads/formulas/lotan-build.formula.toml") ||
		!slices.Contains(d.CheckoutDeferred, ".lotan/skills/x.md") {
		t.Fatalf("broken config + live run: code=%d stderr=%q doc=%+v", code, errs, d)
	}
	if _, err := os.Stat(untrackedFormula); err != nil {
		t.Fatalf("untracked formula was removed while run was live: %v", err)
	}
	if _, err := os.Stat(untrackedSkill); err != nil {
		t.Fatalf("untracked skill was removed while run was live: %v", err)
	}
}

// TestUpdateAssetsOnlyUnreadableStateDirDefersCheckoutRetirement verifies that
// when the consumer repository's state directory cannot be read, `update
// --assets-only` fails closed on liveness and defers checkout retirement.
func TestUpdateAssetsOnlyUnreadableStateDirDefersCheckoutRetirement(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod 0000 permission checks")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
	oldRunner := initRunner
	initRunner = &install.FakeBDInit{}
	t.Cleanup(func() { initRunner = oldRunner })
	repo, _ := verifyEnv(t)
	updateSetVersion(t, "1.3.0")
	updateGit(t, repo, "init", "--quiet", "-b", "main")
	writeStatusTiersFile(t, repo, "README.md", "hello\n")
	updateGit(t, repo, "add", "-A")
	updateGit(t, repo, "commit", "--quiet", "-m", "initial")

	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d: %s", c, e)
	}
	cfg, err := config.Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg.StateDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfg.StateDir, 0o700) })

	untrackedFormula := filepath.Join(repo, ".beads", "formulas", "lotan-build.formula.toml")
	writeStatusTiersFile(t, repo, ".beads/formulas/lotan-build.formula.toml", "formula = 'unreadable-state'\n")

	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	d := updateDecodeAssets(t, out)
	if code != exitOK || len(d.CheckoutRetired) != 0 ||
		!slices.Contains(d.CheckoutDeferred, ".beads/formulas/lotan-build.formula.toml") {
		t.Fatalf("unreadable state dir: code=%d stderr=%q doc=%+v", code, errs, d)
	}
	if _, err := os.Stat(untrackedFormula); err != nil {
		t.Fatalf("untracked formula was removed with unreadable state dir: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan service refresh` and post-update `service.env` refresh
func TestUpdateRefreshesInstalledServicesAfterTheSwap(t *testing.T) {
	home := daemonHome(t)
	installFakeDaemons(t)
	prev := serviceExecutable
	serviceExecutable = func() (string, error) { return "/opt/lotan/bin/lotan", nil }
	t.Cleanup(func() { serviceExecutable = prev })
	repo := gitRepoAt(t, t.TempDir(), "lotan", "")
	mustRun(t, "repo", "register", repo, "--alias", "lot")
	key := homeLayoutOf(t, repo).RepoKey
	t.Setenv("PATH", "/old/bin")
	mustRun(t, "service", "install", "lot", "--no-start")

	updateSetVersion(t, "1.2.0")
	updateStub(t, update.Result{From: "1.2.0", To: "1.3.0", Exe: "/opt/new/lotan", Swapped: true}, nil)
	t.Setenv("PATH", "/new/bin")
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update")
	var d updateDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil || code != exitOK || !d.Swapped || len(d.ServiceWarnings) != 0 {
		t.Fatalf("code %d out %q stderr %q err %v", code, out, errs, err)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".lotan/repos", key, "service.env"))
	if err != nil || !strings.Contains(string(raw), `PATH="/new/bin"`) {
		t.Fatalf("service.env = %q, %v, want the post-update PATH", raw, err)
	}
	tmpl, err := os.ReadFile(filepath.Join(home, ".config/systemd/user/lotan-drain@.service"))
	if err != nil || !strings.Contains(string(tmpl), "/opt/new/lotan") {
		t.Errorf("template = %q, %v, want the swapped executable", tmpl, err)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan service refresh` and post-update `service.env` refresh
func TestUpdateAssetsOnlyChildLeavesTheServiceRefreshToItsParent(t *testing.T) {
	home := daemonHome(t)
	installFakeDaemons(t)
	prev := serviceExecutable
	serviceExecutable = func() (string, error) { return "/opt/lotan/bin/lotan", nil }
	t.Cleanup(func() { serviceExecutable = prev })
	repo := gitRepoAt(t, t.TempDir(), "lotan", "")
	mustRun(t, "repo", "register", repo, "--alias", "lot")
	key := homeLayoutOf(t, repo).RepoKey
	t.Setenv("PATH", "/old/bin")
	mustRun(t, "service", "install", "lot", "--no-start")
	serviceEnv := func() string {
		raw, err := os.ReadFile(filepath.Join(home, ".lotan/repos", key, "service.env"))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	t.Setenv("PATH", "/new/bin")
	t.Setenv(update.ChildEnvVar, "1")
	if code, _, errs := runCapture(t, "--repo", repo, "update", "--assets-only"); code != exitOK || !strings.Contains(serviceEnv(), `PATH="/old/bin"`) {
		t.Fatalf("internal child: code %d stderr %q service.env %q, want it left for the parent", code, errs, serviceEnv())
	}
	t.Setenv(update.ChildEnvVar, "")
	if code, _, errs := runCapture(t, "--repo", repo, "update", "--assets-only"); code != exitOK || !strings.Contains(serviceEnv(), `PATH="/new/bin"`) {
		t.Fatalf("direct --assets-only: code %d stderr %q service.env %q, want the refreshed PATH", code, errs, serviceEnv())
	}
}

// An unavailable service manager is a warning in the update document: the swap is kept, the
// exit status stays OK and nothing is rolled back.
func TestUpdateWarnsWithoutRollingBackWhenServiceManagerIsUnavailable(t *testing.T) {
	daemonHome(t)
	_, runner := installFakeDaemons(t)
	prev := serviceExecutable
	serviceExecutable = func() (string, error) { return "/opt/lotan/bin/lotan", nil }
	t.Cleanup(func() { serviceExecutable = prev })
	repo := gitRepoAt(t, t.TempDir(), "lotan", "")
	mustRun(t, "repo", "register", repo, "--alias", "lot")
	mustRun(t, "service", "install", "lot", "--no-start")
	runner.Register([]string{"systemctl", "--user", "show-environment"}, "", 1)

	updateSetVersion(t, "1.2.0")
	updateStub(t, update.Result{From: "1.2.0", To: "1.3.0", Exe: "/opt/new/lotan", Swapped: true}, nil)
	code, out, _ := runCapture(t, "--repo", repo, "--json", "update")
	var d updateDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil || code != exitOK || !d.Swapped || d.RolledBack {
		t.Fatalf("code %d out %q err %v", code, out, err)
	}
	if len(d.ServiceWarnings) != 1 || !strings.Contains(d.ServiceWarnings[0], "not available") {
		t.Fatalf("service warnings = %v, want one unavailable-manager warning", d.ServiceWarnings)
	}
	_, text, _ := runCapture(t, "--repo", repo, "update")
	if !strings.Contains(text, "warning: service refresh skipped") {
		t.Errorf("text %q lacks the refresh warning", text)
	}
}
