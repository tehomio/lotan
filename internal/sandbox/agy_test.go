package sandbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
)

// assertNoSecretInDir walks dir on the host and fails if any regular file
// contains secret.
func assertNoSecretInDir(t *testing.T, dir, secret string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 || d.IsDir() {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if strings.Contains(string(b), secret) {
			t.Errorf("secret bytes leaked into %s", path)
		}
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("walk %s: %v", dir, err)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt
func TestSandboxAgyNonAgyKeepsGeminiMasked(t *testing.T) {
	home := fakeAgyHome(t)
	gemini := filepath.Join(home, ".gemini")
	piAuth := filepath.Join(home, ".pi/agent/auth.json")

	for _, harness := range []string{"pi", "claude", "codex", "generic", ""} {
		t.Run("harness="+harness, func(t *testing.T) {
			spec := Spec{
				WorktreeDir:     t.TempDir(),
				HomeDir:         home,
				Harness:         harness,
				ExtraRW:         []string{"~"},
				AllowPiFailover: true, // must be ignored for non-agy harnesses
			}

			// bwrap: ~/.gemini must be masked via --tmpfs, never mounted RO/RW.
			bres := bwrapWrap(t, fakeHost("linux"), spec)
			ms := bwrapMounts(t, bres.Argv)
			_, gm := lastMount(ms, gemini)
			if gm.op != "--tmpfs" {
				t.Errorf("bwrap harness=%q: ~/.gemini last mount = %+v, want --tmpfs", harness, gm)
			}
			for _, m := range ms {
				if m.dest != gemini && within(m.dest, gemini) {
					t.Errorf("bwrap harness=%q: unexpected mount under ~/.gemini: %+v", harness, m)
				}
			}
			if harness != "pi" {
				_, pm := lastMount(ms, piAuth)
				if pm.op != "--ro-bind" || pm.src != "/dev/null" {
					t.Errorf("bwrap harness=%q: ~/.pi/agent/auth.json last mount = %+v, want /dev/null mask", harness, pm)
				}
			}

			// seatbelt: ~/.gemini must be denied, with no allow rule under it and no LOTAN_AGY_* env.
			sres, prof := seatbeltWrap(t, fakeHost("darwin"), spec)
			if !strings.Contains(prof, "(subpath "+sbString(gemini)+")") {
				t.Errorf("seatbelt harness=%q: profile missing ~/.gemini deny:\n%s", harness, prof)
			}
			if strings.Contains(prof, "antigravity-oauth-token-unified") {
				t.Errorf("seatbelt harness=%q: profile unexpectedly mentions staged agy token:\n%s", harness, prof)
			}
			if _, ok := sres.EnvOverrides[AgyGeminiDirEnv]; ok {
				t.Errorf("seatbelt harness=%q: unexpected %s env override", harness, AgyGeminiDirEnv)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt
func TestSandboxAgyRequiresValidAppDataDir(t *testing.T) {
	home := fakeAgyHome(t)
	regFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(regFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	symTarget := t.TempDir()
	symLink := filepath.Join(t.TempDir(), "sym-data")
	if err := os.Symlink(symTarget, symLink); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		dir  string
	}{
		{"empty", ""},
		{"relative", "agy-data"},
		{"control char", "/tmp/agy\ndata"},
		{"root", "/"},
		{"home", home},
		{"host gemini root", filepath.Join(home, ".gemini")},
		{"inside host gemini", filepath.Join(home, ".gemini/antigravity-cli")},
		{"regular file", regFile},
		{"symlink", symLink},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := Spec{
				WorktreeDir:   t.TempDir(),
				HomeDir:       home,
				Harness:       config.WorkerHarnessAgy,
				AgyAppDataDir: tc.dir,
			}
			if _, err := (bwrap{bin: "bwrap", host: fakeHost("linux")}).Wrap([]string{"agy"}, spec); !errors.Is(err, errs.Configf("")) {
				t.Errorf("bwrap(%s): err = %v, want config error", tc.name, err)
			}
			host := fakeHost("darwin")
			host.TempDir = t.TempDir()
			if _, err := (seatbelt{bin: "sandbox-exec", host: host}).Wrap([]string{"agy"}, spec); !errors.Is(err, errs.Configf("")) {
				t.Errorf("seatbelt(%s): err = %v, want config error", tc.name, err)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt
func TestSandboxAgyBwrapConfinement(t *testing.T) {
	home := fakeAgyHome(t)
	runDir := filepath.Join(home, ".lotan/repos/k/state/runs/run-1")
	appDataDir := filepath.Join(runDir, "agy-data")
	if err := os.MkdirAll(appDataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := Spec{
		WorktreeDir:   t.TempDir(),
		StateRunDir:   runDir,
		HomeDir:       home,
		Harness:       config.WorkerHarnessAgy,
		AgyAppDataDir: appDataDir,
		ExtraRW:       []string{"~"},
	}

	res := bwrapWrap(t, fakeHost("linux"), spec, "agy", "acp")
	ms := bwrapMounts(t, res.Argv)

	gemini := filepath.Join(home, ".gemini")
	homeBind := firstMount(ms, "--bind", home)
	geminiTmpfs := firstMount(ms, "--tmpfs", gemini)
	if geminiTmpfs < 0 || geminiTmpfs <= homeBind {
		t.Fatalf("want --tmpfs %s after home RW bind, got %v", gemini, ms)
	}
	if ms[geminiTmpfs].perms != "0700" {
		t.Errorf("~/.gemini tmpfs perms = %q, want 0700", ms[geminiTmpfs].perms)
	}

	appDataDest := filepath.Join(gemini, "antigravity-cli")
	appIdx, appMount := lastMount(ms, appDataDest)
	if appIdx <= geminiTmpfs || appMount.op != "--bind" || appMount.src != appDataDir {
		t.Errorf("app-data-dir mount = (%d, %+v), want --bind %s after tmpfs", appIdx, appMount, appDataDir)
	}

	// Allowlisted entries must be --ro-bind after the app-data-dir bind.
	for _, rel := range []string{
		"antigravity-cli/antigravity-oauth-token-unified",
		"antigravity-cli/installation_id",
		"antigravity-cli/bin",
		"antigravity-cli/builtin",
		"config/plugins/lotan",
		"config/config.json",
		"config/skills.json",
	} {
		dest := filepath.Join(gemini, rel)
		idx, m := lastMount(ms, dest)
		if idx <= appIdx || m.op != "--ro-bind" || m.src != dest {
			t.Errorf("staged entry %s: got (%d, %+v), want --ro-bind after app-data-dir", rel, idx, m)
		}
	}

	// Config ancestors must be created 0700 in tmpfs.
	for _, anc := range []string{filepath.Join(gemini, "config"), filepath.Join(gemini, "config/plugins")} {
		idx := firstMount(ms, "--dir", anc)
		if idx < 0 || ms[idx].perms != "0700" {
			t.Errorf("ancestor %s: want --perms 0700 --dir, got %v", anc, ms)
		}
	}

	// Forbidden host entries must never be mounted.
	for _, forbidden := range []string{
		"antigravity-cli/conversations",
		"antigravity-cli/brain",
		"antigravity-cli/conversation_summaries.db",
		"antigravity-cli/history.jsonl",
		"antigravity-cli/mcp_oauth_tokens.json",
		"antigravity-cli/daemon",
		"antigravity-cli/persistent_terminals",
		"antigravity-cli/log",
		"antigravity-cli/annotations",
		"config/mcp_config.json",
	} {
		if idx, m := lastMount(ms, filepath.Join(gemini, forbidden)); idx >= 0 {
			t.Errorf("forbidden entry %s was mounted: %+v", forbidden, m)
		}
	}

	// With AllowPiFailover false, ~/.pi is masked and auth.json is not re-bound.
	piRoot := filepath.Join(home, ".pi")
	if _, m := lastMount(ms, piRoot); m.op != "--tmpfs" {
		t.Errorf("~/.pi last mount = %+v, want --tmpfs", m)
	}
	if idx, m := lastMount(ms, filepath.Join(piRoot, "agent/auth.json")); idx >= 0 {
		t.Errorf("~/.pi/agent/auth.json must stay hidden when AllowPiFailover=false: %+v", m)
	}

	// Zero secret bytes copied into StateRunDir.
	assertNoSecretInDir(t, runDir, "super-secret-oauth-token")
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt
func TestSandboxAgyBwrapAllowPiFailover(t *testing.T) {
	home := fakeAgyHome(t)
	appDataDir := t.TempDir()
	spec := Spec{
		WorktreeDir:     t.TempDir(),
		HomeDir:         home,
		Harness:         config.WorkerHarnessAgy,
		AgyAppDataDir:   appDataDir,
		AllowPiFailover: true,
	}

	ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), spec).Argv)
	piRoot := filepath.Join(home, ".pi")
	piMask := firstMount(ms, "--tmpfs", piRoot)
	piAgentDir := firstMount(ms, "--dir", filepath.Join(piRoot, "agent"))
	piAuth := filepath.Join(piRoot, "agent/auth.json")
	piAuthIdx, piAuthMount := lastMount(ms, piAuth)

	if piMask < 0 || piAgentDir <= piMask || ms[piAgentDir].perms != "0700" {
		t.Fatalf("want --tmpfs ~/.pi then --perms 0700 --dir ~/.pi/agent, got %v", ms)
	}
	if piAuthIdx <= piAgentDir || piAuthMount.op != "--ro-bind" || piAuthMount.src != piAuth {
		t.Errorf("~/.pi/agent/auth.json mount = (%d, %+v), want --ro-bind after mask", piAuthIdx, piAuthMount)
	}
	if idx, m := lastMount(ms, filepath.Join(piRoot, "agent/sessions")); idx >= 0 {
		t.Errorf("~/.pi/agent/sessions must stay hidden: %+v", m)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt
func TestSandboxAgyBwrapNetworks(t *testing.T) {
	home := fakeAgyHome(t)
	gemini := filepath.Join(home, ".gemini")
	fp := newFakeProxy(t, false)

	cases := []struct {
		name      string
		network   string
		proxy     string
		wantPasta bool
		wantNetNS bool
		wantProxy bool
	}{
		{"full", NetworkFull, "", false, false, false},
		{"none", NetworkNone, "", false, true, false},
		{"isolated", NetworkIsolated, "", true, false, false},
		{"proxy-only", NetworkProxyOnly, fp.srv.URL, false, true, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := fakeHost("linux", "bwrap", "pasta")
			host.TempDir = t.TempDir()
			host.Executable = func() (string, error) { return "/fake/bin/lotan", nil }
			spec := Spec{
				WorktreeDir:   t.TempDir(),
				HomeDir:       home,
				Harness:       config.WorkerHarnessAgy,
				AgyAppDataDir: t.TempDir(),
				Network:       tc.network,
				Proxy:         tc.proxy,
			}
			res := bwrapWrap(t, host, spec, "agy", "acp")

			if tc.wantPasta {
				if res.Argv[0] != "/fake/bin/pasta" || !res.ProcessGroup {
					t.Fatalf("isolated: want pasta wrapper + ProcessGroup, got argv=%v pg=%v", res.Argv, res.ProcessGroup)
				}
				sep := slices.Index(res.Argv, "--")
				if sep < 0 {
					t.Fatalf("isolated: missing pasta -- separator: %v", res.Argv)
				}
				ms := bwrapMounts(t, res.Argv[sep+1:])
				if firstMount(ms, "--tmpfs", gemini) < 0 {
					t.Errorf("isolated: missing ~/.gemini tmpfs in bwrap args: %v", ms)
				}
				return
			}

			ms := bwrapMounts(t, res.Argv)
			if firstMount(ms, "--tmpfs", gemini) < 0 {
				t.Errorf("%s: missing ~/.gemini tmpfs: %v", tc.name, ms)
			}
			hasUnshareNet := slices.Contains(res.Argv, "--unshare-net")
			if hasUnshareNet != tc.wantNetNS {
				t.Errorf("%s: --unshare-net = %v, want %v", tc.name, hasUnshareNet, tc.wantNetNS)
			}
			hasBridge := slices.Contains(res.Argv, ProxyBridgeSubcommand)
			if hasBridge != tc.wantProxy {
				t.Errorf("%s: proxy bridge = %v, want %v", tc.name, hasBridge, tc.wantProxy)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt
func TestSandboxAgySeatbeltConfinement(t *testing.T) {
	home := fakeAgyHome(t)
	runDir := filepath.Join(home, ".lotan/repos/k/state/runs/run-1")
	appDataDir := filepath.Join(runDir, "agy-data")
	if err := os.MkdirAll(appDataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := Spec{
		WorktreeDir:     t.TempDir(),
		StateRunDir:     runDir,
		HomeDir:         home,
		Harness:         config.WorkerHarnessAgy,
		AgyAppDataDir:   appDataDir,
		AllowPiFailover: true,
		ExtraRW:         []string{"~"},
	}

	host := fakeHost("darwin")
	host.TempDir = t.TempDir()
	w := seatbelt{bin: "/fake/bin/sandbox-exec", host: host}
	probeArgv := []string{"/usr/bin/env", "probe-arg"}
	res, err := w.Wrap(probeArgv, spec)
	if err != nil {
		t.Fatal(err)
	}

	// Argv must never be mutated with --gemini-dir / --app-data-dir.
	if got := res.Argv[3:]; !slices.Equal(got, probeArgv) {
		t.Errorf("seatbelt mutated child argv: got %v, want %v", got, probeArgv)
	}

	wantGeminiDir := filepath.Join(runDir, "agy-gemini")
	wantAppDataDir := filepath.Join(wantGeminiDir, "antigravity-cli")
	if res.EnvOverrides[AgyGeminiDirEnv] != wantGeminiDir {
		t.Errorf("%s = %q, want %q", AgyGeminiDirEnv, res.EnvOverrides[AgyGeminiDirEnv], wantGeminiDir)
	}
	if res.EnvOverrides[AgyAppDataDirEnv] != wantAppDataDir {
		t.Errorf("%s = %q, want %q", AgyAppDataDirEnv, res.EnvOverrides[AgyAppDataDirEnv], wantAppDataDir)
	}

	// Every staged entry under agy-gemini must be a symlink pointing to the host RO entry.
	for _, rel := range []string{
		"antigravity-cli/antigravity-oauth-token-unified",
		"antigravity-cli/installation_id",
		"antigravity-cli/bin",
		"antigravity-cli/builtin",
		"config/plugins/lotan",
		"config/config.json",
		"config/skills.json",
	} {
		link := filepath.Join(wantGeminiDir, rel)
		info, err := os.Lstat(link)
		if err != nil {
			t.Fatalf("staged link %s missing: %v", rel, err)
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			t.Errorf("staged %s is not a symlink (mode=%v)", rel, info.Mode())
		}
		target, err := os.Readlink(link)
		if err != nil {
			t.Fatal(err)
		}
		if wantTarget := real(t, filepath.Join(home, ".gemini", rel)); target != wantTarget {
			t.Errorf("symlink %s -> %q, want %q", rel, target, wantTarget)
		}
	}

	// Zero secret bytes copied into StateRunDir.
	assertNoSecretInDir(t, runDir, "super-secret-oauth-token")

	rawProf, err := os.ReadFile(res.Argv[2])
	if err != nil {
		t.Fatal(err)
	}
	prof := string(rawProf)
	gemini := real(t, filepath.Join(home, ".gemini"))
	denyIdx := strings.LastIndex(prof, "(deny file-read* file-write*\n  (subpath "+sbString(gemini)+")")
	if denyIdx < 0 {
		t.Fatalf("seatbelt profile missing ~/.gemini deny:\n%s", prof)
	}
	afterDeny := prof[denyIdx:]

	// Metadata on ancestors, file-read* (never file-write*) on exact staged entries.
	for _, anc := range []string{
		gemini,
		filepath.Join(gemini, "antigravity-cli"),
		filepath.Join(gemini, "config"),
		filepath.Join(gemini, "config/plugins"),
	} {
		if !strings.Contains(afterDeny, "(literal "+sbString(anc)+")") {
			t.Errorf("seatbelt profile missing ancestor metadata rule for %s:\n%s", anc, afterDeny)
		}
	}
	for _, fileRel := range []string{
		"antigravity-cli/antigravity-oauth-token-unified",
		"antigravity-cli/installation_id",
		"config/config.json",
		"config/skills.json",
	} {
		want := "(literal " + sbString(filepath.Join(gemini, fileRel)) + ")"
		if !strings.Contains(afterDeny, want) {
			t.Errorf("seatbelt profile missing literal read rule %s:\n%s", want, afterDeny)
		}
	}
	for _, dirRel := range []string{"antigravity-cli/bin", "antigravity-cli/builtin", "config/plugins/lotan"} {
		want := "(subpath " + sbString(filepath.Join(gemini, dirRel)) + ")"
		if !strings.Contains(afterDeny, want) {
			t.Errorf("seatbelt profile missing subpath read rule %s:\n%s", want, afterDeny)
		}
	}
	if strings.Contains(afterDeny, "file-write*\n  (literal "+sbString(filepath.Join(gemini, "antigravity-cli/antigravity-oauth-token-unified"))) {
		t.Errorf("seatbelt profile unexpectedly allows write to staged token:\n%s", afterDeny)
	}
	for _, forbidden := range []string{"conversations", "mcp_oauth_tokens.json", "daemon", "mcp_config.json", "history.jsonl"} {
		if strings.Contains(prof, forbidden) {
			t.Errorf("seatbelt profile must not mention forbidden entry %q:\n%s", forbidden, prof)
		}
	}
	// AllowPiFailover re-allows only ~/.pi/agent/auth.json read-only.
	piAuth := real(t, filepath.Join(home, ".pi/agent/auth.json"))
	if !strings.Contains(prof, "(literal "+sbString(piAuth)+")") {
		t.Errorf("seatbelt profile missing ~/.pi/agent/auth.json allow rule:\n%s", prof)
	}

	// Cleanup must remove staging symlinks (and be idempotent).
	res.Cleanup()
	res.Cleanup()
	if _, err := os.Lstat(filepath.Join(wantGeminiDir, "antigravity-cli/antigravity-oauth-token-unified")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("staging symlink remained after Cleanup: err=%v", err)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt
func TestSandboxAgySeatbeltNetworks(t *testing.T) {
	home := fakeAgyHome(t)
	fp := newFakeProxy(t, false)

	// isolated must fail closed on Seatbelt.
	host := fakeHost("darwin")
	host.TempDir = t.TempDir()
	_, err := (seatbelt{bin: "/fake/bin/sandbox-exec", host: host}).Wrap([]string{"agy"}, Spec{
		WorktreeDir:   t.TempDir(),
		HomeDir:       home,
		Harness:       config.WorkerHarnessAgy,
		AgyAppDataDir: t.TempDir(),
		Network:       NetworkIsolated,
	})
	if !errors.Is(err, errs.Configf("")) {
		t.Fatalf("seatbelt isolated: err = %v, want config refusal", err)
	}

	// proxy-only must preserve BOTH proxy env overrides AND LOTAN_AGY_* env overrides.
	res, prof := seatbeltWrap(t, host, Spec{
		WorktreeDir:   t.TempDir(),
		StateRunDir:   t.TempDir(),
		HomeDir:       home,
		Harness:       config.WorkerHarnessAgy,
		AgyAppDataDir: t.TempDir(),
		Network:       NetworkProxyOnly,
		Proxy:         fp.srv.URL,
	})
	if res.EnvOverrides["HTTP_PROXY"] == "" || res.EnvOverrides[AgyGeminiDirEnv] == "" || res.EnvOverrides[AgyAppDataDirEnv] == "" {
		t.Errorf("seatbelt proxy-only EnvOverrides incomplete: %v", res.EnvOverrides)
	}
	if !strings.Contains(prof, "(deny network*)") {
		t.Errorf("seatbelt proxy-only profile missing network deny:\n%s", prof)
	}

	// full and none succeed cleanly.
	for _, net := range []string{NetworkFull, NetworkNone} {
		sres, sprof := seatbeltWrap(t, host, Spec{
			WorktreeDir:   t.TempDir(),
			StateRunDir:   t.TempDir(),
			HomeDir:       home,
			Harness:       config.WorkerHarnessAgy,
			AgyAppDataDir: t.TempDir(),
			Network:       net,
		})
		if sres.EnvOverrides[AgyGeminiDirEnv] == "" {
			t.Errorf("seatbelt %s missing %s", net, AgyGeminiDirEnv)
		}
		if net == NetworkNone && !strings.Contains(sprof, "(deny network*)") {
			t.Errorf("seatbelt none missing network deny")
		}
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt
func TestSandboxAgyRefusesEscapingSymlinks(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside-secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name            string
		setup           func(t *testing.T, home string)
		allowPiFailover bool
	}{
		{
			name: "gemini token escapes ~/.gemini",
			setup: func(t *testing.T, home string) {
				p := filepath.Join(home, ".gemini/antigravity-cli/antigravity-oauth-token-unified")
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, p); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "gemini config points into ~/.lotan",
			setup: func(t *testing.T, home string) {
				tok := filepath.Join(home, ".lotan/server.token")
				if err := os.MkdirAll(filepath.Dir(tok), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(tok, []byte("hub-secret"), 0o600); err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(home, ".gemini/config/config.json")
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(tok, p); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "gemini staged entry is dangling symlink",
			setup: func(t *testing.T, home string) {
				p := filepath.Join(home, ".gemini/antigravity-cli/installation_id")
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(home, ".gemini/does-not-exist"), p); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:            "pi failover auth escapes ~/.pi",
			allowPiFailover: true,
			setup: func(t *testing.T, home string) {
				p := filepath.Join(home, ".pi/agent/auth.json")
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, p); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			tc.setup(t, home)
			spec := Spec{
				WorktreeDir:     t.TempDir(),
				HomeDir:         home,
				Harness:         config.WorkerHarnessAgy,
				AgyAppDataDir:   t.TempDir(),
				AllowPiFailover: tc.allowPiFailover,
			}
			if _, err := (bwrap{bin: "bwrap", host: fakeHost("linux")}).Wrap([]string{"agy"}, spec); !errors.Is(err, errs.Configf("")) {
				t.Errorf("bwrap(%s): err = %v, want config refusal", tc.name, err)
			}
			host := fakeHost("darwin")
			host.TempDir = t.TempDir()
			if _, err := (seatbelt{bin: "sandbox-exec", host: host}).Wrap([]string{"agy"}, spec); !errors.Is(err, errs.Configf("")) {
				t.Errorf("seatbelt(%s): err = %v, want config refusal", tc.name, err)
			}
		})
	}
}
