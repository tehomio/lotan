//go:build integration

package itest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/testutil"
)

// Seam 4 — multi-repo host isolation, daemon lifecycle and layered config
// precedence, the embedded payload's install, verify, update and overlay
// rendering (IT-ISO-01..06), and qa-breaker harness isolation with the
// data-only [qa] policy (IT-ISO-07). Every scenario drives the real lotan binary
// against the hermetic Env; the multiplexer is the hc shim, the tracker the bd
// shim and the supervisor harness the agy ACP shim. Fixtures live under
// testdata/isolation/.

const (
	// isoLifecycle is the minimal core lifecycle declaration a repository needs
	// before the conductor will claim a bead.
	isoLifecycle = "testdata/isolation/lifecycle.toml"

	// herdrCore is the --multiplexer value that selects the hc backend.
	herdrCore = "herdr-core"

	// isoAsyncTimeout bounds each wait on a daemon or terminal.
	isoAsyncTimeout = 10 * time.Second
)

// isoWriteLifecycle installs the core lifecycle declaration under home's user
// core root, where the conductor reads it for consumer repositories.
func isoWriteLifecycle(t testing.TB, home string) {
	t.Helper()
	body, err := os.ReadFile(isoLifecycle)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(home, ".lotan", "user-assets", ".lotan", "adapters", "lifecycle.toml"), string(body), 0o644)
}

// isoSiblingRepo creates a second Git checkout named name beside e.Repo (with
// a bare origin and the lifecycle declaration) by copying the suite's template
// repo instead of running six git subprocesses, and returns its root.
func isoSiblingRepo(t testing.TB, e *Env, name string) string {
	t.Helper()
	dir := filepath.Join(e.Root, name)
	origin := filepath.Join(e.Root, name+"-origin.git")
	if err := copyTree(bins.TemplateOrigin, origin); err != nil {
		t.Fatalf("copy template origin for %s: %v", name, err)
	}
	if err := copyTree(bins.TemplateRepo, dir); err != nil {
		t.Fatalf("copy template repo for %s: %v", name, err)
	}
	cfgPath := filepath.Join(dir, ".git", "config")
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read copied git config for %s: %v", name, err)
	}
	updated := strings.ReplaceAll(string(b), bins.TemplateOrigin, origin)
	if err := os.WriteFile(cfgPath, []byte(updated), 0o644); err != nil {
		t.Fatalf("rewrite copied git config for %s: %v", name, err)
	}
	isoWriteLifecycle(t, e.Home)
	return dir
}

// isoConfigDoc is the part of `lotan --json config` the isolation scenarios read.
type isoConfigDoc struct {
	RepoRoot      string `json:"repo_root"`
	StateDir      string `json:"state_dir"`
	Registrations []struct {
		Domain     string  `json:"domain"`
		TabBase    string  `json:"tab_base"`
		HomePaneID *string `json:"home_pane_id"`
		Source     string  `json:"source"`
	} `json:"registrations"`
	Supervisor struct {
		Vault struct {
			Enabled bool   `json:"enabled"`
			Address string `json:"address"`
		} `json:"vault"`
		HostHygiene struct {
			Enabled bool `json:"enabled"`
		} `json:"host_hygiene"`
	} `json:"supervisor"`
}

// isoConfig runs `lotan --json config` in dir and decodes it.
func isoConfig(ctx context.Context, t testing.TB, e *Env, dir string) (isoConfigDoc, Result) {
	t.Helper()
	res := e.Run(ctx, dir, bins.Lotan, "--json", "config")
	if res.Code != 0 {
		t.Fatalf("lotan --json config in %s: exit %d\nstdout: %s\nstderr: %s", dir, res.Code, res.Stdout, res.Stderr)
	}
	var doc isoConfigDoc
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("decode lotan --json config in %s: %v", dir, err)
	}
	return doc, res
}

// isoRepoKey is the repository key of the repository at dir, read from its
// default state directory (~/.lotan/repos/<key>/state).
func isoRepoKey(ctx context.Context, t testing.TB, e *Env, dir string) string {
	t.Helper()
	doc, _ := isoConfig(ctx, t, e, dir)
	return filepath.Base(filepath.Dir(doc.StateDir))
}

// isoHome seeds the hc shim with unlabeled home terminals (t1, t2, ...) whose
// working directories are cwds, and installs it.
func isoHome(e *Env, cwds ...string) {
	st := &HcState{NextAddr: len(cwds)}
	for i, cwd := range cwds {
		st.Terminals = append(st.Terminals, HcTerminal{
			Address: "t" + strconv.Itoa(i+1), Alive: true, Labels: map[string]string{}, Argv: []string{"zsh"}, Cwd: cwd,
		})
	}
	e.InstallShim("hc", st)
}

// isoHcState reads the hc shim's current state.
func isoHcState(e *Env) HcState {
	var st HcState
	e.ReadShimState("hc", &st)
	return st
}

// isoTerminal is the hc terminal at addr, failing t when there is none.
func isoTerminal(t testing.TB, e *Env, addr string) HcTerminal {
	t.Helper()
	for _, term := range isoHcState(e).Terminals {
		if term.Address == addr {
			return term
		}
	}
	t.Fatalf("hc holds no terminal %s", addr)
	return HcTerminal{}
}

// isoWaitTerminal waits for an hc terminal matching match and returns it.
func isoWaitTerminal(t testing.TB, e *Env, desc string, match func(HcTerminal) bool) HcTerminal {
	t.Helper()
	var found HcTerminal
	WaitFor(t, isoAsyncTimeout, desc, func() bool {
		for _, term := range isoHcState(e).Terminals {
			if match(term) {
				found = term
				return true
			}
		}
		return false
	})
	return found
}

// isoRunCall is the argv of the first `hc run` call that carries want.
func isoRunCall(t testing.TB, e *Env, want string) []string {
	t.Helper()
	for _, c := range isoHcState(e).Calls {
		if len(c.Args) > 0 && c.Args[0] == "run" && slices.Contains(c.Args, want) {
			return c.Args
		}
	}
	t.Fatalf("no hc run call carried %q; calls: %v", want, isoHcState(e).Calls)
	return nil
}

// isoLoopOnce runs one conductor tick (`lotan loop --max-ticks 1`) for the
// repository at dir, from inside the hc home terminal home.
func isoLoopOnce(ctx context.Context, t testing.TB, e *Env, dir, home string) Result {
	t.Helper()
	e.Setenv("HC_TERMINAL_ID", home)
	res := e.Run(ctx, dir, bins.Lotan, "--multiplexer", herdrCore, "loop", "--max-ticks", "1")
	if res.Code != 0 {
		t.Fatalf("lotan loop in %s (home %s): exit %d\nstdout: %s\nstderr: %s", dir, home, res.Code, res.Stdout, res.Stderr)
	}
	return res
}

// isoFleet is the single fleet registration of the repository at dir, with
// its tab base.
func isoFleet(ctx context.Context, t testing.TB, e *Env, dir string) (tabBase, home, stateDir string) {
	t.Helper()
	doc, _ := isoConfig(ctx, t, e, dir)
	if len(doc.Registrations) != 1 || doc.Registrations[0].HomePaneID == nil {
		t.Fatalf("registrations of %s = %+v; want exactly one with a home pane", dir, doc.Registrations)
	}
	return doc.Registrations[0].TabBase, *doc.Registrations[0].HomePaneID, doc.StateDir
}

// isoJournalExists reports whether the repository with stateDir journals a
// run for bead.
func isoJournalExists(stateDir, bead string) bool {
	_, err := os.Stat(filepath.Join(stateDir, "runs", bead, "journal.jsonl"))
	return err == nil
}

// isoWorkerPane is an hc worker terminal of fleet, sitting in tab (named
// tabName) and titled for bead, as a conductor of that fleet would have left it.
func isoWorkerPane(addr, fleet, bead, tab, tabName, cwd string) HcTerminal {
	title := bead + " · seeded"
	return HcTerminal{
		Address: addr, Alive: true, Argv: []string{"pi", "--mode", "rpc"}, Cwd: cwd, NoParent: true,
		Labels: map[string]string{
			"lotan.fleet": fleet, "lotan.bead": title, "task": title,
			"herdr.tab": tab, "lotan.tab_name": tabName, "lotan.tab_seq": "1",
		},
	}
}

