//go:build integration_live

package itestlive_test

// IT-LIVE-06: the published v0.19.0 and v0.21.0 binaries upgrade to this one
// and back. The real lotan-<ver>-linux-amd64 ($LOTAN_ITEST_V0190_BIN and
// $LOTAN_ITEST_V0210_BIN, never built from the tags) install the user scope
// and self-update, through a fake gh, to this tree built as a release. Each
// runs this binary's `--repo R [--json] update --assets-only --user` and
// `verify --user` health probe, outside and inside a repository. The swap
// must stand: no rollback, no hold, and no unedited legacy core file left
// behind under ~/.lotan/. A leg with a user-edited legacy core file
// (~/.lotan/scripts/report_position.py) must keep that file, report it as a
// legacy-user-core warning, and still pass the health probe. This binary's `rollback apply --host` then restores
// the previous release, which runs its own `update --assets-only --user` and
// `verify --user`. Last, the previous release's supervisor self-release child
// calls (`init --user --yes`, `verify --user`, no --json, inherited
// environment, cwd in the repository) are replayed against this binary. Every
// world is private: its own HOME, XDG state and config, Pi agent dir and
// TMPDIR. Neither the real gh nor GitHub is contacted.

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/itest"
)

// upgradeSource identifies one published release binary the journey upgrades from.
type upgradeSource struct {
	version string
	envVar  string
}

var upgradeSources = []upgradeSource{
	{version: "0.19.0", envVar: envV0190Bin},
	{version: "0.21.0", envVar: envV0210Bin},
}

// deprecatedUser is the stderr line this binary prints for a deprecated --user.
const deprecatedUser = "--user is deprecated and selects the user scope"

// upgradeWorld is one private host: a HOME, XDG dirs, a bin dir holding the
// installed lotan (a copy of the older release), and a fake gh first on PATH.
type upgradeWorld struct {
	*Env
	ctx context.Context
	// Bin is the installed lotan; State is $XDG_STATE_HOME.
	Bin, State string
	// GhLog records every fake gh call, one argv per line.
	GhLog string
}

func TestUpgradeLive(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=lotan-7xqnj
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-LIVE-06",
		Boundary: "live",
		SpecRefs: []string{
			"openspec/specs/lotan/testing/spec.md#Tier-2 live integration tests exercise real external dependencies",
			"openspec/specs/lotan/cli/core/spec.md#Lotan resolves one install scope per invocation",
			"openspec/specs/lotan/cli/release/spec.md#`update` and the release watch reconcile the user core and every registered consumer render",
			"openspec/specs/lotan/cli/release/spec.md#Host pre-upgrade XDG rollback snapshot and autonomous self-rollback CLI",
			"openspec/specs/lotan/payload/install-and-rendering/spec.md#User-scope core, formula and rendered roots",
		},
		MaxDuration: 5 * time.Minute,
	})
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		notApplicable(t, "published release self-update is linux/amd64 only")
	}
	newBin, newSHA := releaseLotan(t)

	for _, src := range upgradeSources {
		t.Run("from v"+src.version, func(t *testing.T) {
			old := releaseBinary(ctx, t, src)
			t.Run("outside a repository", func(t *testing.T) {
				w := newUpgradeWorld(ctx, t, old, src.version, newBin, newSHA)
				cwd := filepath.Join(w.Root, "work")
				mkdir(t, cwd)
				upgradeFromRelease(t, w, src.version, cwd, false)
				t.Run("rollback to "+src.version, func(t *testing.T) { rollbackToRelease(t, w, src.version, cwd) })
			})
			t.Run("with an edited legacy core file", func(t *testing.T) {
				w := newUpgradeWorld(ctx, t, old, src.version, newBin, newSHA)
				cwd := filepath.Join(w.Root, "work")
				mkdir(t, cwd)
				upgradeFromRelease(t, w, src.version, cwd, true)
			})
			t.Run("inside a repository", func(t *testing.T) {
				w := newUpgradeWorld(ctx, t, old, src.version, newBin, newSHA)
				w.InitRepo()
				// An inherited repository selector, as in a scheduler pane.
				w.Setenv("LOTAN_REPO", w.Repo)
				before := checkoutState(w)
				upgradeFromRelease(t, w, src.version, w.Repo, false)
				if got := checkoutState(w); got != before {
					t.Fatalf("the upgrade changed the checkout:\nbefore:\n%s\nafter:\n%s", before, got)
				}
				t.Run("self-release child calls", func(t *testing.T) { replaySelfRelease(t, w, before) })
			})
		})
	}
}

