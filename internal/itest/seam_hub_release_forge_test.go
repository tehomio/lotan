//go:build integration

package itest_test

import (
	"archive/zip"
	"bytes"
	"cmp"
	"crypto/rsa"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// The fake forge of a release run (IT-HUB-21): the fake GitHub of org/app
// plus what a release control run reads and writes beyond pull requests and
// CI: published releases, operator workflow dispatches and a GitOps rollout
// repository.

// gitopsRepo is the rollout repository of the release run journey.
const gitopsRepo = "org/gitops"

// releaseForge extends one fakeGitHub (org/app) with release routes and a
// second fakeGitHub that answers for org/gitops on the same server.
type releaseForge struct {
	app    *fakeGitHub
	gitops *fakeGitHub

	mu sync.Mutex
	// releases are the published release tags of org/app.
	releases map[string]bool
	// dispatches are the workflow_dispatch calls on org/app, in order.
	dispatches []releaseDispatch
	// rerunFailedJobs are the workflow run IDs passed to
	// POST /repos/org/app/actions/runs/{id}/rerun-failed-jobs, in order.
	rerunFailedJobs []int64
	// files are the rollout file's contents at a commit of org/gitops;
	// any other ref reads baseFile.
	files    map[string]string
	baseFile string
	// rpConfig is org/app's release-please-config.json (404 when empty).
	rpConfig string
	// qualifyRuns are workflow runs of org/app (e.g. rc_qualify.yml) keyed
	// in insertion order, and artifactZips are their zip payloads by artifact id.
	qualifyRuns  []qualifyRun
	artifactZips map[int64][]byte
	// emptyCommits are the Git Data API commits created on org/gitops.
	emptyCommits []gitopsEmptyCommit
}

// qualifyJob is one Actions job inside a registered qualifyRun.
type qualifyJob struct {
	Name       string
	Status     string
	Conclusion string
}

// qualifyRun is one registered workflow run on org/app (typically rc_qualify.yml).
type qualifyRun struct {
	ID         int64
	Workflow   string
	HeadSHA    string
	HeadBranch string
	Event      string
	RunAttempt int
	Status     string
	Conclusion string
	Jobs       []qualifyJob
	ArtifactID int64
	Report     map[string]any
}

// gitopsEmptyCommit is one commit created through the Git Data API on org/gitops.
type gitopsEmptyCommit struct {
	SHA     string
	Tree    string
	Parents []string
	Message string
}

// releaseDispatch is one POST .../actions/workflows/{wf}/dispatches.
type releaseDispatch struct {
	Workflow string            `json:"-"`
	Ref      string            `json:"ref"`
	Inputs   map[string]string `json:"inputs"`
}

// newReleaseForge serves org/app's prs and org/gitops's gitopsPRs on one
// loopback server; baseFile is the rollout file on org/gitops's main.
func newReleaseForge(t testing.TB, pub *rsa.PublicKey, prs, gitopsPRs []forgePR, baseFile string) *releaseForge {
	t.Helper()
	f := &releaseForge{
		app: newFakeGitHub(t, pub, prs), gitops: newFakeGitHub(t, pub, gitopsPRs),
		releases: map[string]bool{}, files: map[string]string{}, baseFile: baseFile,
		rpConfig:     `{"packages":{".":{"changelog-path":"CHANGELOG.md"}}}`,
		artifactZips: map[int64][]byte{},
	}
	f.gitops.repoFullName = gitopsRepo
	ext := http.NewServeMux()
	ext.HandleFunc("GET /repos/org/app/releases/tags/{tag}", f.app.authed(f.release))
	ext.HandleFunc("POST /repos/org/app/actions/workflows/{wf}/dispatches", f.app.authed(f.dispatch))
	ext.HandleFunc("POST /repos/org/app/actions/runs/{id}/rerun-failed-jobs", f.app.authed(f.rerunFailed))
	ext.HandleFunc("GET /repos/org/app/actions/workflows/{wf}/runs", f.app.authed(f.workflowRuns))
	ext.HandleFunc("GET /repos/org/app/actions/runs/{id}/attempts/{attempt}/jobs", f.app.authed(f.qualifyJobs))
	ext.HandleFunc("GET /repos/org/app/actions/runs/{id}/artifacts", f.app.authed(f.runArtifacts))
	ext.HandleFunc("GET /repos/org/app/actions/artifacts/{id}/zip", f.app.authed(f.artifactZip))
	ext.HandleFunc("GET /repos/org/app/contents/release-please-config.json", f.app.authed(f.releasePleaseConfig))
	ext.HandleFunc("GET /repos/org/gitops/contents/{path...}", f.app.authed(f.content))
	ext.HandleFunc("GET /repos/org/gitops/git/commits/{sha}", f.app.authed(f.gitopsGetCommit))
	ext.HandleFunc("POST /repos/org/gitops/git/commits", f.app.authed(f.gitopsCreateCommit))
	ext.HandleFunc("PATCH /repos/org/gitops/git/refs/heads/{branch...}", f.app.authed(f.gitopsUpdateRef))
	// Everything else of org/gitops is the second fake's org/app route.
	ext.HandleFunc("/repos/org/gitops/", func(w http.ResponseWriter, r *http.Request) {
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/repos/org/app/" + strings.TrimPrefix(r.URL.Path, "/repos/org/gitops/")
		r2.URL.RawPath = ""
		f.gitops.Config.Handler.ServeHTTP(w, r2)
	})
	f.app.mount(ext)
	return f
}

// publish publishes release tag of org/app with one asset.
func (f *releaseForge) publish(tag string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases[tag] = true
}

func (f *releaseForge) release(w http.ResponseWriter, r *http.Request) {
	tag := r.PathValue("tag")
	f.mu.Lock()
	ok := f.releases[tag]
	f.mu.Unlock()
	if !ok {
		f.app.json(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	f.app.json(w, http.StatusOK, map[string]any{
		"tag_name": tag, "draft": false, "prerelease": false,
		"assets": []map[string]any{{"id": 1, "name": "lotan_linux_amd64.tar.gz", "browser_download_url": "https://github.example/org/app/releases/download/" + tag + "/lotan_linux_amd64.tar.gz", "size": 1}},
	})
}

func (f *releaseForge) dispatch(w http.ResponseWriter, r *http.Request) {
	var d releaseDispatch
	if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	d.Workflow = r.PathValue("wf")
	f.mu.Lock()
	f.dispatches = append(f.dispatches, d)
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// dispatched is every workflow dispatch so far.
func (f *releaseForge) dispatched() []releaseDispatch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.dispatches)
}

func (f *releaseForge) rerunFailed(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid workflow run id", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.rerunFailedJobs = append(f.rerunFailedJobs, id)
	f.mu.Unlock()
	w.WriteHeader(http.StatusCreated)
}

// reranFailedJobs is every workflow run ID passed to rerun-failed-jobs so far.
func (f *releaseForge) reranFailedJobs() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.rerunFailedJobs)
}