func TestITIsoFleetsNeverCrossAdopt(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-ISO-01",
		Boundary: "isolation",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/core/spec.md#Repository registry (`~/.lotan/repos.json`) and target resolution",
			"openspec/specs/lotan/worker/multiplexer/spec.md#Worker pane title and adoption (R6)",
		},
		Invariant:      "isolation:multi-repo-fleet",
		RegressionBead: "lotan-may",
	})
	e := NewEnv(t)
	alpha, beta := isoSiblingRepo(t, e, "alpha"), isoSiblingRepo(t, e, "beta")
	e.InstallShim("bd", &BdState{Actor: "itest"})
	e.InstallShim("agy", &AgyState{})
	isoHome(e, alpha, beta)

	// Two repositories, one HOME, one hc core.
	for _, dir := range []string{alpha, beta} {
		if res := e.Run(ctx, dir, bins.Lotan, "repo", "register", dir); res.Code != 0 {
			t.Fatalf("repo register %s: exit %d\n%s", dir, res.Code, res.Stderr)
		}
	}
	alphaKey, betaKey := isoRepoKey(ctx, t, e, alpha), isoRepoKey(ctx, t, e, beta)
	if alphaKey == betaKey {
		t.Fatalf("both repositories share the repo key %s", alphaKey)
	}

	// Unlabeled home terminals: each fleet's default tab base is its own repo's
	// basename, and each home terminal is named for it.
	isoLoopOnce(ctx, t, e, alpha, "t1")
	isoLoopOnce(ctx, t, e, beta, "t2")
	alphaTab, alphaHome, alphaState := isoFleet(ctx, t, e, alpha)
	betaTab, betaHome, betaState := isoFleet(ctx, t, e, beta)
	if alphaTab != "alpha" || alphaHome != "t1" || betaTab != "beta" || betaHome != "t2" {
		t.Fatalf("fleets = alpha{tab %q home %q} beta{tab %q home %q}; want alpha/t1 and beta/t2", alphaTab, alphaHome, betaTab, betaHome)
	}
	if alphaState == betaState {
		t.Fatalf("both fleets keep state in %s", alphaState)
	}
	for addr, want := range map[string]string{"t1": "alpha", "t2": "beta"} {
		if got := isoTerminal(t, e, addr).Labels["lotan.fleet"]; got != want {
			t.Errorf("home terminal %s labelled lotan.fleet=%q, want %q", addr, got, want)
		}
	}

	// A home tab the operator named is explicit: it replaces the stored tab
	// base when the conductor restarts, and only for its own repository.
	UpdateShimState(e, "hc", func(st *HcState) {
		for i := range st.Terminals {
			if st.Terminals[i].Address == "t1" {
				st.Terminals[i].Labels["lotan.fleet"] = "AlphaOps"
			}
		}
	})
	isoLoopOnce(ctx, t, e, alpha, "t1")
	if tab, _, _ := isoFleet(ctx, t, e, alpha); tab != "AlphaOps" {
		t.Errorf("alpha tab base after restart = %q, want the operator's AlphaOps", tab)
	}
	if tab, _, _ := isoFleet(ctx, t, e, beta); tab != "beta" {
		t.Errorf("beta tab base = %q after alpha was renamed, want beta", tab)
	}

	// Each fleet's worker pane sits in the shared core. A tick adopts only the
	// orphan of its own fleet and workspace, never the other repository's.
	UpdateShimState(e, "hc", func(st *HcState) {
		st.NextAddr += 2
		st.Terminals = append(st.Terminals,
			isoWorkerPane("t3", "AlphaOps", "alpha-7", "tab-alpha", "AlphaOps-slaves-1", alpha),
			isoWorkerPane("t4", "beta", "beta-9", "tab-beta", "beta-slaves-1", beta))
	})
	alphaTick := isoLoopOnce(ctx, t, e, alpha, "t1")
	if !isoJournalExists(alphaState, "alpha-7") || isoJournalExists(alphaState, "beta-9") {
		t.Errorf("after alpha's tick: alpha-7 journalled=%v beta-9 journalled=%v; want true/false",
			isoJournalExists(alphaState, "alpha-7"), isoJournalExists(alphaState, "beta-9"))
	}
	if strings.Contains(alphaTick.Stdout, "beta-9") {
		t.Errorf("alpha's tick report names beta's pane:\n%s", alphaTick.Stdout)
	}
	betaTick := isoLoopOnce(ctx, t, e, beta, "t2")
	if !isoJournalExists(betaState, "beta-9") || isoJournalExists(betaState, "alpha-7") {
		t.Errorf("after beta's tick: beta-9 journalled=%v alpha-7 journalled=%v; want true/false",
			isoJournalExists(betaState, "beta-9"), isoJournalExists(betaState, "alpha-7"))
	}
	if strings.Contains(betaTick.Stdout, "alpha-7") {
		t.Errorf("beta's tick report names alpha's pane:\n%s", betaTick.Stdout)
	}
	if isoJournalExists(alphaState, "beta-9") {
		t.Error("alpha's state gained beta-9 once beta ticked")
	}

	// The other repository's live panes were left exactly as found: neither
	// killed, revived, relabelled nor respawned.
	for addr, fleet := range map[string]string{"t3": "AlphaOps", "t4": "beta"} {
		pane := isoTerminal(t, e, addr)
		if !pane.Alive || pane.Labels["lotan.fleet"] != fleet {
			t.Errorf("worker pane %s = alive %v fleet %q, want alive in %s", addr, pane.Alive, pane.Labels["lotan.fleet"], fleet)
		}
	}
	for _, c := range isoHcState(e).Calls {
		if len(c.Args) > 0 && slices.Contains([]string{"run", "kill", "rm"}, c.Args[0]) {
			t.Errorf("hc %v: a tick over adopted panes must spawn, kill and remove nothing", c.Args)
		}
	}
}

