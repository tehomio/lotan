//go:build integration

package itest_test

// IT-HUB-23: the 0.21.0 -> 0.22.0 upgrade of a hub worker. A repository whose
// only tracker identity is the committed (now retired) [tracker] keys starts
// a hub worker straight after the binary swap, before any `lotan update` or
// `lotan init` ran the user-layout migration, in a consumer and in the Lotan
// source checkout. The --json documents of the commands an operator runs
// around it stay parseable while the retired-key warning is printed.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/itest"
)

// retiredTrackerWarning is the stderr fragment of the retired committed
// [tracker] keys warning.
const retiredTrackerWarning = "retired here and ignored"

// upgradedWorkerRepo configures e's repository as a hub worker for s whose
// tracker identity exists only as the committed [tracker] keys of an older
// release: [server] mode = "worker" in the user config, the shape, host and
// port in .agents/lotan.toml, the database in .beads/metadata.json, and no
// user tracker layer. source makes the checkout the Lotan source repository.
func upgradedWorkerRepo(e *Env, s *Server, dolt *DoltServer, source bool) {
	e.t.Helper()
	e.InstallShim("bd", &BdState{Actor: "itest"})
	installLifecycle(e)
	hubLoop{e: e, Address: s.Addr, TokenFile: s.TokenFile, Worker: true}.writeConfig(true)
	if err := os.Chmod(filepath.Join(e.Home, ".lotan"), 0o700); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { killHeadlessPanes(e) })
	writeFile(e.t, filepath.Join(e.Repo, ".agents", "lotan.toml"), fmt.Sprintf(
		"[tracker]\nshape = \"server\"\nserver_host = \"127.0.0.1\"\nserver_port = %d\n", dolt.Port), 0o644)
	writeFile(e.t, filepath.Join(e.Repo, ".beads", "metadata.json"), `{"backend":"dolt","dolt_mode":"server","dolt_database":"app"}`, 0o644)
	if source {
		// The source-checkout marker plus a tehomio/lotan remote.
		writeFile(e.t, filepath.Join(e.Repo, "internal", "payload", "gen", "main.go"), "package main\n", 0o644)
		e.Git("remote", "add", "upstream", "https://github.com/tehomio/lotan.git")
	} else {
		e.Git("remote", "add", "hub", "git@example.com:"+hubRepoName+".git")
	}
	e.Git("add", "-f", ".agents/lotan.toml", ".beads/metadata.json")
	if source {
		e.Git("add", "internal/payload/gen/main.go")
	}
	e.Git("commit", "--quiet", "-m", "committed tracker identity")
	e.Git("push", "--quiet", "origin", "main")
}