// setWorkflowRuns overrides the workflow runs reported for sha on org/app.
func (f *releaseForge) setWorkflowRuns(sha string, runs ...map[string]any) {
	f.app.setRuns(sha, runs...)
}

// setFile makes the rollout file read content at org/gitops commit sha.
func (f *releaseForge) setFile(sha, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[sha] = content
}

func (f *releaseForge) content(w http.ResponseWriter, r *http.Request) {
	ref := r.URL.Query().Get("ref")
	f.mu.Lock()
	body, ok := f.files[ref]
	if !ok {
		body = f.baseFile
	}
	f.mu.Unlock()
	f.app.json(w, http.StatusOK, map[string]any{
		"type": "file", "encoding": "base64", "path": r.PathValue("path"),
		"content": base64.StdEncoding.EncodeToString([]byte(body)), "sha": fmt.Sprintf("%x", sha1.Sum([]byte(body))),
	})
}

// addQualifyRun registers a workflow run (default rc_qualify.yml) on org/app.
// When r.Report is non-nil, a real zip artifact named rc-sandbox-report
// containing lotan-rc-sandbox-report.json is built and served for the run.
func (f *releaseForge) addQualifyRun(t testing.TB, r qualifyRun) {
	t.Helper()
	r.Workflow = cmp.Or(r.Workflow, "rc_qualify.yml")
	r.HeadBranch = cmp.Or(r.HeadBranch, "main")
	r.Event = cmp.Or(r.Event, "push")
	if r.RunAttempt <= 0 {
		r.RunAttempt = 1
	}
	r.Status = cmp.Or(r.Status, "completed")
	r.Conclusion = cmp.Or(r.Conclusion, "success")
	var zipBytes []byte
	if r.Report != nil {
		if r.ArtifactID <= 0 {
			r.ArtifactID = r.ID*10 + 1
		}
		raw, err := json.Marshal(r.Report)
		if err != nil {
			t.Fatalf("marshal sandbox report: %v", err)
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		entry, err := zw.Create("lotan-rc-sandbox-report.json")
		if err != nil {
			t.Fatalf("create sandbox report zip entry: %v", err)
		}
		if _, err := entry.Write(raw); err != nil {
			t.Fatalf("write sandbox report zip entry: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("close sandbox report zip: %v", err)
		}
		zipBytes = buf.Bytes()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.qualifyRuns = append(f.qualifyRuns, r)
	if len(zipBytes) > 0 {
		f.artifactZips[r.ArtifactID] = zipBytes
	}
}

func (f *releaseForge) workflowRuns(w http.ResponseWriter, r *http.Request) {
	wf := r.PathValue("wf")
	headSHA := r.URL.Query().Get("head_sha")
	branch := r.URL.Query().Get("branch")
	event := r.URL.Query().Get("event")
	f.mu.Lock()
	runs := slices.Clone(f.qualifyRuns)
	f.mu.Unlock()
	out := make([]map[string]any, 0, len(runs))
	for _, run := range runs {
		if run.Workflow != wf {
			continue
		}
		if headSHA != "" && !strings.EqualFold(run.HeadSHA, headSHA) {
			continue
		}
		if branch != "" && run.HeadBranch != branch {
			continue
		}
		if event != "" && run.Event != event {
			continue
		}
		out = append(out, map[string]any{
			"id":          run.ID,
			"name":        run.Workflow,
			"head_sha":    run.HeadSHA,
			"head_branch": run.HeadBranch,
			"event":       run.Event,
			"run_attempt": run.RunAttempt,
			"status":      run.Status,
			"conclusion":  run.Conclusion,
			"html_url":    fmt.Sprintf("https://github.example/org/app/actions/runs/%d", run.ID),
			"created_at":  "2026-01-01T00:00:00Z",
			"updated_at":  "2026-01-01T00:01:00Z",
		})
	}
	f.app.json(w, http.StatusOK, map[string]any{"total_count": len(out), "workflow_runs": out})
}

func (f *releaseForge) qualifyJobs(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	attempt, _ := strconv.Atoi(r.PathValue("attempt"))
	f.mu.Lock()
	var matched *qualifyRun
	for i := range f.qualifyRuns {
		if f.qualifyRuns[i].ID == id {
			cp := f.qualifyRuns[i]
			matched = &cp
			break
		}
	}
	f.mu.Unlock()
	if matched == nil {
		f.app.actionsJobs(w, r)
		return
	}
	jobs := make([]map[string]any, 0, len(matched.Jobs))
	for i, j := range matched.Jobs {
		jobs = append(jobs, map[string]any{
			"id":           matched.ID*100 + int64(i+1),
			"run_id":       matched.ID,
			"run_attempt":  max(attempt, 1),
			"name":         j.Name,
			"status":       cmp.Or(j.Status, "completed"),
			"conclusion":   j.Conclusion,
			"created_at":   "2026-01-01T00:00:00Z",
			"started_at":   "2026-01-01T00:00:01Z",
			"completed_at": "2026-01-01T00:00:11Z",
		})
	}
	f.app.json(w, http.StatusOK, map[string]any{"jobs": jobs})
}

func (f *releaseForge) runArtifacts(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	f.mu.Lock()
	var artifactID int64
	for _, run := range f.qualifyRuns {
		if run.ID == id && run.ArtifactID > 0 {
			artifactID = run.ArtifactID
			break
		}
	}
	f.mu.Unlock()
	if artifactID == 0 {
		f.app.json(w, http.StatusOK, map[string]any{"total_count": 0, "artifacts": []any{}})
		return
	}
	f.app.json(w, http.StatusOK, map[string]any{
		"total_count": 1,
		"artifacts": []map[string]any{{
			"id":         artifactID,
			"name":       "rc-sandbox-report",
			"expired":    false,
			"created_at": "2026-01-01T00:01:00Z",
		}},
	})
}

func (f *releaseForge) artifactZip(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	f.mu.Lock()
	zipBytes, ok := f.artifactZips[id]
	f.mu.Unlock()
	if !ok {
		f.app.json(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(zipBytes)
}

func (f *releaseForge) releasePleaseConfig(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	body := f.rpConfig
	f.mu.Unlock()
	if body == "" {
		f.app.json(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	f.app.json(w, http.StatusOK, map[string]any{
		"type": "file", "encoding": "base64", "path": "release-please-config.json",
		"content": base64.StdEncoding.EncodeToString([]byte(body)), "sha": fmt.Sprintf("%x", sha1.Sum([]byte(body))),
	})
}

func (f *releaseForge) gitopsGetCommit(w http.ResponseWriter, r *http.Request) {
	sha := r.PathValue("sha")
	treeSHA := fmt.Sprintf("%x", sha1.Sum([]byte("tree:"+sha)))
	f.app.json(w, http.StatusOK, map[string]any{
		"sha":  sha,
		"tree": map[string]any{"sha": treeSHA},
	})
}

func (f *releaseForge) gitopsCreateCommit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	f.mu.Lock()
	newSHA := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("empty:%d:%s:%s", len(f.emptyCommits)+1, body.Tree, body.Message))))
	f.emptyCommits = append(f.emptyCommits, gitopsEmptyCommit{
		SHA: newSHA, Tree: body.Tree, Parents: slices.Clone(body.Parents), Message: body.Message,
	})
	f.mu.Unlock()
	f.app.json(w, http.StatusCreated, map[string]any{"sha": newSHA})
}

func (f *releaseForge) gitopsUpdateRef(w http.ResponseWriter, r *http.Request) {
	branch := r.PathValue("branch")
	var body struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	var oldSHAs []string
	f.gitops.update(branch, func(p *forgePR) {
		if p.Merged || p.Closed {
			return
		}
		oldSHAs = append(oldSHAs, p.SHA)
		p.SHA = body.SHA
		p.CI = "success"
	})
	if len(oldSHAs) > 0 {
		f.mu.Lock()
		for _, oldSHA := range oldSHAs {
			if content, ok := f.files[oldSHA]; ok {
				f.files[body.SHA] = content
				break
			}
		}
		f.mu.Unlock()
	}
	f.app.json(w, http.StatusOK, map[string]any{
		"ref":    "refs/heads/" + branch,
		"object": map[string]any{"sha": body.SHA, "type": "commit"},
	})
}

// gitopsEmptyCommits is every empty commit created via the Git Data API on org/gitops.
func (f *releaseForge) gitopsEmptyCommits() []gitopsEmptyCommit {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.emptyCommits)
}

// add opens pull request p.
func (g *fakeGitHub) add(p forgePR) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.prs = append(g.prs, p)
}