func TestITIsoHerdrSpace(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-ISO-02",
		Boundary: "isolation",
		SpecRefs: []string{
			"openspec/specs/lotan/worker/multiplexer/spec.md#Home anchor and domain hint (R5)",
			"openspec/specs/lotan/cli/supervisor/spec.md#Managed interactive supervisor lifecycle (`lotan supervisor start|stop|status|attach`)",
		},
		RegressionBead: "lotan-mmas",
	})
	e := NewEnv(t)
	isoWriteLifecycle(t, e.Home)
	prio := 1
	var work []BdBead
	for _, id := range []string{"iso-1", "iso-2", "iso-3"} {
		work = append(work, BdBead{Record: beads.Record{
			ID: id, Title: "work " + id, Status: beads.StatusOpen, IssueType: "task", Priority: &prio, Labels: []string{},
		}})
	}
	e.InstallShim("bd", &BdState{Actor: "itest", Beads: work})
	e.InstallShim("pi", &PiState{})
	e.InstallShim("agy", &AgyState{EscalateTriage: bins.Lotan})
	isoHome(e, e.Repo)
	e.Setenv("HC_TERMINAL_ID", "t1")
	e.Setenv("LOTAN_WORKER_CMD", "pi --mode rpc {title}")
	e.Setenv("LOTAN_HERDR_SPACE", "space-env")

	// spawnWorker drains one bead and ticks once, then returns the argv of the
	// worker's `hc run` and the terminal it created.
	spawnWorker := func(bead string) ([]string, HcTerminal) {
		t.Helper()
		if res := e.Lotan(ctx, "drain", "add", bead); res.Code != 0 {
			t.Fatalf("drain add %s: exit %d\n%s", bead, res.Code, res.Stderr)
		}
		isoLoopOnce(ctx, t, e, e.Repo, "t1")
		term := isoWaitTerminal(t, e, "the worker terminal of "+bead, func(x HcTerminal) bool {
			return strings.HasPrefix(x.Labels["lotan.bead"], bead+" ")
		})
		return isoRunCall(t, e, "--label=lotan.bead="+term.Labels["lotan.bead"]), term
	}

	// LOTAN_HERDR_SPACE is the last resort: no config and a home terminal with
	// no herdr.space label.
	argv, term := spawnWorker("iso-1")
	if term.Labels["herdr.space"] != "space-env" || !slices.Contains(argv, "--label=herdr.space=space-env") {
		t.Errorf("worker 1 labels %v, hc run %v; want herdr.space=space-env", term.Labels, argv)
	}

	// The home terminal's own herdr.space outranks the environment.
	UpdateShimState(e, "hc", func(st *HcState) { st.Terminals[0].Labels["herdr.space"] = "space-home" })
	argv, term = spawnWorker("iso-2")
	if term.Labels["herdr.space"] != "space-home" || !slices.Contains(argv, "--label=herdr.space=space-home") {
		t.Errorf("worker 2 labels %v, hc run %v; want herdr.space=space-home", term.Labels, argv)
	}

	// [multiplexer] space outranks both.
	writeFile(t, filepath.Join(e.Home, ".lotan", "config.toml"),
		"[multiplexer]\nspace = \"space-cfg\"\n\n[supervisor]\nid = \"sup-iso\"\ncommand = [\"pi\", \"/skill:lotan-supervisor\"]\n", 0o600)
	argv, term = spawnWorker("iso-3")
	if term.Labels["herdr.space"] != "space-cfg" || !slices.Contains(argv, "--label=herdr.space=space-cfg") {
		t.Errorf("worker 3 labels %v, hc run %v; want herdr.space=space-cfg", term.Labels, argv)
	}

	// The managed supervisor pane lands in the same workspace.
	if res := e.Lotan(ctx, "--multiplexer", herdrCore, "supervisor", "start", "--json"); res.Code != 0 {
		t.Fatalf("supervisor start: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	sup := isoWaitTerminal(t, e, "the supervisor terminal", func(x HcTerminal) bool { return x.Labels["lotan.supervisor"] == "sup-iso" })
	if sup.Labels["herdr.space"] != "space-cfg" {
		t.Errorf("supervisor terminal labels %v; want herdr.space=space-cfg", sup.Labels)
	}
	if argv := isoRunCall(t, e, "--label=lotan.supervisor=sup-iso"); !slices.Contains(argv, "--label=herdr.space=space-cfg") {
		t.Errorf("supervisor hc run %v; want --label=herdr.space=space-cfg", argv)
	}

	// So does the interactive prompt pane `supervisor run` opens for a pending
	// worker question.
	if res := e.Lotan(ctx, "ask", "--run", "iso-1", "--question", "which workspace?", "--no-wait"); res.Code != 0 {
		t.Fatalf("ask: exit %d\n%s", res.Code, res.Stderr)
	}
	e.Start("supervisor run", e.Repo, bins.Lotan, "supervisor", "run", "--id", "sup-p")
	prompt := isoWaitTerminal(t, e, "the supervisor prompt terminal", func(x HcTerminal) bool {
		return x.Labels["lotan.prompt_supervisor"] == "sup-p"
	})
	if prompt.Labels["herdr.space"] != "space-cfg" {
		t.Errorf("prompt terminal labels %v; want herdr.space=space-cfg", prompt.Labels)
	}
	if _, ok := prompt.Labels["lotan.fleet"]; ok {
		t.Errorf("prompt terminal labels %v; a prompt pane is never a fleet member", prompt.Labels)
	}
}

// isoDaemonPID is the pid holding the repository's loop.lock flock, failing t
// when nobody does.
func isoDaemonPID(t testing.TB, stateDir string) int {
	t.Helper()
	probe, err := election.Probe(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if !probe.Running || probe.PID <= 0 {
		t.Fatalf("loop.lock in %s is not held by a daemon (running=%v pid=%d)", stateDir, probe.Running, probe.PID)
	}
	return probe.PID
}

// isoWaitReleased waits for the loop.lock flock in stateDir to be free.
func isoWaitReleased(t testing.TB, stateDir string) {
	t.Helper()
	WaitFor(t, isoAsyncTimeout, "loop.lock to be released", func() bool {
		probe, err := election.Probe(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		return !probe.Running
	})
}

// isoWaitGone waits for pid to exit (a zombie still awaiting a reaper, which a
// container may lack, counts as gone).
func isoWaitGone(t testing.TB, pid int) {
	t.Helper()
	WaitFor(t, isoAsyncTimeout, "the daemon process to exit", func() bool {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return true
		}
		// The process is alive to kill(2); without /proc (darwin) that is all
		// there is to know, so keep polling rather than report it gone.
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			return false
		}
		// "pid (comm) S ...": the state follows the last ")". Z (zombie) and X
		// (dead) both mean the process has exited.
		s := string(stat)
		state := strings.TrimSpace(s[strings.LastIndex(s, ")")+1:])
		return strings.HasPrefix(state, "Z") || strings.HasPrefix(state, "X")
	})
}

// isoNormalize decodes raw JSON, replaces every root with its placeholder in
// every string, replaces each nonzero pid with "<PID>", and re-encodes it
// indented, so the document is stable across runs and machines.
func isoNormalize(t testing.TB, raw string, roots map[string]string) []byte {
	t.Helper()
	var doc any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	from := make([]string, 0, len(roots))
	for r := range roots {
		from = append(from, r)
	}
	slices.SortFunc(from, func(a, b string) int { return len(b) - len(a) })
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if n, ok := val.(float64); ok && k == "pid" && n > 0 {
					x[k] = "<PID>"
					continue
				}
				x[k] = walk(val)
			}
			return x
		case []any:
			for i := range x {
				x[i] = walk(x[i])
			}
			return x
		case string:
			for _, r := range from {
				x = strings.ReplaceAll(x, r, roots[r])
			}
			return x
		}
		return v
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(walk(doc)); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// isoDrainDoc is one drain of lotan.drain.control/v1, lotan.up/v1 or
// lotan.down/v1.
type isoDrainDoc struct {
	RepoKey string `json:"repo_key"`
	Action  string `json:"action"`
	PID     int    `json:"pid"`
	LogPath string `json:"log_path"`
}

// isoLifecycleDoc is the shape the three daemon documents share.
type isoLifecycleDoc struct {
	Schema     string        `json:"schema"`
	Verb       string        `json:"verb"`
	Drains     []isoDrainDoc `json:"drains"`
	Supervisor struct {
		Action       string `json:"action"`
		SupervisorID string `json:"supervisor_id"`
		TerminalID   string `json:"terminal_id"`
	} `json:"supervisor"`
}