// releaseBinary is the published release executable named by src.envVar,
// checked to report exactly src.version. Unset is a missing dependency;
// anything else wrong fails, strict or not.
func releaseBinary(ctx context.Context, t *testing.T, src upgradeSource) string {
	t.Helper()
	p := strings.TrimSpace(os.Getenv(src.envVar))
	if p == "" {
		missing(t, "%s (path to the published lotan-%s-linux-amd64, v%s)", src.envVar, src.version, src.version)
	}
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("%s=%s: want the executable published lotan-%s-linux-amd64 (v%s): %v", src.envVar, p, src.version, src.version, err)
	}
	home := t.TempDir()
	cmd := exec.CommandContext(ctx, p, "--version")
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}
	out, err := cmd.Output()
	if got := strings.TrimSpace(string(out)); err != nil || got != src.version {
		t.Fatalf("%s=%s: `--version` = %q (%v), want exactly %s: not the published v%s binary", src.envVar, p, got, err, src.version, src.version)
	}
	return p
}

// newUpgradeWorld builds a private host with a copy of old installed as
// <root>/bin/lotan and a fake gh that publishes newBin as releaseVersion.
func newUpgradeWorld(ctx context.Context, t *testing.T, old, oldVersion, newBin, newSHA string) *upgradeWorld {
	t.Helper()
	e := NewEnv(t)
	e.UseContext(ctx)
	w := &upgradeWorld{Env: e, ctx: ctx,
		Bin:   filepath.Join(e.Root, "bin", "lotan"),
		State: filepath.Join(e.Root, "state"),
		GhLog: filepath.Join(e.Root, "gh.log"),
	}
	for _, d := range []string{"bin", "fakebin", "state", "config", "pi", "tmp"} {
		mkdir(t, filepath.Join(e.Root, d))
	}
	if err := copyFileTo(old, w.Bin); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.Root, "fakebin", "gh"), fakeGh(w.GhLog, oldVersion, newBin, newSHA), 0o755)
	e.Setenv("PATH", filepath.Join(e.Root, "bin")+string(os.PathListSeparator)+
		filepath.Join(e.Root, "fakebin")+string(os.PathListSeparator)+e.Getenv("PATH"))
	e.Setenv("XDG_STATE_HOME", w.State)
	e.Setenv("XDG_CONFIG_HOME", filepath.Join(e.Root, "config"))
	e.Setenv("PI_CODING_AGENT_DIR", filepath.Join(e.Root, "pi"))
	e.Setenv("TMPDIR", filepath.Join(e.Root, "tmp"))
	return w
}

// fakeGh is a gh that lists releaseVersion and oldVersion (both stable) and
// downloads newBin as lotan-<releaseVersion>-linux-amd64 with its sha256sum
// sidecar. It publishes no lotan-server pair: both releases accept one without
// it. Any other call fails.
func fakeGh(log, oldVersion, newBin, newSHA string) string {
	asset := "lotan-" + releaseVersion + "-linux-amd64"
	list := `[{"tagName":"v` + releaseVersion + `","isDraft":false,"isPrerelease":false},` +
		`{"tagName":"v` + oldVersion + `","isDraft":false,"isPrerelease":false}]`
	return `#!/bin/sh
printf '%s\n' "$*" >> ` + shellQuote(log) + `
if [ "$*" = "release list --repo github.com/tehomio/lotan --exclude-drafts --limit 1000 --json tagName,isDraft,isPrerelease" ]; then
	printf '%s\n' ` + shellQuote(list) + `
	exit 0
fi
case "$*" in
"release download v` + releaseVersion + ` --repo github.com/tehomio/lotan --pattern ` + asset + ` --pattern ` + asset + `.sha256 "*) ;;
*) echo "fake gh: unexpected call: $*" >&2; exit 1 ;;
esac
dir=
prev=
for a in "$@"; do
	if [ "$prev" = --dir ]; then dir=$a; fi
	prev=$a
done
if [ -z "$dir" ]; then echo "fake gh: download without --dir" >&2; exit 1; fi
cp ` + shellQuote(newBin) + ` "$dir/` + asset + `" || exit 1
printf '%s  %s\n' ` + newSHA + ` ` + asset + ` > "$dir/` + asset + `.sha256"
`
}

