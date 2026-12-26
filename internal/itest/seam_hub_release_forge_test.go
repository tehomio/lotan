//go:build integration

package itest_test

import (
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
	}
	ext := http.NewServeMux()
	ext.HandleFunc("GET /repos/org/app/releases/tags/{tag}", f.app.authed(f.release))
	ext.HandleFunc("POST /repos/org/app/actions/workflows/{wf}/dispatches", f.app.authed(f.dispatch))
	ext.HandleFunc("POST /repos/org/app/actions/runs/{id}/rerun-failed-jobs", f.app.authed(f.rerunFailed))
	// No operator job run is listed: the job reports through the hub.
	ext.HandleFunc("GET /repos/org/app/actions/workflows/{wf}/runs", f.app.authed(func(w http.ResponseWriter, _ *http.Request) {
		f.app.json(w, http.StatusOK, map[string]any{"total_count": 0, "workflow_runs": []any{}})
	}))
	ext.HandleFunc("GET /repos/org/gitops/contents/{path...}", f.app.authed(f.content))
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

// add opens pull request p.
func (g *fakeGitHub) add(p forgePR) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.prs = append(g.prs, p)
}