func TestITIsoDrainDaemonAndUpDownLifecycle(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-ISO-03",
		Boundary: "isolation",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/drains/spec.md#Detached drain daemon control (`lotan drain start|stop|restart|logs`)",
			"openspec/specs/lotan/cli/drains/spec.md#Combined startup and shutdown (`lotan up` / `lotan down`)",
		},
		RegressionBead: "lotan-hk8y",
	})
	e := NewEnv(t)
	isoWriteLifecycle(t, e.Home)
	e.InstallShim("bd", &BdState{Actor: "itest"})
	isoHome(e)
	writeFile(t, filepath.Join(e.Home, ".lotan", "config.toml"),
		"[supervisor]\nid = \"sup-itest\"\ncommand = [\"pi\", \"/skill:lotan-supervisor\"]\n", 0o600)

	// A daemon outlives its test only by mistake: stop whatever still holds the lock.
	var stateDir string
	t.Cleanup(func() {
		if stateDir == "" {
			return
		}
		if probe, err := election.Probe(stateDir); err == nil && probe.Running && probe.PID > 0 {
			_ = syscall.Kill(probe.PID, syscall.SIGKILL)
		}
	})

	roots := map[string]string{e.Root: "<ROOT>"}
	if real, err := filepath.EvalSymlinks(e.Root); err == nil {
		roots[real] = "<ROOT>"
	}
	run := func(argv ...string) (isoLifecycleDoc, string) {
		t.Helper()
		res := e.Run(ctx, e.Home, bins.Lotan, append([]string{"--json"}, argv...)...)
		if res.Code != 0 {
			t.Fatalf("lotan %v: exit %d\nstdout: %s\nstderr: %s", argv, res.Code, res.Stdout, res.Stderr)
		}
		var doc isoLifecycleDoc
		if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
			t.Fatalf("decode lotan %v: %v\n%s", argv, err, res.Stdout)
		}
		return doc, res.Stdout
	}

	// Register the repository under an alias, then start its drain daemon from
	// outside the checkout, by that alias.
	if res := e.Run(ctx, e.Home, bins.Lotan, "repo", "register", e.Repo, "--alias", "iso"); res.Code != 0 {
		t.Fatalf("repo register: exit %d\n%s", res.Code, res.Stderr)
	}
	key := isoRepoKey(ctx, t, e, e.Repo)
	roots[key] = "<REPO_KEY>"

	// The state directory is derived before the daemon spawns, so the cleanup
	// reaps a daemon even when `drain start` fails after spawning it.
	cfg, _ := isoConfig(ctx, t, e, e.Repo)
	stateDir = cfg.StateDir
	start, raw := run("--multiplexer", "headless", "drain", "start", "iso")
	if len(start.Drains) != 1 || start.Drains[0].Action != "started" || start.Drains[0].RepoKey != key {
		t.Fatalf("drain start = %s", raw)
	}
	if got := filepath.Dir(start.Drains[0].LogPath); got != stateDir {
		t.Fatalf("drain.log is in %s, want the repository state dir %s", got, stateDir)
	}
	pid := start.Drains[0].PID
	testutil.Golden(t, "testdata/isolation/IT-ISO-03.drain-start.golden.json", isoNormalize(t, raw, roots))

	// The daemon is a detached session leader holding the loop.lock flock, and
	// logs privately.
	if holder := isoDaemonPID(t, stateDir); holder != pid {
		t.Errorf("loop.lock is held by pid %d, drain start reported %d", holder, pid)
	}
	if sid, err := unix.Getsid(pid); err != nil || sid != pid {
		t.Errorf("daemon pid %d: session %d, err %v; want a setsid session leader", pid, sid, err)
	}
	if st, err := os.Stat(start.Drains[0].LogPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("drain.log: %v, %v; want a 0600 file", st, err)
	}

	// A second start finds the election held and spawns nothing.
	again, raw := run("--multiplexer", "headless", "drain", "start", "iso")
	if len(again.Drains) != 1 || again.Drains[0].Action != "already_running" || again.Drains[0].PID != pid {
		t.Fatalf("second drain start = %s; want already_running for pid %d", raw, pid)
	}
	listed := e.Run(ctx, e.Home, bins.Lotan, "--json", "repo", "list")
	var repoList struct {
		Repos []struct {
			Key     string `json:"key"`
			Running bool   `json:"running"`
			PID     int    `json:"pid"`
		} `json:"repos"`
	}
	if err := json.Unmarshal([]byte(listed.Stdout), &repoList); err != nil || len(repoList.Repos) != 1 ||
		!repoList.Repos[0].Running || repoList.Repos[0].PID != pid || repoList.Repos[0].Key != key {
		t.Errorf("repo list = %s (%v); want the repository running as pid %d", listed.Stdout, err, pid)
	}

	// `drain logs` reads the daemon's own log.
	WaitFor(t, isoAsyncTimeout, "the daemon to log", func() bool {
		return strings.Contains(e.Run(ctx, e.Home, bins.Lotan, "drain", "logs", "iso", "--lines", "20").Stdout, "multiplexer headless")
	})

	// A restart replaces the process and keeps the election.
	restarted, raw := run("--multiplexer", "headless", "drain", "restart", "iso")
	if len(restarted.Drains) != 1 || restarted.Drains[0].Action != "restarted" || restarted.Drains[0].PID == pid {
		t.Fatalf("drain restart = %s; want a new pid after %d", raw, pid)
	}
	isoWaitGone(t, pid)
	pid = isoDaemonPID(t, stateDir)
	if pid != restarted.Drains[0].PID {
		t.Errorf("loop.lock is held by pid %d after restart, which reported %d", pid, restarted.Drains[0].PID)
	}

	// `drain stop` stops it with SIGTERM, releases the flock, and is idempotent.
	stopped, raw := run("--multiplexer", "headless", "drain", "stop", "iso")
	if len(stopped.Drains) != 1 || stopped.Drains[0].Action != "stopped" || stopped.Drains[0].PID != pid {
		t.Fatalf("drain stop = %s; want the daemon stopped", raw)
	}
	isoWaitReleased(t, stateDir)
	isoWaitGone(t, pid)
	if again, raw := run("--multiplexer", "headless", "drain", "stop", "iso"); len(again.Drains) != 1 || again.Drains[0].Action != "already_stopped" {
		t.Errorf("second drain stop = %s; want already_stopped", raw)
	}

	// `up` ensures the supervisor pane and starts the drain; `down` stops only
	// the drain; `up` again finds the supervisor running; `down --all` stops
	// the daemon and the supervisor.
	up, raw := run("--multiplexer", herdrCore, "up", "iso")
	if up.Schema != "lotan.up/v1" || up.Supervisor.Action != "started" || up.Supervisor.SupervisorID != "sup-itest" ||
		len(up.Drains) != 1 || up.Drains[0].Action != "started" {
		t.Fatalf("up = %s", raw)
	}
	testutil.Golden(t, "testdata/isolation/IT-ISO-03.up.golden.json", isoNormalize(t, raw, roots))
	upPID := isoDaemonPID(t, stateDir)
	if upPID != up.Drains[0].PID {
		t.Errorf("up reported pid %d, loop.lock names %d", up.Drains[0].PID, upPID)
	}

	down, raw := run("--multiplexer", herdrCore, "down", "iso")
	if down.Schema != "lotan.down/v1" || down.Supervisor.Action != "skipped" || len(down.Drains) != 1 || down.Drains[0].Action != "stopped" {
		t.Fatalf("down = %s", raw)
	}
	testutil.Golden(t, "testdata/isolation/IT-ISO-03.down.golden.json", isoNormalize(t, raw, roots))
	isoWaitReleased(t, stateDir)
	isoWaitGone(t, upPID)
	if sup := isoTerminal(t, e, up.Supervisor.TerminalID); !sup.Alive {
		t.Error("down without --supervisor stopped the supervisor pane")
	}

	up, raw = run("--multiplexer", herdrCore, "up", "iso")
	if up.Supervisor.Action != "already_running" || len(up.Drains) != 1 || up.Drains[0].Action != "started" {
		t.Fatalf("second up = %s; want the supervisor already_running and the drain started", raw)
	}
	upPID = isoDaemonPID(t, stateDir)

	all, raw := run("--multiplexer", herdrCore, "down", "--all")
	if all.Supervisor.Action != "stopped" || len(all.Drains) != 1 || all.Drains[0].Action != "stopped" {
		t.Fatalf("down --all = %s", raw)
	}
	testutil.Golden(t, "testdata/isolation/IT-ISO-03.down-all.golden.json", isoNormalize(t, raw, roots))
	isoWaitReleased(t, stateDir)
	isoWaitGone(t, upPID)
	if sup := isoHcState(e).Terminals; len(sup) != 0 {
		t.Errorf("hc terminals after down --all = %+v; want the supervisor pane removed", sup)
	}
}

// isoDeprecation matches one deprecation warning of a deprecated
// [supervisor.runtime] key.
var isoDeprecation = regexp.MustCompile(`\[supervisor\.runtime\] (vault_renew_enabled|vault_address|tmp_cleanup_enabled) is deprecated; use (\[supervisor\.[a-z_]+\] [a-z_]+)`)

func TestITIso04ConfigAndScope(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-ISO-04",
		Boundary: "isolation",
		SpecRefs: []string{
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Deprecated `[supervisor.runtime]` Vault and `/tmp` keys warn and fall back",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#`[supervisor.vault]` and `[supervisor.host_hygiene]` are the single sources of truth",
			"openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Per-repository `[supervisor.runtime]` layering",
			"openspec/specs/lotan/cli/release/spec.md#Auto-scoped multi-repo `lotan supervisor run` and `self-release` conductor rollout",
		},
		RegressionBead: "lotan-9fmf",
	})
	t.Run("precedence", func(t *testing.T) {
		runITIso04ConfigPrecedence(t, ctx)
	})
	t.Run("scope", func(t *testing.T) {
		runITIso04OutsideRepoScope(t, ctx)
	})
}