// updateDoc is the part of the old binary's `--json update` document the journey reads.
type updateDoc struct {
	From          string            `json:"from"`
	To            string            `json:"to"`
	Swapped       bool              `json:"swapped"`
	RolledBack    bool              `json:"rolled_back"`
	RollbackError string            `json:"rollback_error"`
	SnapshotID    string            `json:"snapshot_id"`
	Assets        []json.RawMessage `json:"assets"`
}

// upgradeFromRelease has the installed oldVersion install the user scope and
// update itself from cwd, then checks the swap stood and no unedited legacy
// core file remains. With editLegacy, a user-edited legacy core file planted
// before the update must be kept and reported as a warning by verify.
func upgradeFromRelease(t *testing.T, w *upgradeWorld, oldVersion, cwd string, editLegacy bool) {
	t.Helper()
	if res := w.Run(w.ctx, cwd, w.Bin, "init", "--user", "--yes"); res.Code != 0 {
		t.Fatalf("v%s init --user --yes: exit %d\n%s", oldVersion, res.Code, res.Stderr)
	}
	var wantLeft []string
	const editedBody = "# edited by the user\n"
	if editLegacy {
		edited := filepath.Join(w.Home, ".lotan", "scripts", "report_position.py")
		mkdir(t, filepath.Dir(edited))
		writeFile(t, edited, editedBody, 0o644)
		wantLeft = []string{edited}
	}
	res := w.Run(w.ctx, cwd, w.Bin, "--json", "update", "--user")
	var doc updateDoc
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("v%s --json update --user: exit %d, undecodable stdout (%v):\n%s\nstderr: %s", oldVersion, res.Code, err, res.Stdout, res.Stderr)
	}
	if res.Code != 0 || !doc.Swapped || doc.RolledBack || doc.RollbackError != "" || doc.From != oldVersion || doc.To != releaseVersion || doc.SnapshotID == "" {
		t.Fatalf("v%s --json update --user: exit %d, %+v; want exit 0, swapped %s -> %s with a snapshot and no rollback\nstderr: %s",
			oldVersion, res.Code, doc, oldVersion, releaseVersion, res.Stderr)
	}
	if len(doc.Assets) != 1 {
		t.Fatalf("update reconciled %d scopes, want the user scope alone: %s", len(doc.Assets), res.Stdout)
	}
	var assets struct {
		Scope string `json:"scope"`
		OK    bool   `json:"ok"`
	}
	if err := json.Unmarshal(doc.Assets[0], &assets); err != nil || assets.Scope != "user" || !assets.OK {
		t.Fatalf("the swapped binary's update --assets-only --user = %s (%v), want ok in the user scope", doc.Assets[0], err)
	}
	if got := strings.Count(res.Stderr, deprecatedUser); got != 1 {
		t.Errorf("update's stderr carries %d deprecation lines, want 1 (the assets child's):\n%s", got, res.Stderr)
	}
	if got := w.Must(cwd, w.Bin, "--version"); got != releaseVersion {
		t.Fatalf("%s --version = %q after the update, want %s", w.Bin, got, releaseVersion)
	}
	hold := filepath.Join(w.State, "lotan", "rollback", "hold.json")
	if b, err := os.ReadFile(hold); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a rollback hold exists after a healthy update (%v):\n%s", err, b)
	}
	if b, err := os.ReadFile(w.GhLog); err != nil || strings.Count(string(b), "\n") != 2 {
		t.Errorf("fake gh calls (%v), want one list and one download:\n%s", err, b)
	}
	// Every unedited legacy core file written by oldVersion must be retired;
	// an edited one is kept byte for byte.
	leftovers, err := install.LegacyUserCore(w.Home)
	if err != nil {
		t.Fatalf("LegacyUserCore(%s): %v", w.Home, err)
	}
	if !slices.Equal(leftovers, wantLeft) {
		t.Fatalf("upgrade from v%s left legacy core file(s) %v, want %v", oldVersion, leftovers, wantLeft)
	}
	for _, p := range wantLeft {
		if b, err := os.ReadFile(p); err != nil || string(b) != editedBody {
			t.Fatalf("edited legacy file %s = %q (%v), want it kept unchanged", p, b, err)
		}
	}
	// This binary's plain verify, in the user scope outside any repository.
	selector := w.Getenv("LOTAN_REPO")
	w.Unsetenv("LOTAN_REPO")
	vres := w.Run(w.ctx, w.Home, w.Bin, "--json", "verify")
	if selector != "" {
		w.Setenv("LOTAN_REPO", selector)
	}
	var v struct {
		Scope    string `json:"scope"`
		OK       bool   `json:"ok"`
		Warnings []struct {
			Check  string `json:"check"`
			Detail string `json:"detail"`
		} `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(vres.Stdout), &v); err != nil || vres.Code != 0 || v.Scope != "user" || !v.OK {
		t.Fatalf("%s --json verify: exit %d, scope %q ok %v (%v), want 0 in the user scope\nstdout: %s\nstderr: %s",
			releaseVersion, vres.Code, v.Scope, v.OK, err, vres.Stdout, vres.Stderr)
	}
	var reported []string
	for _, wn := range v.Warnings {
		if wn.Check == install.DetailLegacyUserCore {
			reported = append(reported, wn.Detail)
		}
	}
	if !slices.Equal(reported, wantLeft) {
		t.Fatalf("%s --json verify legacy-user-core warnings = %v, want %v", releaseVersion, reported, wantLeft)
	}
}

// rollbackToRelease restores the pre-upgrade snapshot with this binary's
// `rollback apply --host`; the restored oldVersion resets its assets and passes
// its own verify --user.
func rollbackToRelease(t *testing.T, w *upgradeWorld, oldVersion, cwd string) {
	res := w.Run(w.ctx, cwd, w.Bin, "--json", "rollback", "apply", "--host")
	var doc struct {
		RestoredVersion string `json:"restored_version"`
		BlockedVersion  string `json:"blocked_version"`
		RolledBack      bool   `json:"rolled_back"`
		AssetsReset     bool   `json:"assets_reset"`
		HealthOK        bool   `json:"health_ok"`
		FailedRollback  bool   `json:"failed_rollback"`
		HoldWritten     bool   `json:"hold_written"`
		Error           string `json:"error"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil || res.Code != 0 {
		t.Fatalf("%s --json rollback apply --host: exit %d (%v)\nstdout: %s\nstderr: %s", releaseVersion, res.Code, err, res.Stdout, res.Stderr)
	}
	if !doc.RolledBack || !doc.AssetsReset || !doc.HealthOK || doc.FailedRollback || doc.Error != "" ||
		doc.RestoredVersion != oldVersion || doc.BlockedVersion != releaseVersion || !doc.HoldWritten {
		t.Fatalf("rollback apply --host = %+v; want %s restored, assets reset, healthy, %s held, no failed rollback", doc, oldVersion, releaseVersion)
	}
	if got := w.Must(cwd, w.Bin, "--version"); got != oldVersion {
		t.Fatalf("%s --version = %q after the rollback, want %s", w.Bin, got, oldVersion)
	}
	if vres := w.Run(w.ctx, cwd, w.Bin, "verify", "--user"); vres.Code != 0 {
		t.Fatalf("the restored v%s verify --user: exit %d\nstdout: %s\nstderr: %s", oldVersion, vres.Code, vres.Stdout, vres.Stderr)
	}
}

