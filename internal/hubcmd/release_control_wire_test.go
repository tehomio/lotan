package hubcmd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestMirrorHistoryListsWhatLandedOnTheDefaultBranchOldestFirst(t *testing.T) {
	remote := t.TempDir()
	gitIn(t, remote, "init", "-q", "-b", "main")
	commit := func(msg string) string {
		gitIn(t, remote, "commit", "-q", "--allow-empty", "-m", msg)
		return gitIn(t, remote, "rev-parse", "HEAD")[:40]
	}
	base := commit("feat: base (#1)")
	commit("fix(x): the fix (#7)")
	head := commit("chore(openspec): archive y")

	h := mirrorHistory{mirrors: &hubcloseout.Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}}
	repo := hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", GitRemoteURL: remote, DefaultBranch: "main"}
	got, err := h.MergedBetween(context.Background(), repo, base, head)
	if err != nil {
		t.Fatal(err)
	}
	want := []hubsupervisor.ReleaseMergedChange{{Subject: "fix(x): the fix (#7)"}, {Subject: "chore(openspec): archive y"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("MergedBetween = %+v, want %+v", got, want)
	}
	if _, err := h.MergedBetween(context.Background(), repo, "--upload-pack=x", head); err == nil {
		t.Fatal("a ref that is not a commit id was passed to git")
	}
}