func runITIso04ConfigPrecedence(t *testing.T, ctx context.Context) {
	e := NewEnv(t)
	e.InstallShim("bd", &BdState{Actor: "itest"})
	e.InstallShim("agy", &AgyState{})
	key := isoRepoKey(ctx, t, e, e.Repo)
	readFixture := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("testdata", "isolation", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	writeFile(t, filepath.Join(e.Home, ".lotan", "config.toml"), readFixture("IT-ISO-04.user.config.toml"), 0o600)
	writeFile(t, filepath.Join(e.Home, ".lotan", "repos", key, "config.toml"), readFixture("IT-ISO-04.repo.config.toml"), 0o600)
	const deprecatedValue, authoritativeValue = "vault.deprecated.itest", "vault.authoritative.itest"

	// The authoritative tables win over the deprecated keys, which fall back
	// only where the authoritative table is silent.
	doc, res := isoConfig(ctx, t, e, e.Repo)
	if got := doc.Supervisor.Vault; !got.Enabled || !strings.Contains(got.Address, authoritativeValue) {
		t.Errorf("supervisor.vault = %+v; want enabled (deprecated fallback) at the authoritative address", got)
	}
	if doc.Supervisor.HostHygiene.Enabled {
		t.Error("supervisor.host_hygiene.enabled = true; the authoritative false must beat tmp_cleanup_enabled = true")
	}

	// One warning per deprecated key, naming the user-global file, the key and
	// its replacement, and never a value.
	warned := map[string]string{}
	for _, m := range isoDeprecation.FindAllStringSubmatch(res.Stderr, -1) {
		if _, dup := warned[m[1]]; dup {
			t.Errorf("deprecation of %s warned twice:\n%s", m[1], res.Stderr)
		}
		warned[m[1]] = m[2]
	}
	wantWarned := map[string]string{
		"vault_renew_enabled": "[supervisor.vault] enabled",
		"vault_address":       "[supervisor.vault] address",
		"tmp_cleanup_enabled": "[supervisor.host_hygiene] enabled",
	}
	if len(warned) != len(wantWarned) {
		t.Errorf("deprecation warnings = %v; want %v\n%s", warned, wantWarned, res.Stderr)
	}
	for k, repl := range wantWarned {
		if warned[k] != repl {
			t.Errorf("deprecation of %s names replacement %q, want %q", k, warned[k], repl)
		}
	}
	if !strings.Contains(res.Stderr, filepath.Join(e.Home, ".lotan", "config.toml")) {
		t.Errorf("deprecation warnings do not name the user-global file:\n%s", res.Stderr)
	}
	for _, leak := range []string{deprecatedValue, authoritativeValue} {
		if strings.Contains(res.Stderr, leak) {
			t.Errorf("a warning echoes the configured value %q:\n%s", leak, res.Stderr)
		}
	}

	// `supervisor run` resolves [supervisor.runtime] through the same stack:
	// inside the repository its per-repo model overrides the user-global one;
	// outside every repository the user-global model applies.
	outside := filepath.Join(e.Root, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	agyModels := func(want int) []string {
		t.Helper()
		var models []string
		WaitFor(t, isoAsyncTimeout, "the supervisor harness to start", func() bool {
			var st AgyState
			e.ReadShimState("agy", &st)
			models = models[:0]
			for _, c := range st.Commands {
				if c.Method == "session/set_model" {
					models = append(models, c.ModelID)
				}
			}
			return len(models) >= want
		})
		return slices.Clone(models)
	}
	inRepo := e.Start("supervisor run (repo)", e.Repo, bins.Lotan, "supervisor", "run", "--id", "sup-r")
	if got := agyModels(1); got[0] != "itest-repo" {
		t.Errorf("model inside the repository = %q, want the per-repo itest-repo", got[0])
	}
	inRepo.Stop()
	e.Start("supervisor run (user)", outside, bins.Lotan, "supervisor", "run", "--id", "sup-u")
	if got := agyModels(2); got[1] != "itest-global" {
		t.Errorf("model outside any repository = %q, want the user-global itest-global", got[1])
	}
	for _, leak := range []string{deprecatedValue, authoritativeValue} {
		if strings.Contains(inRepo.Output(), leak) {
			t.Errorf("supervisor run echoes the configured value %q:\n%s", leak, inRepo.Output())
		}
	}
}

func runITIso04OutsideRepoScope(t *testing.T, ctx context.Context) {
	e := NewEnv(t)
	alpha, beta := isoSiblingRepo(t, e, "alpha"), isoSiblingRepo(t, e, "beta")
	e.InstallShim("bd", &BdState{Actor: "itest"})
	e.InstallShim("agy", &AgyState{EscalateTriage: bins.Lotan})
	isoHome(e)

	// A third repository lives on another host (its own HOME) and reaches this
	// one only through the Hub: its conductor reports a pending question there.
	srv := e.StartServer()
	hubConfig := "[server]\nenabled = true\naddress = " + strconv.Quote(srv.Addr) + "\ntoken_file = " + strconv.Quote(srv.TokenFile) + "\n"
	writeFile(t, filepath.Join(e.Home, ".lotan", "config.toml"), "[multiplexer]\nbackend = \"herdr-core\"\n", 0o600)
	remote := NewEnv(t)
	remote.InstallShim("bd", &BdState{Actor: "itest"})
	isoWriteLifecycle(t, remote.Home)
	writeFile(t, filepath.Join(remote.Home, ".lotan", "config.toml"), hubConfig, 0o600)
	remoteKey := isoRepoKey(ctx, t, remote, remote.Repo)
	remoteQ := ""
	if res := remote.Run(ctx, remote.Repo, bins.Lotan, "--json", "ask", "--run", "remote-1", "--question", "which way on the remote host?", "--no-wait"); res.Code != 0 {
		t.Fatalf("ask on the remote host: exit %d\n%s", res.Code, res.Stderr)
	} else {
		var doc struct {
			QuestionID string `json:"question_id"`
		}
		if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil || doc.QuestionID == "" {
			t.Fatalf("decode the remote ask: %v\n%s", err, res.Stdout)
		}
		remoteQ = doc.QuestionID
	}
	remote.Start("remote conductor", remote.Repo, bins.Lotan, "--multiplexer", "headless", "serve")
	// A client is listed before its first StateReport push, and the supervisor
	// reconciles prompts once at start-up and then only every 15s: wait until
	// the Hub holds the remote repository's pending question.
	WaitFor(t, isoAsyncTimeout, "the remote repository's state, with its question, on the Hub", func() bool {
		code, body := srv.Get(t, "/api/v1/clients", true)
		if code != 200 {
			return false
		}
		var list struct {
			Clients []struct {
				ClientID string `json:"clientId"`
				RepoKey  string `json:"repoKey"`
			} `json:"clients"`
		}
		if err := json.Unmarshal([]byte(body), &list); err != nil {
			t.Fatalf("decode GET /api/v1/clients: %v\n%s", err, body)
		}
		for _, c := range list.Clients {
			if c.RepoKey != remoteKey || c.ClientID == "" {
				continue
			}
			code, state := srv.Get(t, "/api/v1/clients/"+url.PathEscape(c.ClientID)+"/state", true)
			return code == 200 && strings.Contains(state, remoteQ)
		}
		return false
	})

	// beta's own layered config keeps its state in a directory of its own;
	// alpha keeps the default. Only a supervisor that loads each repository's
	// config independently can find both repositories' questions.
	betaState := filepath.Join(e.Root, "beta-state")
	betaKey := isoRepoKey(ctx, t, e, beta)
	writeFile(t, filepath.Join(e.Home, ".lotan", "repos", betaKey, "config.toml"), "state_dir = "+strconv.Quote(betaState)+"\n", 0o600)
	alphaKey := isoRepoKey(ctx, t, e, alpha)

	ask := func(dir, run string) string {
		t.Helper()
		res := e.Run(ctx, dir, bins.Lotan, "--json", "ask", "--run", run, "--question", "which way in "+filepath.Base(dir)+"?", "--no-wait")
		var doc struct {
			QuestionID string `json:"question_id"`
		}
		if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil || res.Code != 0 || doc.QuestionID == "" {
			t.Fatalf("ask in %s: exit %d (%v)\nstdout: %s\nstderr: %s", dir, res.Code, err, res.Stdout, res.Stderr)
		}
		return doc.QuestionID
	}
	alphaQ, betaQ := ask(alpha, "alpha-1"), ask(beta, "beta-1")
	for _, dir := range []string{alpha, beta} {
		if res := e.Run(ctx, dir, bins.Lotan, "repo", "register", dir); res.Code != 0 {
			t.Fatalf("repo register %s: exit %d\n%s", dir, res.Code, res.Stderr)
		}
	}
	if doc, _ := isoConfig(ctx, t, e, beta); doc.StateDir != betaState {
		t.Fatalf("beta state dir = %s, want its configured %s", doc.StateDir, betaState)
	}

	outside := filepath.Join(e.Root, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	// Standalone out-of-repo mode ([server] disabled): reads ~/.lotan/repos.json
	// using each repository's layered config.
	sup := e.Start("supervisor run (local)", outside, bins.Lotan, "supervisor", "run", "--id", "sup-f")

	localKeys := map[string]string{
		"question:" + alphaKey + ":alpha-1:" + alphaQ: "alpha",
		"question:" + betaKey + ":beta-1:" + betaQ:    "beta",
	}
	WaitFor(t, isoAsyncTimeout, "a prompt pane for each registered local repository's question", func() bool {
		seen := map[string]bool{}
		for _, term := range isoHcState(e).Terminals {
			key := term.Labels["lotan.prompt_key"]
			if _, ok := localKeys[key]; ok && term.Labels["lotan.prompt_supervisor"] == "sup-f" {
				seen[key] = true
			}
		}
		return len(seen) == len(localKeys)
	})
	if got := len(isoHcState(e).Terminals); got != len(localKeys) {
		t.Errorf("hc holds %d terminals, want exactly the %d local prompt panes", got, len(localKeys))
	}

	// The plugin skill surface was fingerprinted without a recycle, and no
	// repository was skipped or unreadable.
	var state struct {
		SupervisorID      string `json:"supervisor_id"`
		PluginFingerprint string `json:"plugin_fingerprint"`
		RecyclePending    bool   `json:"recycle_pending"`
	}
	raw, err := os.ReadFile(filepath.Join(e.Home, ".lotan", "supervisor", "runtime-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode runtime-state.json: %v", err)
	}
	if state.SupervisorID != "sup-f" || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(state.PluginFingerprint) || state.RecyclePending {
		t.Errorf("runtime state = %+v; want sup-f with a SHA-256 plugin fingerprint and no pending recycle", state)
	}
	for _, bad := range []string{"skipping", "unavailable", "warning"} {
		if strings.Contains(sup.Output(), bad) {
			t.Errorf("supervisor output mentions %q:\n%s", bad, sup.Output())
		}
	}
	sup.Stop()

	// Thin server-backed mode ([server] enabled): reads live Hub clients alone
	// and never inspects local repositories on disk.
	supTokenFile := filepath.Join(e.Root, "sup-thin.token")
	writeFile(t, supTokenFile, mintToken(t, srv, "sup-thin", "supervisor", "*")+"\n", 0o600)
	writeFile(t, filepath.Join(e.Home, ".lotan", "config.toml"), "[multiplexer]\nbackend = \"herdr-core\"\n\n"+hubConfig+"supervisor_token_file = "+strconv.Quote(supTokenFile)+"\n", 0o600)
	supThin := e.Start("supervisor run (thin)", outside, bins.Lotan, "supervisor", "run", "--id", "sup-thin")
	remotePromptKey := "question:" + remoteKey + ":remote-1:" + remoteQ
	WaitFor(t, isoAsyncTimeout, "a prompt pane for the remote Hub client's question", func() bool {
		for _, term := range isoHcState(e).Terminals {
			if term.Labels["lotan.prompt_key"] == remotePromptKey && term.Labels["lotan.prompt_supervisor"] == "sup-thin" {
				return true
			}
		}
		return false
	})
	for _, term := range isoHcState(e).Terminals {
		if term.Labels["lotan.prompt_supervisor"] == "sup-thin" && term.Labels["lotan.prompt_key"] != remotePromptKey {
			t.Errorf("thin supervisor opened unexpected local prompt pane %q", term.Labels["lotan.prompt_key"])
		}
	}
	for _, bad := range []string{"skipping", "unavailable", "warning"} {
		if strings.Contains(supThin.Output(), bad) {
			t.Errorf("thin supervisor output mentions %q:\n%s", bad, supThin.Output())
		}
	}
	supThin.Stop()
}

// isoPayloadReport is the part of `lotan --json init|update --assets-only`
// the payload scenario reads.
type isoPayloadReport struct {
	OK      bool     `json:"ok"`
	Written []string `json:"written"`
	Refused []string `json:"refused"`
}

// TestITIsoPayloadInstallVerifyUpdateAndOverlay: the compiled lotan embeds
// the lotan-epic-acceptance workflow and formula. `init` installs them with
// the rendered workflow adapter (model invocation disabled) and none of the
// workflow's evals/ or tests/ files; `verify` never reports such repository
// side test assets as unexpected yet does report a stray asset and a
// drifted one; `update --assets-only` rewrites a drifted asset from the
// payload without a network; every .lotan/ file reference in the installed
// lotan-build formula and workflow resolves from a linked worktree without
// .lotan/; and a per-repo user overlay under ~/.lotan/overlay/repos/<key>/
// reaches the rendered adapter alone, never the bundled core workflow.
func TestITIsoPayloadInstallVerifyUpdateAndOverlay(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=spec-standard-suite
	// @spec-drift-reviewed: spec-standard-suite
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-ISO-06",
		Boundary: "isolation",
		SpecRefs: []string{
			"openspec/specs/lotan/payload/bundled-suites/spec.md#Payload bundles `lotan-epic-acceptance` workflow, formula, and per-bead scope-integrity rules",
			"openspec/specs/lotan/payload/install-and-rendering/spec.md#Skill `evals/` and `tests/` directories are excluded from the bundled payload and install verification",
			"openspec/specs/lotan/payload/install-and-rendering/spec.md#Workflow adapter rendering forwards source frontmatter",
			"openspec/specs/lotan/payload/install-and-rendering/spec.md#Canonical `.lotan/` asset root and `lotan-*` skills, workflows, and formulas",
			"openspec/specs/lotan/cli/release/spec.md#`update` and the release watch reconcile the user core and every registered consumer render",
			"openspec/specs/lotan/cli/core/spec.md#`lotan config --paths` reports the resolved asset roots",
			"openspec/specs/lotan/payload/install-and-rendering/spec.md#User-scope core, formula and rendered roots",
			"openspec/specs/lotan/payload/install-and-rendering/spec.md#Installed core references are absolute outside the source repository",
			"openspec/specs/lotan/payload/install-and-rendering/spec.md#User-level overlays with opt-in `append` and `override` modes",
			"openspec/specs/lotan/payload/bundled-suites/spec.md#The payload and user renders carry the `context-*` suite and `frontier-research-update`",
			"openspec/specs/lotan/payload/bundled-suites/spec.md#The payload and renders carry the `lotan-spec-*` suite and standalone `spec_check.py`",
		},
	})
	e := NewEnv(t)
	// The release-identical lotan, not the race-built one: the scenario is
	// about the bytes the binary embeds and writes, one process at a time, and
	// each of its commands decodes the whole payload, several times slower
	// under -race. IT-THR-02 runs the same commands on the race-built one.
	lotan := func(args ...string) Result {
		t.Helper()
		return e.Run(ctx, e.Repo, bins.ReleaseLotan, args...)
	}
	installShimAs(e, "bd", trustBdTool, &BdState{Actor: "itest"})
	const (
		workflow = ".lotan/workflows/lotan-epic-acceptance.md"
		formula  = ".beads/formulas/lotan-epic-acceptance.formula.toml"
		adapter  = ".agents/skills/lotan-epic-acceptance/SKILL.md"
	)
	pathsRes := lotan("--json", "config", "--paths")
	if pathsRes.Code != 0 {
		t.Fatalf("config --paths = %d\n%s%s", pathsRes.Code, pathsRes.Stdout, pathsRes.Stderr)
	}
	var paths struct {
		Scope        string `json:"scope"`
		CoreRoot     string `json:"core_root"`
		FormulasDir  string `json:"formulas_dir"`
		RenderedRoot string `json:"rendered_root"`
		UserLayerDir string `json:"user_layer_dir"`
		RepoLayerDir string `json:"repo_layer_dir"`
		RepoKey      string `json:"repo_key"`
	}
	if err := json.Unmarshal([]byte(pathsRes.Stdout), &paths); err != nil {
		t.Fatalf("decode config --paths: %v\n%s", err, pathsRes.Stdout)
	}
	if paths.Scope != "consumer" || paths.CoreRoot == "" || paths.FormulasDir == "" || paths.RenderedRoot == "" || paths.UserLayerDir == "" || paths.RepoLayerDir == "" || paths.RepoKey == "" {
		t.Fatalf("config --paths = %+v, want populated consumer paths", paths)
	}
	corePath := func(rel string) string { return filepath.Join(paths.CoreRoot, filepath.FromSlash(rel)) }
	formulaPath := func(rel string) string {
		return filepath.Join(paths.FormulasDir, strings.TrimPrefix(rel, ".beads/formulas/"))
	}
	renderedPath := func(rel string) string { return filepath.Join(paths.RenderedRoot, filepath.FromSlash(rel)) }
	readFile := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	report := func(res Result) isoPayloadReport {
		t.Helper()
		var doc isoPayloadReport
		if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
			t.Fatalf("decode %q: %v (stderr %s)", res.Stdout, err, res.Stderr)
		}
		return doc
	}
	const clean = "0 modified, 0 missing, 0 unexpected"

	// 1. init installs the user core, formulas and consumer render without
	// writing to the checkout; the rendered workflow adapter forwards
	// disable-model-invocation and excludes evals/ and tests/.
	res := lotan("--json", "init", "--yes")
	if res.Code != 0 {
		t.Fatalf("lotan init --yes = %d\n%s%s", res.Code, res.Stdout, res.Stderr)
	}
	doc := report(res)
	for _, want := range []string{workflow, formula} {
		if !slices.Contains(doc.Written, want) {
			t.Errorf("init wrote %d files without %s", len(doc.Written), want)
		}
	}
	for _, got := range doc.Written {
		if strings.Contains(got, "lotan-epic-acceptance/evals/") || strings.Contains(got, "lotan-epic-acceptance/tests/") {
			t.Errorf("init wrote the repository-side test asset %s", got)
		}
	}
	if skill := readFile(renderedPath(adapter)); !strings.Contains(skill, "disable-model-invocation: true") {
		t.Errorf("rendered %s lacks the forwarded disable-model-invocation frontmatter:\n%.400s", adapter, skill)
	}
	// The payload and user render carry all 20 lifecycle skills: only the four
	// *-author routers are passively advertised; the other 16 (including
	// lotan-context-{create,audit,test,eval}, lotan-spec-{create,audit,enforce}
	// and lotan-frontier-research-update) carry disable-model-invocation: true.
	for _, name := range []string{
		"lotan-context-author", "lotan-context-create", "lotan-context-audit",
		"lotan-context-test", "lotan-context-eval", "lotan-frontier-research-update",
		"lotan-spec-author", "lotan-spec-create", "lotan-spec-audit", "lotan-spec-enforce",
	} {
		if _, err := os.Stat(corePath(".lotan/skills/" + name + ".md")); err != nil {
			t.Errorf("user core lacks %s: %v", name, err)
		}
	}
	passiveLifecycle := map[string]bool{
		"lotan-skill-author":   true,
		"lotan-persona-author": true,
		"lotan-context-author": true,
		"lotan-spec-author":    true,
	}
	for _, name := range []string{
		"lotan-skill-author", "lotan-skill-create", "lotan-skill-audit", "lotan-skill-test", "lotan-skill-eval",
		"lotan-persona-author", "lotan-persona-create", "lotan-persona-audit", "lotan-persona-test", "lotan-persona-eval",
		"lotan-context-author", "lotan-context-create", "lotan-context-audit", "lotan-context-test", "lotan-context-eval",
		"lotan-spec-author", "lotan-spec-create", "lotan-spec-audit", "lotan-spec-enforce",
		"lotan-frontier-research-update",
	} {
		wrapperPath := filepath.Join(paths.CoreRoot, "rendered", ".agents", "skills", name, "SKILL.md")
		body := readFile(wrapperPath)
		hasDisable := strings.Contains(body, "disable-model-invocation: true")
		if passiveLifecycle[name] && hasDisable {
			t.Errorf("user render %s unexpectedly sets disable-model-invocation:\n%.400s", wrapperPath, body)
		}
		if !passiveLifecycle[name] && !hasDisable {
			t.Errorf("user render %s lacks disable-model-invocation: true:\n%.400s", wrapperPath, body)
		}
	}
	if _, err := os.Stat(corePath(".lotan/scripts/spec_check.py")); err != nil {
		t.Errorf("user core lacks the standalone spec checker: %v", err)
	}
	if res := lotan("verify"); res.Code != 0 || !strings.Contains(res.Stdout, clean) {
		t.Fatalf("lotan verify after init = %d, want a clean install (%s)\n%s%s", res.Code, clean, res.Stdout, res.Stderr)
	}

	// 1b. From a linked worktree without .lotan/, every .lotan/ file reference
	// in the installed lotan-build formula and workflow is absolute and resolves.
	wt := filepath.Join(e.Root, "iso06-wt")
	e.Git("worktree", "add", "--quiet", "-b", "iso06-feature", wt)
	if _, err := os.Stat(filepath.Join(wt, ".lotan")); !os.IsNotExist(err) {
		t.Fatalf("linked worktree unexpectedly has .lotan/")
	}
	coreRefRE := regexp.MustCompile(regexp.QuoteMeta(paths.CoreRoot) + `/\.lotan/[A-Za-z0-9._/-]+`)
	for _, src := range []string{
		formulaPath(".beads/formulas/lotan-build.formula.toml"),
		corePath(".lotan/workflows/lotan-build.md"),
	} {
		body := readFile(src)
		matches := coreRefRE.FindAllString(body, -1)
		if len(matches) == 0 {
			t.Errorf("%s has no absolute %s/.lotan/ references", src, paths.CoreRoot)
		}
		for _, m := range matches {
			trimmed := strings.TrimRight(m, ".,:;)")
			if _, err := os.Stat(trimmed); err != nil {
				t.Errorf("%s references %s which does not exist from linked worktree: %v", src, trimmed, err)
			}
		}
	}

	// 2. The workflow's evals/ and tests/ under the user core never count as
	// unexpected, yet a stray asset and a drifted formula are both reported.
	writeFile(t, corePath(".lotan/workflows/lotan-epic-acceptance/evals/evals.json"), "{}\n", 0o644)
	writeFile(t, corePath(".lotan/workflows/lotan-epic-acceptance/tests/test_graders.py"), "# authoring-only\n", 0o644)
	if res := lotan("verify"); res.Code != 0 || !strings.Contains(res.Stdout, clean) {
		t.Fatalf("lotan verify with the workflow's evals/ and tests/ = %d, want them ignored (%s)\n%s%s", res.Code, clean, res.Stdout, res.Stderr)
	}
	writeFile(t, corePath(".lotan/skills/stray.md"), "stray\n", 0o644)
	if res := lotan("verify"); res.Code != 1 || !strings.Contains(res.Stdout, "unexpected  .lotan/skills/stray.md") {
		t.Errorf("lotan verify with a stray skill = %d, want exit 1 naming it unexpected\n%s", res.Code, res.Stdout)
	}
	if err := os.Remove(corePath(".lotan/skills/stray.md")); err != nil {
		t.Fatal(err)
	}
	original := readFile(formulaPath(formula))
	writeFile(t, formulaPath(formula), original+"# local drift\n", 0o644)
	if res := lotan("verify"); res.Code != 1 || !strings.Contains(res.Stdout, "modified    "+formula) {
		t.Errorf("lotan verify with a drifted formula = %d, want exit 1 naming it modified\n%s", res.Code, res.Stdout)
	}

	// 3. update --assets-only restores the drifted formula from the payload
	// (no network, no swap) and leaves the evals/ and tests/ files alone.
	res = lotan("--json", "update", "--assets-only")
	if doc = report(res); res.Code != 0 || !doc.OK || !slices.Equal(doc.Written, []string{formula}) || len(doc.Refused) != 0 {
		t.Fatalf("lotan update --assets-only = %d %+v, want exactly %s rewritten\n%s", res.Code, doc, formula, res.Stderr)
	}
	if got := readFile(formulaPath(formula)); got != original {
		t.Errorf("%s after update differs from the bundled one", formula)
	}
	if _, err := os.Stat(corePath(".lotan/workflows/lotan-epic-acceptance/evals/evals.json")); err != nil {
		t.Errorf("update removed the workflow's evals file: %v", err)
	}

	// 4. A per-repo append overlay under ~/.lotan/overlay/repos/<key>/ reaches
	// the rendered adapter after update --assets-only, never the bundled core workflow.
	coreWorkflow := readFile(corePath(workflow))
	if err := os.MkdirAll(filepath.Join(paths.RepoLayerDir, "workflows"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(paths.RepoLayerDir, "overlay.toml"), "[workflows.lotan-epic-acceptance]\nmode = \"append\"\n", 0o600)
	writeFile(t, filepath.Join(paths.RepoLayerDir, "workflows", "lotan-epic-acceptance.md"), "Team addendum: confirm the runbook too.\n", 0o600)
	res = lotan("--json", "update", "--assets-only")
	if doc = report(res); res.Code != 0 || !doc.OK {
		t.Fatalf("lotan update --assets-only with per-repo overlay = %d %+v\n%s", res.Code, doc, res.Stderr)
	}
	skill := readFile(renderedPath(adapter))
	marker := "<!-- lotan-overlay-append: repo-user:" + filepath.Join(paths.RepoLayerDir, "workflows", "lotan-epic-acceptance.md") + " -->"
	if i, j := strings.Index(skill, marker), strings.Index(skill, "Team addendum: confirm the runbook too."); i < 0 || j < i {
		t.Errorf("rendered %s lacks the append marker followed by the addendum:\n%s", adapter, skill)
	}
	if got := readFile(corePath(workflow)); got != coreWorkflow {
		t.Errorf("the overlay changed the bundled workflow %s", workflow)
	}
	if res := lotan("verify"); res.Code != 0 || !strings.Contains(res.Stdout, clean) {
		t.Errorf("lotan verify after the overlay render = %d, want clean (%s)\n%s", res.Code, clean, res.Stdout)
	}
}

// ---- IT-ISO-07 --------------------------------------------------------------

// isoFrontmatter is the frontmatter block of a rendered adapter at path.
func isoFrontmatter(t testing.TB, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read rendered adapter: %v", err)
	}
	fm, _, ok := strings.Cut(strings.TrimPrefix(string(raw), "---\n"), "\n---\n")
	if !ok || !strings.HasPrefix(string(raw), "---\n") {
		t.Fatalf("%s has no frontmatter:\n%s", path, raw)
	}
	return fm
}