// replaySelfRelease runs the old release's localReleaseHost child calls
// against this binary exactly as it runs them: no --json, the inherited
// environment (LOTAN_REPO included) and the cwd inside the repository.
func replaySelfRelease(t *testing.T, w *upgradeWorld, before string) {
	for _, argv := range [][]string{{"init", "--user", "--yes"}, {"verify", "--user"}} {
		res := w.Run(w.ctx, w.Repo, w.Bin, argv...)
		call := strings.Join(argv, " ")
		if res.Code != 0 {
			t.Fatalf("%s %s: exit %d\nstdout: %s\nstderr: %s", releaseVersion, call, res.Code, res.Stdout, res.Stderr)
		}
		if !strings.Contains(res.Stdout, "scope: user") {
			t.Errorf("%s %s did not run in the user scope:\n%s", releaseVersion, call, res.Stdout)
		}
		if got := strings.Count(res.Stderr, deprecatedUser); got != 1 {
			t.Errorf("%s %s printed %d deprecation lines, want 1:\n%s", releaseVersion, call, got, res.Stderr)
		}
	}
	if got := checkoutState(w); got != before {
		t.Fatalf("the self-release calls changed the checkout:\nbefore:\n%s\nafter:\n%s", before, got)
	}
}

// checkoutState is the repository's HEAD, tracked files and full status.
func checkoutState(w *upgradeWorld) string {
	return w.Git("rev-parse", "HEAD") + "\n" + w.Git("ls-files") + "\n" + w.Git("status", "--porcelain", "--ignored")
}

func mkdir(t testing.TB, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}