// migrationsSource is a migrations.go holding the given versions.
func migrationsSource(versions ...int) []byte {
	var b strings.Builder
	b.WriteString("package hubstore\n\nvar migrations = []migration{\n")
	for _, v := range versions {
		fmt.Fprintf(&b, "\t{version: %d, statements: []string{`SELECT %d`}},\n", v, v)
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

// riskForgeFixture serves PR #7 that changes the migrations file, whose head
// holds headVersions, and a base commit baseStatus answers for.
func riskForgeFixture(t *testing.T, headVersions []int, baseStatus int, baseVersions []int) *hubforge.Client {
	t.Helper()
	return riskForgeFixtureWithFiles(t, headVersions, nil, baseStatus, baseVersions)
}

// riskForgeFixtureWithFiles serves PR #7 with migrations.go holding
// headVersions plus any extraHeadFiles (e.g. internal/hubstore/migration_YYYYMMDDNN_x.go)
// included in both the PR file list and the head directory listing.
func riskForgeFixtureWithFiles(t *testing.T, headVersions []int, extraHeadFiles map[string][]byte, baseStatus int, baseVersions []int) *hubforge.Client {
	t.Helper()
	const headSHA, baseSHA = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	mux := http.NewServeMux()
	reply := func(v any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(v) }
	}
	mux.HandleFunc("GET /repos/org/app/pulls/7", reply(map[string]any{
		"number": 7, "title": "feat: table", "state": "open",
		"head": map[string]any{"ref": "feature/x", "sha": headSHA}, "base": map[string]any{"ref": "main", "sha": baseSHA},
		"mergeable": true, "mergeable_state": "clean",
	}))
	mux.HandleFunc("GET /repos/org/app/actions/runs", reply(map[string]any{"workflow_runs": []any{}}))
	mux.HandleFunc("GET /repos/org/app/commits/"+headSHA+"/status", reply(map[string]any{"state": "pending", "statuses": []any{}}))
	const migrationsFile = "internal/hubstore/migrations.go"
	prFiles := []any{map[string]any{"filename": migrationsFile}}
	headListing := []map[string]any{{"type": "file", "path": migrationsFile}}
	extraPaths := make([]string, 0, len(extraHeadFiles))
	for p := range extraHeadFiles {
		extraPaths = append(extraPaths, p)
	}
	slices.Sort(extraPaths)
	for _, p := range extraPaths {
		prFiles = append(prFiles, map[string]any{"filename": p})
		headListing = append(headListing, map[string]any{"type": "file", "path": p})
	}
	mux.HandleFunc("GET /repos/org/app/pulls/7/files", reply(prFiles))
	file := func(content []byte) map[string]any {
		return map[string]any{"type": "file", "encoding": "base64", "sha": headSHA, "content": base64.StdEncoding.EncodeToString(content)}
	}
	mux.HandleFunc("GET /repos/org/app/contents/"+migrationsDir, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("ref") {
		case headSHA:
			_ = json.NewEncoder(w).Encode(headListing)
		case baseSHA:
			if baseStatus != http.StatusOK {
				http.Error(w, `{"message":"nope"}`, baseStatus)
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"type": "file", "path": migrationsFile}})
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("GET /repos/org/app/contents/"+migrationsFile, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("ref") {
		case headSHA:
			_ = json.NewEncoder(w).Encode(file(migrationsSource(headVersions...)))
		case baseSHA:
			if baseStatus != http.StatusOK {
				http.Error(w, `{"message":"nope"}`, baseStatus)
				return
			}
			_ = json.NewEncoder(w).Encode(file(migrationsSource(baseVersions...)))
		default:
			http.NotFound(w, r)
		}
	})
	for _, p := range extraPaths {
		content := extraHeadFiles[p]
		mux.HandleFunc("GET /repos/org/app/contents/"+p, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ref") != headSHA {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(file(content))
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("ghs_"+strings.Repeat("a", 30)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := hubforge.New(hubforge.Config{TokenFile: token, APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#One approval covers the declared contents of a release plan
func TestReleaseItemRiskReadsTheMigrationsTheChangeAddsToItsBase(t *testing.T) {
	repo := hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", DefaultBranch: "main"}
	ctl := releasecontrol.Control{Items: []releasecontrol.Item{{PR: 7}}}
	risks := func(forge *hubforge.Client) ([]releasecontrol.ItemRisk, error) {
		return releaseItemRisk{forge: forge}.ItemRisks(context.Background(), repo, hubstore.ReleasePlan{}, ctl)
	}

	got, err := risks(riskForgeFixture(t, []int{1, 2, 3}, http.StatusOK, []int{1, 2}))
	if err != nil || len(got) != 1 || !slices.Equal(got[0].MigrationVersions, []int{3}) {
		t.Fatalf("ItemRisks = %+v, %v, want the one version the head adds to its base", got, err)
	}
	// A migration pushed after approval changes what the plan digest sees.
	again, err := risks(riskForgeFixture(t, []int{1, 2, 3, 4}, http.StatusOK, []int{1, 2}))
	if err != nil || len(again) != 1 || !slices.Equal(again[0].MigrationVersions, []int{3, 4}) {
		t.Fatalf("ItemRisks after another migration = %+v, %v, want versions 3 and 4", again, err)
	}
	// A standalone timestamped migration_<YYYYMMDDNN>_<slug>.go file is read
	// from the head directory listing and changes the plan digest.
	extra := map[string][]byte{
		"internal/hubstore/migration_2026122401_x.go": []byte("package hubstore\n\nfunc init() {\n\tregisterMigration(migration{version: 2026122401, statements: []string{`SELECT 2026122401`}})\n}\n"),
	}
	stamped, err := risks(riskForgeFixtureWithFiles(t, []int{1, 2, 3}, extra, http.StatusOK, []int{1, 2}))
	if err != nil || len(stamped) != 1 || !slices.Equal(stamped[0].MigrationVersions, []int{3, 2026122401}) {
		t.Fatalf("ItemRisks with timestamped migration file = %+v, %v, want versions 3 and 2026122401", stamped, err)
	}
	beforeDigest := releasecontrol.Digest(releasecontrol.DigestInput{Control: ctl, Items: got})
	afterDigest := releasecontrol.Digest(releasecontrol.DigestInput{Control: ctl, Items: stamped})
	if beforeDigest == afterDigest {
		t.Fatalf("plan digest did not change after adding timestamped migration: %s", afterDigest)
	}
	// A base without the file has no versions; any other failure reading
	// it fails closed instead of guessing none.
	if got, err := risks(riskForgeFixture(t, []int{1}, http.StatusNotFound, nil)); err != nil || !slices.Equal(got[0].MigrationVersions, []int{1}) {
		t.Fatalf("ItemRisks on a base without the file = %+v, %v, want version 1", got, err)
	}
	if got, err := risks(riskForgeFixture(t, []int{1}, http.StatusInternalServerError, nil)); err == nil {
		t.Fatalf("ItemRisks with an unreadable base = %+v, nil error, want a failure", got)
	}
}