// isoFrontmatterKey is one key's value line of a frontmatter block.
func isoFrontmatterKey(fm, key string) string {
	for line := range strings.SplitSeq(fm, "\n") {
		if v, ok := strings.CutPrefix(line, key+": "); ok {
			return v
		}
	}
	return ""
}

// TestITIsoQABreakerHarnessIsolationAndQAPolicy: the compiled lotan renders
// the qa-breaker review persona for every harness with its shell kept and its
// edit, write and spawn tools masked: Pi through `lotan init` (excludeTools
// without bash) and Agy (run_command granted by the review_shell allowlist
// while write_file, edit_file, write_to_file, replace_file_content and
// invoke_subagent stay masked, and every other reviewer stays shell-less),
// Claude and Codex through a consumer `lotan init` with [worker] harness set
// to each, rendered into ~/.lotan/repos/<hash>/rendered/ and never the
// checkout. personaaudit refuses run_command on a reviewer outside
// review_shell, the tier floor refuses qa-breaker below capable, the installed
// payload carries no skill evals/, and the lifecycle [qa] table is resolved as
// data with layer sources, never executed, and refused when a path escapes the
// repository.
func TestITIsoQABreakerHarnessIsolationAndQAPolicy(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=agy-full-orchestration
	// itaudit:drift-reviewed=lotan-3ou1
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-ISO-07",
		Boundary: "isolation",
		SpecRefs: []string{
			"openspec/specs/lotan/payload/bundled-suites/spec.md#Bundled qa-breaker review persona with audited shell-review isolation",
			"openspec/specs/lotan/payload/bundled-suites/spec.md#Bundled QA verification, defect-fix, retro, and supervisor-defects skills and Build qa-verify gate",
			"openspec/specs/lotan/tiers/spec.md#qa-breaker capable tier binding and minimum tier floor",
			"openspec/specs/lotan/configuration/lifecycle/spec.md#Committable data-only lifecycle [qa] verification contract",
		},
		Invariant: "isolation:qa-breaker-review-shell",
	})
	e := NewEnv(t)
	e.InstallShim("bd", &BdState{})
	e.Git("-C", e.Repo, "remote", "set-url", "origin", "https://github.com/tehomio/lotan.git")
	writeFile(t, filepath.Join(e.Repo, "internal", "payload", "gen", "main.go"), "package main\n", 0o644)
	// Use the release-identical lotan for payload extraction here (IT-THR-02
	// exercises init/verify/update with the race-built lotan).
	lotan := func(dir string, args ...string) Result {
		t.Helper()
		return e.Run(ctx, dir, bins.ReleaseLotan, args...)
	}
	if res := lotan(e.Repo, "init", "--yes"); res.Code != 0 {
		t.Fatalf("lotan init --yes: exit %d\n%s\n%s", res.Code, res.Stdout, res.Stderr)
	}

	// ---- Pi and Agy (repo scope) ----
	pi := isoFrontmatter(t, filepath.Join(e.Repo, ".agents", "agents", "qa-breaker.md"))
	if ex := isoFrontmatterKey(pi, "excludeTools"); !strings.Contains(ex, "edit") || !strings.Contains(ex, "write") || strings.Contains(ex, "bash") {
		t.Errorf("Pi qa-breaker excludeTools = %q, want edit and write masked with bash kept", ex)
	}
	agyTools := func(persona string) string {
		return isoFrontmatterKey(isoFrontmatter(t, filepath.Join(e.Repo, ".agents", "agy-agents", "agy-"+persona+".md")), "tools")
	}
	qa := agyTools("qa-breaker")
	if !strings.Contains(qa, "run_command") {
		t.Errorf("Agy qa-breaker tools = %s, want run_command from review_shell", qa)
	}
	for _, mutating := range []string{"write_file", "edit_file", "write_to_file", "replace_file_content", "invoke_subagent"} {
		if strings.Contains(qa, mutating) {
			t.Errorf("Agy qa-breaker tools = %s grants %s", qa, mutating)
		}
	}
	if tv := agyTools("test-verifier"); strings.Contains(tv, "run_command") {
		t.Errorf("Agy test-verifier tools = %s, want a reviewer outside review_shell kept shell-less", tv)
	}
	for _, path := range []string{".lotan/personas/qa-breaker.md", ".lotan/skills/lotan-qa-verify.md", ".lotan/skills/lotan-supervisor-defects.md",
		".lotan/skills/lotan-defect-fix.md", ".lotan/skills/lotan-defect-retro.md"} {
		if _, err := os.Stat(filepath.Join(e.Repo, path)); err != nil {
			t.Errorf("installed payload lacks %s: %v", path, err)
		}
	}
	_ = filepath.WalkDir(filepath.Join(e.Repo, ".lotan"), func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() && (d.Name() == "evals" || d.Name() == "tests") {
			t.Errorf("installed payload carries %s", path)
		}
		return nil
	})

	// ---- personaaudit refuses a shell on a reviewer outside review_shell ----
	tvPath := filepath.Join(e.Repo, ".agents", "agy-agents", "agy-test-verifier.md")
	tvBody, err := os.ReadFile(tvPath)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, tvPath, strings.Replace(string(tvBody), "tools: [read_file]", "tools: [read_file, run_command]", 1), 0o644)
	res := lotan(e.Repo, "persona", "audit", ".", "--json")
	var audit struct {
		Findings []struct {
			Path string `json:"path"`
			Rule string `json:"rule"`
		} `json:"findings"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &audit); err != nil {
		t.Fatalf("persona audit --json: exit %d, %v\n%s\n%s", res.Code, err, res.Stdout, res.Stderr)
	}
	var shellFindings []string
	for _, f := range audit.Findings {
		if f.Rule == "review-agy-mutating-tool" {
			shellFindings = append(shellFindings, f.Path)
		}
	}
	if res.Code != 1 || !slices.Equal(shellFindings, []string{".agents/agy-agents/agy-test-verifier.md"}) {
		t.Errorf("persona audit: exit %d, review-agy-mutating-tool findings %v; want exit 1 flagging test-verifier only", res.Code, shellFindings)
	}
	writeFile(t, tvPath, string(tvBody), 0o644)

	// ---- the qa-breaker tier floor ----
	tiers := filepath.Join(e.Repo, ".agents", "tiers.toml")
	writeFile(t, tiers, "[personas.qa-breaker]\ntier = \"efficient\"\n", 0o644)
	if res := lotan(e.Repo, "init", "--yes"); res.Code != 2 || !strings.Contains(res.Stderr, `"qa-breaker"`) || !strings.Contains(res.Stderr, `"capable"`) {
		t.Errorf("init with qa-breaker on efficient: exit %d, stderr %q; want exit 2 naming qa-breaker and the capable floor", res.Code, res.Stderr)
	}
	if err := os.Remove(tiers); err != nil {
		t.Fatal(err)
	}

	// ---- [qa] is data: resolved with sources, never executed ----
	marker := filepath.Join(e.Root, "qa-probe-ran")
	lifecycle := filepath.Join(e.Repo, ".agents", "lifecycle.toml")
	writeFile(t, lifecycle, fmt.Sprintf("[qa]\nenabled = true\npaths = [\"internal/\"]\nprobe_command = \"touch %s\"\nsetup_command = \"touch %s\"\nmax_probes = 4\n", marker, marker), 0o644)
	res = lotan(e.Repo, "--json", "status")
	var status struct {
		Lifecycle struct {
			QA map[string]struct {
				Value  any    `json:"value"`
				Source string `json:"source"`
			} `json:"qa"`
		} `json:"lifecycle"`
	}
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &status) != nil {
		t.Fatalf("lotan --json status: exit %d\n%s\n%s", res.Code, res.Stdout, res.Stderr)
	}
	q := status.Lifecycle.QA
	if q["enabled"].Value != true || q["enabled"].Source != "repo" || q["max_probes"].Value != float64(4) ||
		q["timeout_seconds"].Value != float64(300) || q["timeout_seconds"].Source != "core" || q["probe_command"].Source != "repo" {
		t.Errorf("status lifecycle.qa = %+v, want the repo [qa] over core defaults", q)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("resolving [qa] ran its probe or setup command")
	}
	writeFile(t, lifecycle, "[qa]\nenabled = true\npaths = [\"../escape\"]\n", 0o644)
	if res := lotan(e.Repo, "status"); res.Code != 2 || !strings.Contains(res.Stderr, "qa.paths") {
		t.Errorf("status with an escaping [qa] path: exit %d, stderr %q; want exit 2 naming qa.paths", res.Code, res.Stderr)
	}

	// ---- Claude and Codex (consumer, rendered outside the checkout) ----
	consumer := isoSiblingRepo(t, e, "consumer")
	for _, harness := range []string{"claude", "codex"} {
		cfg := filepath.Join(e.Root, harness+".toml")
		writeFile(t, cfg, "[worker]\nharness = \""+harness+"\"\n", 0o600)
		res := lotan(consumer, "--json", "--config", cfg, "init", "--yes")
		var doc struct {
			OK           bool   `json:"ok"`
			RenderedRoot string `json:"rendered_root"`
		}
		if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &doc) != nil || !doc.OK || doc.RenderedRoot == "" {
			t.Fatalf("init with %s: exit %d\n%s\n%s", harness, res.Code, res.Stdout, res.Stderr)
		}
		switch harness {
		case "claude":
			claude := isoFrontmatter(t, filepath.Join(doc.RenderedRoot, ".claude", "agents", "qa-breaker.md"))
			if dis := isoFrontmatterKey(claude, "disallowedTools"); !strings.Contains(dis, "Write") || !strings.Contains(dis, "Edit") || strings.Contains(dis, "Bash") {
				t.Errorf("Claude qa-breaker disallowedTools = %q, want Edit and Write masked with Bash kept", dis)
			}
			if _, err := os.Stat(filepath.Join(doc.RenderedRoot, ".claude/skills/lotan-qa-verify/SKILL.md")); err != nil {
				t.Errorf("consumer render lacks .claude/skills/lotan-qa-verify/SKILL.md: %v", err)
			}
		case "codex":
			for _, skill := range []string{".codex/skills/lotan-qa-verify/SKILL.md", ".codex/skills/lotan-supervisor-defects/SKILL.md"} {
				if _, err := os.Stat(filepath.Join(doc.RenderedRoot, skill)); err != nil {
					t.Errorf("consumer render lacks %s: %v", skill, err)
				}
			}
		}
	}
	if out := e.Git("-C", consumer, "status", "--porcelain"); strings.Contains(out, ".claude") || strings.Contains(out, ".codex") || strings.Contains(out, ".agents/") {
		t.Errorf("consumer init wrote harness adapters into the checkout:\n%s", out)
	}
}