// TestITHubUpgradedWorkerSeedsTrackerBeforeWorkerCheck: straight after an
// upgrade, `drain restart` in a consumer and `lotan loop` in the source
// checkout start hub workers that connect to lotan-server, with no `update`
// or `init` run first, and the --json documents of drain restart, update
// --assets-only and supervisor start/stop are valid JSON on stdout while the
// retired-key warning goes to stderr. In a third, untouched repository
// `supervisor start` alone seeds the server-shape tracker into the
// per-repository user layer.
func TestITHubUpgradedWorkerSeedsTrackerBeforeWorkerCheck(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-HUB-23",
		Boundary: "hub",
		SpecRefs: []string{
			"openspec/specs/lotan/configuration/core-and-layers/spec.md#One-time user-layout migration",
			"openspec/specs/lotan/configuration/core-and-layers/spec.md#Tracker identity comes from user-level layers and bd metadata",
			"openspec/specs/lotan/admission/research-and-hub/spec.md#Explicit hub-worker mode without split-brain fallback",
		},
		RegressionBead: "lotan-c1r5e",
	})
	consumer := NewEnv(t)
	source := NewEnv(t)
	fresh := NewEnv(t)
	dolt := StartDolt(t)
	s := consumer.StartServer()
	upgradedWorkerRepo(consumer, s, dolt, false)
	upgradedWorkerRepo(source, s, dolt, true)
	upgradedWorkerRepo(fresh, s, dolt, false)
	for _, e := range []*Env{consumer, fresh} {
		isoHome(e)
		cfg := filepath.Join(e.Home, ".lotan", "config.toml")
		b, err := os.ReadFile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, cfg, string(b)+"\n[supervisor]\nid = \"sup-itest\"\ncommand = [\"pi\", \"/skill:lotan-supervisor\"]\n", 0o600)
	}

	// jsonRun runs one lotan command in the consumer and requires a single
	// JSON document on stdout and the retired-key warning on stderr.
	jsonRun := func(argv ...string) map[string]any {
		t.Helper()
		res := consumer.Lotan(ctx, argv...)
		if res.Code != 0 {
			t.Fatalf("lotan %v: exit %d\nstdout: %s\nstderr: %s", argv, res.Code, res.Stdout, res.Stderr)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
			t.Fatalf("lotan %v: stdout is not one JSON document (%v):\n%s", argv, err, res.Stdout)
		}
		if !strings.Contains(res.Stderr, retiredTrackerWarning) {
			t.Errorf("lotan %v: stderr lacks the retired [tracker] warning:\n%s", argv, res.Stderr)
		}
		return doc
	}

	// The drain daemon outlives its test only by mistake: kill whatever still
	// holds the consumer's loop.lock.
	doc, _ := isoConfig(ctx, t, consumer, consumer.Repo)
	stateDir := doc.StateDir
	t.Cleanup(func() {
		if probe, err := election.Probe(stateDir); err == nil && probe.Running && probe.PID > 0 {
			_ = syscall.Kill(probe.PID, syscall.SIGKILL)
		}
	})

	// The consumer's drain daemon (`lotan serve`) is a hub worker that connects.
	restart := jsonRun("--multiplexer", "headless", "--json", "drain", "restart")
	drains, _ := restart["drains"].([]any)
	var first map[string]any
	if len(drains) == 1 {
		first, _ = drains[0].(map[string]any)
	}
	if first["action"] != "restarted" {
		t.Fatalf("drain restart = %v; want the one drain restarted", restart)
	}
	waitClient(t, s, "the consumer's drain daemon to register as a hub worker", func(c *hubpb.ClientInfo) bool {
		return c.GetMode() == "worker" && c.GetRepoRoot() == consumer.Repo
	})

	// The source checkout's foreground loop is a hub worker that connects.
	loop := hubLoop{e: source}.start("lotan loop (source worker)")
	waitClient(t, s, "the source checkout's loop to register as a hub worker", func(c *hubpb.ClientInfo) bool {
		if loop.Exited() {
			t.Fatalf("the source checkout's worker loop exited:\n%s", loop.Output())
		}
		return c.GetMode() == "worker" && c.GetRepoRoot() == source.Repo
	})

	// The other commands named by the upgrade report keep stdout parseable.
	jsonRun("--json", "update", "--assets-only")
	jsonRun("--multiplexer", herdrCore, "--json", "supervisor", "start")
	jsonRun("--json", "supervisor", "stop")
	jsonRun("--multiplexer", "headless", "--json", "drain", "stop")

	// `supervisor start` in a repository nothing migrated yet seeds the
	// committed [tracker] keys into <RepoDir>/config.toml before it loads the
	// configuration.
	freshDoc, _ := isoConfig(ctx, t, fresh, fresh.Repo)
	seeded := filepath.Join(filepath.Dir(freshDoc.StateDir), "config.toml")
	if _, err := os.Stat(seeded); !os.IsNotExist(err) {
		t.Fatalf("%s exists before supervisor start (err %v); want no user tracker layer yet", seeded, err)
	}
	for _, argv := range [][]string{{"--multiplexer", herdrCore, "--json", "supervisor", "start"}, {"--json", "supervisor", "stop"}} {
		if res := fresh.Lotan(ctx, argv...); res.Code != 0 {
			t.Fatalf("lotan %v: exit %d\nstdout: %s\nstderr: %s", argv, res.Code, res.Stdout, res.Stderr)
		}
	}
	if b, err := os.ReadFile(seeded); err != nil || !strings.Contains(string(b), `shape = "server"`) {
		t.Fatalf("after supervisor start %s = %q (err %v); want the seeded server-shape tracker", seeded, b, err)
	}
}
