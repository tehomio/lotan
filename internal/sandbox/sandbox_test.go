package sandbox

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
)

// real resolves symlinks in an existing path (macOS temp dirs live under the
// /var -> /private/var link).
func real(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// mount is one bwrap filesystem operation, parsed from argv.
type mount struct {
	op, src, dest, perms string
}

// bwrapMounts parses the filesystem operations of a bwrap argv, in order, up
// to the "--" separator.
func bwrapMounts(t *testing.T, argv []string) []mount {
	t.Helper()
	var out []mount
	perms := ""
	for i := 1; i < len(argv); i++ {
		switch a := argv[i]; a {
		case "--":
			return out
		case "--perms":
			perms = argv[i+1]
			i++
		case "--bind", "--ro-bind":
			out = append(out, mount{op: a, src: argv[i+1], dest: argv[i+2], perms: perms})
			perms = ""
			i += 2
		case "--tmpfs", "--dir", "--dev", "--proc":
			out = append(out, mount{op: a, dest: argv[i+1], perms: perms})
			perms = ""
			i++
		}
	}
	t.Fatalf("bwrap argv has no -- separator: %v", argv)
	return nil
}

// lastMount is the index and operation of the last mount onto dest, -1 if none.
func lastMount(ms []mount, dest string) (int, mount) {
	for i := len(ms) - 1; i >= 0; i-- {
		if ms[i].dest == dest {
			return i, ms[i]
		}
	}
	return -1, mount{}
}

func firstMount(ms []mount, op, dest string) int {
	return slices.IndexFunc(ms, func(m mount) bool { return m.op == op && m.dest == dest })
}

func bwrapWrap(t *testing.T, host Host, spec Spec, argv ...string) WrapResult {
	t.Helper()
	if len(argv) == 0 {
		argv = []string{"agent"}
	}
	res, err := bwrap{bin: "bwrap", host: host}.Wrap(argv, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(res.Cleanup)
	return res
}

// seatbeltWrap wraps through sandbox-exec and returns the result and the
// profile text.
func seatbeltWrap(t *testing.T, host Host, spec Spec) (WrapResult, string) {
	t.Helper()
	if host.TempDir == "" {
		host.TempDir = t.TempDir()
	}
	w := seatbelt{bin: "/fake/bin/sandbox-exec", host: host}
	res, err := w.Wrap([]string{"agent"}, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(res.Cleanup)
	raw, err := os.ReadFile(res.Argv[2])
	if err != nil {
		t.Fatal(err)
	}
	return res, string(raw)
}

func TestSandboxNoneRunsUnwrapped(t *testing.T) {
	for _, backend := range []string{"none", ""} {
		w, err := Select(config.Sandbox{Backend: backend}, fakeHost("linux"))
		if err != nil || w != nil {
			t.Errorf("backend %q: Select = %v, %v; want nil, nil", backend, w, err)
		}
	}
}

func TestSandboxFailsClosedWhenTheBinaryIsAbsent(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Sandbox
		host Host
	}{
		{"explicit bwrap", config.Sandbox{Backend: "bwrap"}, fakeHost("linux")},
		{"explicit sandbox-exec", config.Sandbox{Backend: "sandbox-exec"}, fakeHost("darwin")},
		{"auto on linux", config.Sandbox{Backend: "auto"}, fakeHost("linux")},
		{"auto on darwin", config.Sandbox{Backend: "auto"}, fakeHost("darwin")},
		{"auto with no backend for the OS", config.Sandbox{Backend: "auto"}, fakeHost("windows", "bwrap")},
		{"command program", config.Sandbox{Backend: "command", Command: []string{"jail", "--x"}}, fakeHost("linux")},
		{"command empty", config.Sandbox{Backend: "command"}, fakeHost("linux")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, err := Select(tc.cfg, tc.host)
			if err == nil || w != nil {
				t.Fatalf("Select = %v, %v; want a refusal and no wrapper", w, err)
			}
			if !errors.Is(err, errs.Configf("")) {
				t.Errorf("error %v is not a config error", err)
			}
		})
	}
}

func TestSandboxAutoPicksTheHostBackend(t *testing.T) {
	for goos, want := range map[string]string{"darwin": "sandbox-exec", "linux": "bwrap"} {
		w, err := Select(config.Sandbox{Backend: "auto"}, fakeHost(goos, "sandbox-exec", "bwrap"))
		if err != nil || w.Name() != want {
			t.Errorf("auto on %s = %v, %v; want %s", goos, w, err, want)
		}
	}
}

func TestSandboxBwrapArgv(t *testing.T) {
	home := fakeHome(t, ".ssh/", ".aws/", ".netrc")
	extra := t.TempDir()
	w, err := Select(config.Sandbox{Backend: "bwrap"}, fakeHost("linux", "bwrap"))
	if err != nil {
		t.Fatal(err)
	}
	worktree, common, run := t.TempDir(), t.TempDir(), t.TempDir()
	res, err := w.Wrap([]string{"agent", "--flag"}, Spec{
		WorktreeDir: worktree, GitCommonDir: common, StateRunDir: run, HomeDir: home,
		ExtraRW: []string{extra, filepath.Join(extra, "absent")}, Network: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Cleanup()
	joined := " " + strings.Join(res.Argv, " ") + " "
	for _, want := range []string{
		"/fake/bin/bwrap --die-with-parent --unshare-pid --unshare-ipc --unshare-uts --new-session --unshare-net " +
			"--ro-bind / / --dev /dev --proc /proc --tmpfs /tmp ",
		" --tmpfs " + filepath.Join(home, ".ssh") + " ",
		" --tmpfs " + filepath.Join(home, ".aws") + " ",
		" --ro-bind /dev/null " + filepath.Join(home, ".netrc") + " ",
		" --bind " + worktree + " " + worktree + " ",
		" --bind " + common + " " + common + " ",
		" --bind " + run + " " + run + " ",
		" --bind " + extra + " " + extra + " ",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, filepath.Join(home, ".kube")) {
		t.Errorf("masked a credential directory that does not exist: %s", joined)
	}
	if strings.Contains(joined, "absent") {
		t.Errorf("bound a path that does not exist: %s", joined)
	}
	if !strings.HasSuffix(joined, " -- agent --flag ") {
		t.Errorf("agent argv must come last, after --: %s", joined)
	}
	if len(res.EnvOverrides) != 0 || len(res.EnvUnset) != 0 {
		t.Errorf("env delta %v / %v outside proxy-only", res.EnvOverrides, res.EnvUnset)
	}
}

func TestSandboxBwrapMasksComeAfterExtraBinds(t *testing.T) {
	home := fakeHome(t, ".ssh/", ".config/gcloud/")
	res := bwrapWrap(t, fakeHost("linux"), Spec{
		WorktreeDir: t.TempDir(), HomeDir: home, Network: "full",
		ExtraRO: []string{home}, ExtraRW: []string{filepath.Join(home, ".config")},
	})
	ms := bwrapMounts(t, res.Argv)
	for _, c := range []struct{ bind, mask string }{
		{home, filepath.Join(home, ".ssh")},
		{filepath.Join(home, ".config"), filepath.Join(home, ".config/gcloud")},
	} {
		b, m := slices.IndexFunc(ms, func(m mount) bool { return m.dest == c.bind }), firstMount(ms, "--tmpfs", c.mask)
		if b < 0 || m < 0 || m < b {
			t.Errorf("mask %q must follow bind %q (bwrap applies mounts in order): %v", c.mask, c.bind, ms)
		}
	}
}

func TestSandboxBwrapNetworkPostures(t *testing.T) {
	home := fakeHome(t)
	spec := Spec{WorktreeDir: t.TempDir(), HomeDir: home}
	res := bwrapWrap(t, fakeHost("linux"), spec)
	if slices.Contains(res.Argv, "--unshare-net") {
		t.Errorf("full network: %v; want no --unshare-net", res.Argv)
	}
	spec.Network = "carrier-pigeon"
	if _, err := (bwrap{bin: "bwrap", host: fakeHost("linux")}).Wrap([]string{"a"}, spec); err == nil {
		t.Error("an unknown network posture must be refused")
	}
	spec.Network, spec.HomeDir = "full", ""
	if _, err := (bwrap{bin: "bwrap", host: fakeHost("linux")}).Wrap([]string{"a"}, spec); err == nil {
		t.Error("an unknown home must be refused: credentials could not be hidden")
	}
}

// privateHome is a home whose ~/.shachar holds a secret, the operator config,
// two runs, the scheduler run, stealth roots and the usage snapshot.
func privateHome(t *testing.T) string {
	return fakeHome(t,
		".shachar/server.token", ".shachar/config.toml", ".shachar/usage.json",
		".shachar/repos/k/state/runs/run-1/", ".shachar/repos/k/state/runs/run-2/",
		".shachar/repos/k/state/runs/_scheduler/", ".shachar/user-assets/", ".shachar/repos/k/rendered/",
		".shachar/repos/k/openspec/", ".lotan/")
}

func privateSpec(home string) Spec {
	state := filepath.Join(home, ".shachar/repos/k/state/runs")
	return Spec{
		HomeDir: home, StateRunDir: filepath.Join(state, "run-1"), SchedulerRunDir: filepath.Join(state, "_scheduler"),
		AssetsRoot: filepath.Join(home, ".shachar/user-assets"), RenderedRoot: filepath.Join(home, ".shachar/repos/k/rendered"),
		OpenSpecRoot: filepath.Join(home, ".shachar/repos/k/openspec"), RepoDir: "/elsewhere/repo",
		ExtraRO: []string{home}, ExtraRW: []string{filepath.Join(home, ".shachar/repos")},
	}
}

func TestSandboxBwrapHidesPrivateRootsExceptTheRunAllowlist(t *testing.T) {
	home := privateHome(t)
	spec := privateSpec(home)
	spec.WorktreeDir = t.TempDir()
	ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), spec).Argv)
	c := real(t, home)
	sh := filepath.Join(c, ".shachar")

	homeBind := firstMount(ms, "--ro-bind", home)
	for _, root := range []string{sh, filepath.Join(c, ".lotan")} {
		i := firstMount(ms, "--tmpfs", root)
		if i < 0 || ms[i].perms != "0700" || i < homeBind {
			t.Errorf("private root %s must be a 0700 tmpfs after the home bind: %v", root, ms)
		}
	}
	for dest, op := range map[string]string{
		filepath.Join(sh, "repos/k/state/runs/run-1"):      "--bind",
		filepath.Join(sh, "repos/k/state/runs/_scheduler"): "--bind",
		filepath.Join(sh, "repos/k/openspec"):              "--bind",
		filepath.Join(sh, "user-assets"):                   "--ro-bind",
		filepath.Join(sh, "repos/k/rendered"):              "--ro-bind",
		filepath.Join(sh, "usage.json"):                    "--ro-bind",
	} {
		if _, m := lastMount(ms, dest); m.op != op || m.src != dest {
			t.Errorf("%s: last mount %+v, want %s", dest, m, op)
		}
	}
	// Every ancestor between the tmpfs and a bind is a 0700 directory created
	// once, top-down, before the bind that needs it.
	run1 := firstMount(ms, "--bind", filepath.Join(sh, "repos/k/state/runs/run-1"))
	prev := firstMount(ms, "--tmpfs", sh)
	for _, d := range []string{"repos", "repos/k", "repos/k/state", "repos/k/state/runs"} {
		dir := filepath.Join(sh, d)
		i := firstMount(ms, "--dir", dir)
		if i < 0 || ms[i].perms != "0700" || i < prev || i > run1 {
			t.Errorf("ancestor %s: want one 0700 --dir between %d and %d, got index %d: %v", dir, prev, run1, i, ms)
		}
		if n := len(slices.DeleteFunc(slices.Clone(ms), func(m mount) bool { return m.dest != dir })); n != 1 {
			t.Errorf("ancestor %s mounted %d times", dir, n)
		}
		prev = i
	}
	// Nothing else inside the root is re-exposed: not the token, not the
	// operator config, not a sibling run, not an ExtraRW inside the root.
	for _, hidden := range []string{"server.token", "config.toml", "repos/k/state/runs/run-2"} {
		if i, _ := lastMount(ms, filepath.Join(sh, hidden)); i >= 0 {
			t.Errorf("%s is mounted inside the private root: %v", hidden, ms)
		}
	}
	if i := slices.IndexFunc(ms, func(m mount) bool { return m.op == "--bind" && m.dest == filepath.Join(sh, "repos") }); i >= 0 {
		t.Errorf("an ExtraRW path inside the private root re-exposed it: %v", ms)
	}
}

// TestSandboxReexposesTheUserLayersReadOnly: inside the masked ~/.lotan a
// consumer run reads its core and rendered roots, its own repository layer
// and the user layer's asset directories that exist — read-only, on bwrap and
// Seatbelt alike — while every config.toml (the user layer's and the
// repository layer's own), a sibling repository's layer and every server token
// (even one inside a re-exposed layer) stay hidden.
func TestSandboxReexposesTheUserLayersReadOnly(t *testing.T) {
	home := fakeHome(t, ".lotan/server.token", ".lotan/config.toml", ".lotan/user-assets/", ".lotan/repos/k/rendered/",
		".lotan/overlay/config.toml", ".lotan/overlay/skills/", ".lotan/overlay/personas/",
		".lotan/overlay/repos/acme/app/lifecycle.toml", ".lotan/overlay/repos/acme/app/hub.token",
		".lotan/overlay/repos/acme/app/config.toml", ".lotan/overlay/repos/acme/app/deploy/",
		".lotan/overlay/repos/acme/other/")
	c := filepath.Join(real(t, home), ".lotan")
	overlay := filepath.Join(c, "overlay")
	spec := Spec{
		WorktreeDir: t.TempDir(), HomeDir: home,
		AssetsRoot: filepath.Join(home, ".lotan/user-assets"), RenderedRoot: filepath.Join(home, ".lotan/repos/k/rendered"),
		UserLayerDir: filepath.Join(home, ".lotan/overlay"), RepoLayerDir: filepath.Join(home, ".lotan/overlay/repos/acme/app"),
		ServerTokenFile: filepath.Join(home, ".lotan/overlay/repos/acme/app/hub.token"),
	}
	readable := []string{
		filepath.Join(c, "user-assets"), filepath.Join(c, "repos/k/rendered"),
		filepath.Join(overlay, "skills"), filepath.Join(overlay, "personas"),
		filepath.Join(overlay, "repos/acme/app/lifecycle.toml"), filepath.Join(overlay, "repos/acme/app/deploy"),
	}
	repoConfig := filepath.Join(overlay, "repos/acme/app/config.toml")
	// A symlinked entry in the repository layer never exposes its target.
	symlinked := filepath.Join(overlay, "repos/acme/app/linked")
	if err := os.Symlink(filepath.Join(overlay, "repos/acme/other"), symlinked); err != nil {
		t.Fatal(err)
	}
	hidden := []string{
		overlay, filepath.Join(overlay, "config.toml"), filepath.Join(overlay, "workflows"), filepath.Join(overlay, "scripts"),
		filepath.Join(overlay, "repos"), filepath.Join(overlay, "repos/acme/other"), filepath.Join(c, "server.token"),
		filepath.Join(c, "config.toml"), repoConfig, symlinked,
	}
	token := filepath.Join(overlay, "repos/acme/app/hub.token")

	ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), spec).Argv)
	for _, p := range readable {
		if _, m := lastMount(ms, p); m.op != "--ro-bind" || m.src != p {
			t.Errorf("bwrap: %s last mount %+v, want a read-only bind", p, m)
		}
	}
	for _, p := range hidden {
		if i, m := lastMount(ms, p); i >= 0 && m.op != "--dir" {
			t.Errorf("bwrap: %s is re-exposed inside the private root: %+v", p, m)
		}
	}
	// No bind exposes the repository layer's config.toml, directly or through
	// an enclosing directory: it stays absent inside the private tmpfs.
	for _, m := range ms {
		if (m.op == "--ro-bind" || m.op == "--bind") && (m.dest == repoConfig || strings.HasPrefix(repoConfig, m.dest+"/")) && strings.HasPrefix(m.dest, c) {
			t.Errorf("bwrap: %s is exposed by %+v", repoConfig, m)
		}
	}
	if _, m := lastMount(ms, token); m.op != "--ro-bind" || m.src != "/dev/null" {
		t.Errorf("bwrap: the token inside the repository layer is not masked last: %+v", m)
	}

	_, profile := seatbeltWrap(t, Host{TempDir: t.TempDir()}, spec)
	at, _ := sbSection(profile, "(allow file-read-metadata\n", 0)
	_, allow := sbSection(profile, "(allow file-read*\n", at)
	for _, p := range readable {
		if !strings.Contains(allow, "(subpath "+sbString(p)+")") {
			t.Errorf("seatbelt: %s is not readable:\n%s", p, allow)
		}
	}
	for _, p := range hidden {
		if strings.Contains(allow, sbString(p)) {
			t.Errorf("seatbelt: %s is re-exposed:\n%s", p, allow)
		}
	}
	last := profile[strings.LastIndex(profile, "(deny file-read* file-write*\n"):]
	for _, p := range []string{token, filepath.Join(c, "server.token"), repoConfig} {
		if !strings.Contains(last, "(literal "+sbString(p)+")") {
			t.Errorf("seatbelt: %s is not denied last:\n%s", p, last)
		}
	}
}

func TestSandboxBwrapMasksExpandedCredentials(t *testing.T) {
	outside := t.TempDir()
	home := fakeHome(t, ".azure/", ".config/gh/", ".docker/config.json", ".bash_history",
		".claude/", ".claude.json", ".codex/", ".pi/agent/auth.json", ".gemini/")
	if err := os.Symlink(outside, filepath.Join(home, ".aws")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "missing"), filepath.Join(home, ".npmrc")); err != nil {
		t.Fatal(err)
	}
	xdg := fakeHome(t, "shachar/otlp.env", "lotan/otlp.env")
	at := func(rel string) string { return filepath.Join(home, rel) }
	cases := []struct {
		harness       string
		masked, clear []string
	}{
		{"claude", []string{at(".codex"), at(".pi/agent/auth.json")}, []string{at(".claude"), at(".claude.json")}},
		{"pi", []string{at(".codex"), at(".claude"), at(".claude.json")}, []string{at(".pi/agent/auth.json")}},
		{"", []string{at(".codex"), at(".claude"), at(".pi/agent/auth.json")}, nil},
	}
	for _, tc := range cases {
		t.Run("harness="+tc.harness, func(t *testing.T) {
			ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), Spec{
				WorktreeDir: t.TempDir(), HomeDir: home, Harness: tc.harness, XDGConfigHome: xdg,
				ExtraRW: []string{home},
			}).Argv)
			masked := func(p string) bool {
				_, m := lastMount(ms, p)
				return m.op == "--tmpfs" || (m.op == "--ro-bind" && m.src == "/dev/null")
			}
			for _, p := range append([]string{
				at(".azure"), at(".config/gh"), at(".docker/config.json"), at(".bash_history"), at(".gemini"),
				real(t, outside), // ~/.aws is a symlink: its target is what holds the secrets
				filepath.Join(xdg, "shachar/otlp.env"), filepath.Join(xdg, "lotan/otlp.env"),
			}, tc.masked...) {
				if !masked(p) {
					t.Errorf("%s is not masked: %v", p, ms)
				}
			}
			for _, p := range append([]string{at(".npmrc"), filepath.Join(home, "missing")}, tc.clear...) {
				if i, _ := lastMount(ms, p); i >= 0 {
					t.Errorf("%s must stay as it is, got mounts %v", p, ms)
				}
			}
		})
	}
}

func TestSandboxBwrapCredentialOptInIsReadOnlyAfterMasks(t *testing.T) {
	home := fakeHome(t, ".aws/credentials", ".config/shachar/otlp.env")
	aws, otlp := filepath.Join(home, ".aws"), filepath.Join(home, ".config/shachar/otlp.env")
	ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), Spec{
		WorktreeDir: t.TempDir(), HomeDir: home,
		ExtraRW:              []string{"~", "~/.aws"},
		AllowCredentialPaths: []string{"~/.aws", "~/.config/shachar/otlp.env"},
	}).Argv)
	for _, p := range []string{aws, otlp} {
		mask := slices.IndexFunc(ms, func(m mount) bool {
			return m.dest == p && (m.op == "--tmpfs" || m.src == "/dev/null")
		})
		last, m := lastMount(ms, p)
		if mask < 0 || last <= mask || m.op != "--ro-bind" || m.src != p {
			t.Errorf("%s: want a mask then a read-only re-bind last, got %v", p, ms)
		}
	}
}

func TestSandboxBwrapMasksACustomTokenFileAfterEveryBind(t *testing.T) {
	outside := t.TempDir()
	token := filepath.Join(outside, "hub.token")
	if err := os.WriteFile(token, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), Spec{
		WorktreeDir: t.TempDir(), HomeDir: fakeHome(t), ServerTokenFile: token,
		ExtraRO: []string{outside}, ExtraRW: []string{outside},
	}).Argv)
	bind := slices.IndexFunc(ms, func(m mount) bool { return m.dest == outside })
	if last, m := lastMount(ms, token); bind < 0 || last < bind || m.op != "--ro-bind" || m.src != "/dev/null" {
		t.Errorf("custom token_file %s must be masked after the bind that holds it: %v", token, ms)
	}
}

func TestSandboxMasksHubAdminTokenFiles(t *testing.T) {
	outside := t.TempDir()
	admin := filepath.Join(outside, "admin.token")
	if err := os.WriteFile(admin, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(outside, "absent.token")
	spec := Spec{
		WorktreeDir: t.TempDir(), HomeDir: fakeHome(t), ServerAdminTokenFiles: []string{admin, missing},
		ExtraRO: []string{outside},
	}
	ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), spec).Argv)
	bind := slices.IndexFunc(ms, func(m mount) bool { return m.dest == outside })
	if last, m := lastMount(ms, admin); bind < 0 || last < bind || m.op != "--ro-bind" || m.src != "/dev/null" {
		t.Errorf("admin token %s must be masked after the bind that holds it: %v", admin, ms)
	}
	_, profile := seatbeltWrap(t, Host{TempDir: t.TempDir()}, spec)
	if !strings.Contains(profile, "(literal "+sbString(real(t, admin))+")") {
		t.Errorf("seatbelt profile does not deny the admin token %s:\n%s", admin, profile)
	}
}

func TestSandboxRefusesCredentialOptInsThatExposeTheServerToken(t *testing.T) {
	home := fakeHome(t, ".shachar/server.token", ".lotan/", "custom/hub.token", "admin/hub-admin.token", "fine/")
	if err := os.Symlink(filepath.Join(home, ".shachar"), filepath.Join(home, "innocent")); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(home, "custom/hub.token")
	adminFile := filepath.Join(home, "admin/hub-admin.token")
	for _, entry := range []string{
		"~", home, "~/.shachar", "~/.lotan", "~/.shachar/server.token", "~/.lotan/server.token",
		tokenFile, filepath.Join(home, "custom"), "~/innocent", "~/innocent/server.token",
		adminFile, "~/admin",
		"relative/path", "", "~/bad\nline",
	} {
		t.Run(entry, func(t *testing.T) {
			spec := Spec{WorktreeDir: t.TempDir(), HomeDir: home, ServerTokenFile: tokenFile,
				ServerAdminTokenFiles: []string{adminFile}, AllowCredentialPaths: []string{"~/fine", entry}}
			for _, w := range []Wrapper{bwrap{bin: "bwrap", host: fakeHost("linux")},
				seatbelt{bin: "sandbox-exec", host: Host{TempDir: t.TempDir()}}} {
				res, err := w.Wrap([]string{"agent"}, spec)
				if !errors.Is(err, errs.ErrConfig) || res.Argv != nil {
					t.Errorf("%s: Wrap = %v, %v; want a config refusal", w.Name(), res.Argv, err)
				}
			}
			cfg := config.Sandbox{Backend: "bwrap", AllowCredentialPaths: []string{entry}}
			if err := ValidateHost(cfg, "", tokenFile, []string{adminFile}, home, fakeHost("linux", "bwrap")); !errors.Is(err, errs.ErrConfig) {
				t.Errorf("ValidateHost = %v; want a config refusal", err)
			}
		})
	}
}

func TestSandboxBwrapProtectsGitEscapePaths(t *testing.T) {
	common, linked := fakeGitRepo(t)
	t.Run("linked worktree", func(t *testing.T) {
		ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), Spec{
			WorktreeDir: linked, GitCommonDir: common, HomeDir: fakeHome(t),
			ExtraRW: []string{common, linked},
		}).Argv)
		lastBind := -1
		for i, m := range ms {
			if m.op == "--bind" {
				lastBind = i
			}
		}
		for _, p := range []string{
			filepath.Join(common, "hooks"), filepath.Join(common, "info"), filepath.Join(common, "config"),
			filepath.Join(common, "worktrees/wt1/config.worktree"), filepath.Join(common, "worktrees/wt1/commondir"),
			filepath.Join(linked, ".git"),
		} {
			if i, m := lastMount(ms, p); m.op != "--ro-bind" || m.src != p || i < lastBind {
				t.Errorf("%s: want a read-only bind after every writable bind, got %v", p, ms)
			}
		}
		if i, _ := lastMount(ms, filepath.Join(common, "modules")); i >= 0 {
			t.Errorf("an absent protected path must not be created on the host: %v", ms)
		}
		if _, err := os.Stat(filepath.Join(common, "modules")); err == nil {
			t.Error("wrapping created modules/ in the host Git dir")
		}
	})
	t.Run("main checkout", func(t *testing.T) {
		main := filepath.Dir(common)
		ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), Spec{
			WorktreeDir: main, GitCommonDir: common, HomeDir: fakeHome(t),
		}).Argv)
		if _, m := lastMount(ms, common); m.op != "--bind" {
			t.Errorf("the main checkout's .git must stay writable: %v", ms)
		}
		if _, m := lastMount(ms, filepath.Join(common, "hooks")); m.op != "--ro-bind" {
			t.Errorf("hooks must stay read-only in a main checkout: %v", ms)
		}
	})
	t.Run("symlinked .git", func(t *testing.T) {
		wt := t.TempDir()
		if err := os.Symlink(common, filepath.Join(wt, ".git")); err != nil {
			t.Fatal(err)
		}
		for _, w := range []Wrapper{bwrap{bin: "bwrap", host: fakeHost("linux")},
			seatbelt{bin: "sandbox-exec", host: Host{TempDir: t.TempDir()}}} {
			if _, err := w.Wrap([]string{"a"}, Spec{WorktreeDir: wt, GitCommonDir: common, HomeDir: fakeHome(t)}); !errors.Is(err, errs.ErrConfig) {
				t.Errorf("%s: a symlinked .git must be refused, got %v", w.Name(), err)
			}
		}
	})
}

func TestSandboxBwrapProxyOnlyBridgesThroughARelaySocket(t *testing.T) {
	host := fakeHost("linux")
	host.TempDir = t.TempDir()
	host.Executable = func() (string, error) { return "/opt/shachar/bin/shachar", nil }
	host.LookupEnv = envOf(map[string]string{"HTTPS_PROXY": "http://u:p%40ss@proxy.example:3128"})
	spec := Spec{WorktreeDir: t.TempDir(), HomeDir: fakeHome(t), Network: "proxy-only"}
	res := bwrapWrap(t, host, spec, "agent", "--x")

	if !slices.Contains(res.Argv, "--unshare-net") {
		t.Errorf("proxy-only needs its own network namespace: %v", res.Argv)
	}
	sep := slices.Index(res.Argv, "--")
	tail := res.Argv[sep:]
	if len(tail) != 8 || tail[1] != "/opt/shachar/bin/shachar" || tail[2] != ProxyBridgeSubcommand ||
		tail[3] != "--uds" || tail[5] != "--" || tail[6] != "agent" || tail[7] != "--x" {
		t.Fatalf("command = %v, want -- <exe> %s --uds <sock> -- agent --x", tail, ProxyBridgeSubcommand)
	}
	sock := tail[4]
	dir := filepath.Dir(sock)
	if _, m := lastMount(bwrapMounts(t, res.Argv), dir); m.op != "--bind" || m.src != dir {
		t.Errorf("the relay socket directory %s is not bound into the sandbox: %v", dir, res.Argv)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("relay dir %s: %v, %v; want 0700", dir, info, err)
	}
	if c, err := net.Dial("unix", sock); err != nil {
		t.Errorf("relay socket is not listening: %v", err)
	} else {
		_ = c.Close()
	}
	if res.EnvOverrides[ProxyUserinfoEnv] != "u:p%40ss" || strings.Contains(strings.Join(res.Argv, " "), "u:p") {
		t.Errorf("userinfo must travel in %s, never on argv: env %v argv %v", ProxyUserinfoEnv, res.EnvOverrides, res.Argv)
	}
	if !slices.Contains(res.EnvUnset, "NO_PROXY") || !slices.Contains(res.EnvUnset, "no_proxy") {
		t.Errorf("EnvUnset = %v, want NO_PROXY and no_proxy", res.EnvUnset)
	}
	res.Cleanup()
	res.Cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("cleanup left the relay dir behind: %v", err)
	}
}

func TestSandboxProxyOnlyFailsClosedWithoutAUsableUpstream(t *testing.T) {
	host := fakeHost("linux")
	host.TempDir = t.TempDir()
	host.Executable = func() (string, error) { return "/opt/shachar", nil }
	host.LookupEnv = envOf(nil)
	spec := Spec{WorktreeDir: t.TempDir(), HomeDir: fakeHome(t), Network: "proxy-only"}
	for _, w := range []Wrapper{bwrap{bin: "bwrap", host: host}, seatbelt{bin: "sandbox-exec", host: host}} {
		if res, err := w.Wrap([]string{"a"}, spec); !errors.Is(err, errs.ErrConfig) || res.Argv != nil {
			t.Errorf("%s: Wrap = %v, %v; want a config refusal", w.Name(), res.Argv, err)
		}
	}
	if left, _ := os.ReadDir(host.TempDir); len(left) != 0 {
		t.Errorf("a refused wrap left %v behind", left)
	}
}

// sbSection is the text of the first rule group starting with head at or
// after offset from; -1 when absent.
func sbSection(profile, head string, from int) (int, string) {
	i := strings.Index(profile[from:], head)
	if i < 0 {
		return -1, ""
	}
	i += from
	end := strings.Index(profile[i:], "\n)\n")
	if end < 0 {
		end = len(profile) - i
	}
	return i, profile[i : i+end]
}

func TestSandboxSeatbeltProfileOrdersRulesLastMatchWins(t *testing.T) {
	home := privateHome(t)
	if err := os.MkdirAll(filepath.Join(home, ".shachar/bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(home, ".shachar/bin/shachar")
	if err := os.WriteFile(exe, nil, 0o700); err != nil { //nolint:gosec // stands in for the binary
		t.Fatal(err)
	}
	common, linked := fakeGitRepo(t)
	spec := privateSpec(home)
	spec.WorktreeDir, spec.GitCommonDir = linked, common
	spec.ExtraRW = []string{"~", common}
	spec.AllowCredentialPaths = []string{"~/.aws"}
	spec.Network = "none"
	host := Host{TempDir: t.TempDir(), Executable: func() (string, error) { return exe, nil }}
	_, profile := seatbeltWrap(t, host, spec)
	c := real(t, home)
	sh := filepath.Join(c, ".shachar")
	q := func(kind, p string) string { return "(" + kind + " " + sbString(p) + ")" }

	steps := []struct {
		head string
		want []string
		not  []string
	}{
		{"(deny file-write*)\n", nil, nil},
		{"(allow file-write*\n", []string{q("subpath", linked), q("subpath", common), q("subpath", home), q("subpath", host.TempDir)}, nil},
		{"(deny file-read* file-write*\n", []string{q("subpath", filepath.Join(home, ".shachar")), q("subpath", sh), q("subpath", filepath.Join(c, ".lotan"))}, nil},
		{"(allow file-read-metadata\n", []string{q("literal", sh), q("literal", filepath.Join(sh, "repos/k/state/runs")), q("literal", filepath.Join(sh, "bin"))},
			[]string{"run-1", "server.token", "subpath"}},
		{"(allow file-read*\n", []string{q("subpath", filepath.Join(sh, "user-assets")), q("subpath", filepath.Join(sh, "repos/k/rendered")),
			q("literal", filepath.Join(sh, "usage.json")), q("literal", filepath.Join(sh, "bin/shachar"))}, []string{"server.token", "config.toml"}},
		{"(allow file-read* file-write*\n", []string{q("subpath", filepath.Join(sh, "repos/k/state/runs/run-1")),
			q("subpath", filepath.Join(sh, "repos/k/state/runs/_scheduler")), q("subpath", filepath.Join(sh, "repos/k/openspec"))},
			[]string{"run-2", "server.token"}},
		{"(deny file-read* file-write*\n", []string{q("subpath", filepath.Join(home, ".aws")), q("subpath", filepath.Join(c, ".ssh")),
			q("subpath", filepath.Join(home, ".config/shachar/otlp.env")), q("subpath", filepath.Join(home, ".claude"))}, nil},
		{"(allow file-read*\n", []string{q("subpath", filepath.Join(home, ".aws"))}, nil},
		{"(deny file-write*\n", []string{
			q("subpath", filepath.Join(common, "hooks")), q("subpath", filepath.Join(common, "info")), q("subpath", filepath.Join(common, "modules")),
			q("literal", filepath.Join(common, "config")), q("literal", filepath.Join(common, "config.lock")),
			q("literal", filepath.Join(common, "worktrees/wt1/config.worktree.lock")), q("literal", filepath.Join(linked, ".git")),
			q("literal", filepath.Join(common, "worktrees/wt1/commondir")), q("literal", filepath.Join(common, "commondir")),
			`/worktrees/[^/]+/config\.worktree(\.lock)?$")`}, nil},
		{"(deny file-read* file-write*\n", []string{q("literal", filepath.Join(home, ".shachar/server.token")),
			q("literal", filepath.Join(sh, "server.token")), q("literal", filepath.Join(home, ".lotan/server.token"))}, nil},
		{"(deny network*)", nil, nil},
	}
	at := 0
	for n, s := range steps {
		i, text := sbSection(profile, s.head, at)
		if i < 0 {
			t.Fatalf("step %d %q missing after offset %d:\n%s", n+1, s.head, at, profile)
		}
		for _, w := range s.want {
			if !strings.Contains(text, w) {
				t.Errorf("step %d %q lacks %s:\n%s", n+1, s.head, w, text)
			}
		}
		for _, w := range s.not {
			if strings.Contains(text, w) {
				t.Errorf("step %d %q must not mention %s:\n%s", n+1, s.head, w, text)
			}
		}
		at = i + len(s.head)
	}
	// A credential opt-in is never writable, whatever ExtraRW says.
	aws := q("subpath", filepath.Join(home, ".aws"))
	for rest := profile; ; {
		i, text := sbSection(rest, "(allow file-read* file-write*\n", 0)
		if i < 0 {
			break
		}
		if strings.Contains(text, aws) {
			t.Errorf("credential opt-in made writable:\n%s", profile)
		}
		rest = rest[i+1:]
	}
	if strings.Contains(profile, "(allow network") {
		t.Errorf("network none must not allow any outbound:\n%s", profile)
	}
}

func TestSandboxSeatbeltResolvesSymlinkedHome(t *testing.T) {
	target := fakeHome(t, ".aws/")
	home := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(target, home); err != nil {
		t.Fatal(err)
	}
	_, profile := seatbeltWrap(t, Host{}, Spec{WorktreeDir: t.TempDir(), HomeDir: home, ExtraRW: []string{"~"}})
	i, deny := sbSection(profile, "(deny file-read* file-write*\n", strings.Index(profile, "(subpath "+sbString(filepath.Join(home, ".lotan"))))
	if i < 0 {
		t.Fatalf("no credential deny group:\n%s", profile)
	}
	for _, p := range []string{
		filepath.Join(home, ".aws"), filepath.Join(real(t, target), ".aws"),
		filepath.Join(home, ".kube"), filepath.Join(real(t, target), ".kube"), // not created yet: still covered
	} {
		if !strings.Contains(deny, "(subpath "+sbString(p)+")") {
			t.Errorf("credential deny lacks %s:\n%s", p, deny)
		}
	}
}

func TestSandboxSeatbeltProxyOnlyPinsTheRelayPort(t *testing.T) {
	host := Host{TempDir: t.TempDir(), LookupEnv: envOf(map[string]string{"HTTP_PROXY": "http://u:p@proxy.example:3128"})}
	res, profile := seatbeltWrap(t, host, Spec{WorktreeDir: t.TempDir(), HomeDir: fakeHome(t), Network: "proxy-only"})
	proxy := res.EnvOverrides["HTTPS_PROXY"]
	_, port, ok := strings.Cut(proxy, "@127.0.0.1:")
	if !ok || !strings.HasPrefix(proxy, "http://u:p@") {
		t.Fatalf("HTTPS_PROXY = %q, want http://u:p@127.0.0.1:<port>", proxy)
	}
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"} {
		if res.EnvOverrides[name] != proxy {
			t.Errorf("%s = %q, want %q", name, res.EnvOverrides[name], proxy)
		}
	}
	if !slices.Contains(res.EnvUnset, "NO_PROXY") || !slices.Contains(res.EnvUnset, "no_proxy") {
		t.Errorf("EnvUnset = %v", res.EnvUnset)
	}
	if !strings.Contains(profile, "(deny network*)\n(allow network-outbound (remote ip \"localhost:"+port+"\"))") ||
		strings.Contains(profile, "localhost:*") {
		t.Errorf("network must be pinned to the relay port %s:\n%s", port, profile)
	}
	if _, err := strconv.Atoi(port); err != nil {
		t.Fatalf("port %q", port)
	}
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 2*time.Second)
	if err != nil {
		t.Fatalf("relay not listening: %v", err)
	}
	_ = conn.Close()
	res.Cleanup()
	if _, err := os.Stat(res.Argv[2]); !os.IsNotExist(err) {
		t.Errorf("cleanup left the profile behind: %v", err)
	}
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second); err == nil {
		_ = c.Close()
		t.Error("relay still listening after cleanup")
	}
}

func TestSandboxSeatbeltProfileFileIsPrivateAndRemoved(t *testing.T) {
	tmp := t.TempDir()
	w, err := Select(config.Sandbox{Backend: "sandbox-exec"},
		Host{GOOS: "darwin", LookPath: fakeHost("darwin", "sandbox-exec").LookPath, TempDir: tmp})
	if err != nil {
		t.Fatal(err)
	}
	res, err := w.Wrap([]string{"agent"}, Spec{WorktreeDir: t.TempDir(), HomeDir: fakeHome(t)})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Argv) != 4 || res.Argv[0] != "/fake/bin/sandbox-exec" || res.Argv[1] != "-f" || res.Argv[3] != "agent" {
		t.Fatalf("argv = %v", res.Argv)
	}
	info, err := os.Stat(res.Argv[2])
	if err != nil || info.Mode().Perm() != 0o600 || filepath.Dir(res.Argv[2]) != tmp {
		t.Errorf("profile %s: %v, %v; want 0600 under %s", res.Argv[2], info, err, tmp)
	}
	res.Cleanup()
	res.Cleanup()
	if _, err := os.Stat(res.Argv[2]); !os.IsNotExist(err) {
		t.Errorf("cleanup left the profile behind: %v", err)
	}
}

func TestSandboxSeatbeltQuotesPaths(t *testing.T) {
	odd := filepath.Join(t.TempDir(), `w"x"\y`)
	_, profile := seatbeltWrap(t, Host{}, Spec{WorktreeDir: odd, HomeDir: fakeHome(t)})
	if !strings.Contains(profile, `(subpath "`+strings.ReplaceAll(filepath.Dir(odd), `\`, `\\`)+`/w\"x\"\\y")`) {
		t.Errorf("path not escaped:\n%s", profile)
	}
	if strings.Contains(profile, "(deny network*)") {
		t.Errorf("network denied under the default posture:\n%s", profile)
	}
}

func TestSandboxValidateHost(t *testing.T) {
	home := fakeHome(t, ".aws/")
	proxyEnv := func(v string) Host {
		h := fakeHost("linux", "bwrap", "jail")
		h.LookupEnv = envOf(map[string]string{"HTTPS_PROXY": v})
		return h
	}
	cases := []struct {
		name   string
		cfg    config.Sandbox
		host   Host
		refuse bool
	}{
		{"none", config.Sandbox{Backend: "none", Network: "proxy-only"}, fakeHost("linux"), false},
		{"binary absent", config.Sandbox{Backend: "bwrap"}, fakeHost("linux"), true},
		{"bad network", config.Sandbox{Backend: "bwrap", Network: "lan"}, fakeHost("linux", "bwrap"), true},
		{"proxy-only without upstream", config.Sandbox{Backend: "auto", Network: "proxy-only"}, fakeHost("linux", "bwrap"), true},
		{"proxy-only aimed at the hub", config.Sandbox{Backend: "bwrap", Network: "proxy-only"}, proxyEnv("http://127.0.0.1:7420"), true},
		{"proxy-only with upstream", config.Sandbox{Backend: "bwrap", Network: "proxy-only"}, proxyEnv("http://proxy.example:3128"), false},
		{"proxy-only from config", config.Sandbox{Backend: "bwrap", Network: "proxy-only", Proxy: "https://proxy.example"}, fakeHost("linux", "bwrap"), false},
		{"command owns its network", config.Sandbox{Backend: "command", Command: []string{"jail"}, Network: "proxy-only"}, fakeHost("linux", "jail"), false},
		{"credential opt-in", config.Sandbox{Backend: "bwrap", AllowCredentialPaths: []string{"~/.aws"}}, fakeHost("linux", "bwrap"), false},
		{"isolated on linux with pasta", config.Sandbox{Backend: "bwrap", Network: "isolated"}, fakeHost("linux", "bwrap", "pasta"), false},
		{"isolated on linux without pasta", config.Sandbox{Backend: "bwrap", Network: "isolated"}, fakeHost("linux", "bwrap"), true},
		{"isolated auto on linux without pasta", config.Sandbox{Backend: "auto", Network: "isolated"}, fakeHost("linux", "bwrap"), true},
		{"isolated on macOS sandbox-exec", config.Sandbox{Backend: "sandbox-exec", Network: "isolated"}, fakeHost("darwin", "sandbox-exec"), true},
		{"isolated auto on macOS", config.Sandbox{Backend: "auto", Network: "isolated"}, fakeHost("darwin", "sandbox-exec"), true},
		{"isolated on command backend", config.Sandbox{Backend: "command", Command: []string{"jail"}, Network: "isolated"}, fakeHost("linux", "jail"), false},
		{"allow_host_ports valid", config.Sandbox{Backend: "bwrap", Network: "isolated", AllowHostPorts: []int{4318}}, fakeHost("linux", "bwrap", "pasta"), false},
		{"allow_host_ports out of range", config.Sandbox{Backend: "bwrap", Network: "isolated", AllowHostPorts: []int{0}}, fakeHost("linux", "bwrap", "pasta"), true},
		{"allow_host_ports targeting lotan-server", config.Sandbox{Backend: "bwrap", Network: "isolated", AllowHostPorts: []int{7420}}, fakeHost("linux", "bwrap", "pasta"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateHost(tc.cfg, "", "", nil, home, tc.host)
			if tc.refuse != (err != nil) || (err != nil && !errors.Is(err, errs.ErrConfig)) {
				t.Errorf("ValidateHost = %v, want refusal %v", err, tc.refuse)
			}
		})
	}
}

func TestSandboxCommandTemplateSubstitutes(t *testing.T) {
	w, err := Select(config.Sandbox{Backend: "command",
		Command: []string{"jail", "--rw={worktree}", "--run", "{run_dir}", "{repo}", "--"}}, fakeHost("linux", "jail"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := w.Wrap([]string{"agent", "{worktree}"},
		Spec{WorktreeDir: "/wt", StateRunDir: "/run", RepoDir: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	res.Cleanup()
	want := []string{"jail", "--rw=/wt", "--run", "/run", "/repo", "--", "agent", "{worktree}"}
	if !slices.Equal(res.Argv, want) {
		t.Errorf("argv = %v, want %v (the agent argv is not templated)", res.Argv, want)
	}
}

func TestResolveSafeCargoTargetDir(t *testing.T) {
	home := fakeHome(t, ".ssh/", ".lotan/", ".shachar/", ".cargo/credentials.toml", ".config/gh/")
	tokenDir := t.TempDir()
	tokenFile := filepath.Join(tokenDir, "hub.token")
	adminDir := t.TempDir()
	adminFile := filepath.Join(adminDir, "admin.token")
	safeDir := filepath.Join(t.TempDir(), "cargo-shared")

	linkToSSH := filepath.Join(t.TempDir(), "link-ssh")
	if err := os.Symlink(filepath.Join(home, ".ssh"), linkToSSH); err != nil {
		t.Fatal(err)
	}
	danglingToLotan := filepath.Join(t.TempDir(), "link-lotan")
	if err := os.Symlink(filepath.Join(home, ".lotan", "target"), danglingToLotan); err != nil {
		t.Fatal(err)
	}

	spec := Spec{
		HomeDir:               home,
		ServerTokenFile:       tokenFile,
		ServerAdminTokenFiles: []string{adminFile},
	}

	safeCases := []struct {
		raw  string
		want string
	}{
		{safeDir, filepath.Clean(safeDir)},
		{safeDir + "/", filepath.Clean(safeDir)},
		{"~/cargo-target", filepath.Join(home, "cargo-target")},
		{"~/.cargo/target", filepath.Join(home, ".cargo", "target")},
	}
	for _, tc := range safeCases {
		got, ok := ResolveSafeCargoTargetDir(tc.raw, spec)
		if !ok || got != tc.want {
			t.Errorf("ResolveSafeCargoTargetDir(%q) = (%q, %v), want (%q, true)", tc.raw, got, ok, tc.want)
		}
	}

	unsafeCases := []string{
		"",
		"   ",
		"relative/target",
		"/var/tmp/bad\npath",
		safeDir + "/../other",
		"/",
		"~",
		"~/",
		home,
		filepath.Dir(home),
		"~/.lotan",
		"~/.lotan/target",
		"~/.shachar",
		"~/.shachar/target",
		"~/.ssh",
		"~/.ssh/sub",
		"~/.config",
		"~/.cargo",
		"~/.cargo/credentials.toml",
		tokenFile,
		tokenDir,
		adminFile,
		adminDir,
		linkToSSH,
		danglingToLotan,
	}
	for _, raw := range unsafeCases {
		if got, ok := ResolveSafeCargoTargetDir(raw, spec); ok {
			t.Errorf("ResolveSafeCargoTargetDir(%q) = (%q, true), want unsafe refusal", raw, got)
		}
	}

	if got, ok := ResolveSafeCargoTargetDir(safeDir, Spec{}); ok {
		t.Errorf("ResolveSafeCargoTargetDir with empty HomeDir = (%q, true), want refusal", got)
	}
	if got, ok := ResolveSafeCargoTargetDir("~/.gemini/antigravity-cli/target", Spec{HomeDir: home, Harness: config.WorkerHarnessAgy}); ok {
		t.Errorf("ResolveSafeCargoTargetDir(~/.gemini/antigravity-cli/target, agy) = (%q, true), want unsafe refusal", got)
	}
}

func TestSandboxIsolatedFailsClosedOnSeatbeltAndMissingPasta(t *testing.T) {
	home := fakeHome(t)
	if _, err := Select(config.Sandbox{Backend: "sandbox-exec", Network: NetworkIsolated}, fakeHost("darwin", "sandbox-exec")); err == nil || !errors.Is(err, errs.ErrConfig) {
		t.Errorf("Select(sandbox-exec, isolated) = %v, want errs.ErrConfig", err)
	}
	if _, err := Select(config.Sandbox{Backend: "bwrap", Network: NetworkIsolated}, fakeHost("linux", "bwrap")); err == nil || !errors.Is(err, errs.ErrConfig) {
		t.Errorf("Select(bwrap, isolated) without pasta = %v, want errs.ErrConfig", err)
	}
	sb := seatbelt{bin: "/fake/bin/sandbox-exec", host: fakeHost("darwin", "sandbox-exec")}
	if _, err := sb.Wrap([]string{"agent"}, Spec{WorktreeDir: t.TempDir(), HomeDir: home, Network: NetworkIsolated}); err == nil || !errors.Is(err, errs.ErrConfig) {
		t.Errorf("seatbelt.Wrap(isolated) = %v, want errs.ErrConfig", err)
	}
	if _, err := sb.Wrap([]string{"agent"}, Spec{WorktreeDir: t.TempDir(), HomeDir: home, Network: NetworkFull, AllowHostPorts: []int{7420}}); err == nil || !errors.Is(err, errs.ErrConfig) {
		t.Errorf("seatbelt.Wrap(allow_host_ports=7420) = %v, want errs.ErrConfig", err)
	}
	bw := bwrap{bin: "/fake/bin/bwrap", host: fakeHost("linux", "bwrap")}
	if _, err := bw.Wrap([]string{"agent"}, Spec{WorktreeDir: t.TempDir(), HomeDir: home, Network: NetworkIsolated}); err == nil || !errors.Is(err, errs.ErrConfig) {
		t.Errorf("bwrap.Wrap(isolated) without pasta = %v, want errs.ErrConfig", err)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Worker-pane lotan-deploy enforces live blanket deploy authorization and deploy_hold
// @spec-drift-reviewed: pr-784
func TestSandboxHubStateDirMountedReadOnlyInsidePrivateRoot(t *testing.T) {
	home := privateHome(t)
	hubState := filepath.Join(home, ".shachar/repos/k/state/hub-state")
	if err := os.MkdirAll(hubState, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := privateSpec(home)
	spec.WorktreeDir = t.TempDir()
	spec.HubStateDir = hubState

	c := real(t, home)
	sh := filepath.Join(c, ".shachar")
	realHubState := filepath.Join(sh, "repos/k/state/hub-state")

	t.Run("bwrap inside private root binds HubStateDir read-only", func(t *testing.T) {
		ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), spec).Argv)
		idx, m := lastMount(ms, realHubState)
		if idx < 0 || m.op != "--ro-bind" || m.src != realHubState {
			t.Fatalf("HubStateDir mount = (%d, %+v), want --ro-bind %s", idx, m, realHubState)
		}
		if i := firstMount(ms, "--bind", realHubState); i >= 0 {
			t.Errorf("HubStateDir must never be mounted --bind: %v", ms)
		}
	})

	t.Run("seatbelt allows file-read* only on HubStateDir", func(t *testing.T) {
		_, profile := seatbeltWrap(t, Host{TempDir: t.TempDir()}, spec)
		q := func(kind, p string) string { return "(" + kind + " " + sbString(p) + ")" }
		roIdx, roSec := sbSection(profile, "(allow file-read*\n", 0)
		if roIdx < 0 || !strings.Contains(roSec, q("subpath", realHubState)) {
			t.Fatalf("seatbelt profile missing file-read* subpath for %s:\n%s", realHubState, profile)
		}
		rwIdx, rwSec := sbSection(profile, "(allow file-read* file-write*\n", roIdx)
		if rwIdx < 0 {
			t.Fatalf("seatbelt profile missing private RW section:\n%s", profile)
		}
		if strings.Contains(rwSec, realHubState) {
			t.Errorf("HubStateDir must not appear in file-write* section:\n%s", rwSec)
		}
		_, topWrite := sbSection(profile, "(allow file-write*\n", 0)
		if strings.Contains(topWrite, realHubState) {
			t.Errorf("HubStateDir must not appear in top-level allow file-write*:\n%s", topWrite)
		}
	})
}

func TestSandboxHubStateDirStaysReadOnlyUnderRWAncestor(t *testing.T) {
	home := fakeHome(t)
	ancestor := t.TempDir()
	hubState := filepath.Join(ancestor, "lotan/state/hub-state")
	if err := os.MkdirAll(hubState, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := Spec{
		WorktreeDir: t.TempDir(),
		HomeDir:     home,
		ExtraRW:     []string{ancestor},
		HubStateDir: hubState,
	}

	t.Run("bwrap emits HubStateDir --ro-bind after ExtraRW ancestor --bind", func(t *testing.T) {
		ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), spec).Argv)
		rwIdx := firstMount(ms, "--bind", ancestor)
		if rwIdx < 0 {
			t.Fatalf("ancestor %s not mounted --bind: %v", ancestor, ms)
		}
		roIdx, m := lastMount(ms, hubState)
		if roIdx <= rwIdx || m.op != "--ro-bind" || m.src != hubState {
			t.Fatalf("HubStateDir mount = (%d, %+v), want --ro-bind after ancestor --bind at %d: %v", roIdx, m, rwIdx, ms)
		}
		if i := firstMount(ms, "--bind", hubState); i >= 0 {
			t.Errorf("HubStateDir must never be mounted --bind: %v", ms)
		}
	})

	t.Run("seatbelt denies file-write* on HubStateDir after RW allow", func(t *testing.T) {
		_, profile := seatbeltWrap(t, Host{TempDir: t.TempDir()}, spec)
		q := func(kind, p string) string { return "(" + kind + " " + sbString(p) + ")" }
		allowIdx, allowSec := sbSection(profile, "(allow file-write*\n", 0)
		if allowIdx < 0 || !strings.Contains(allowSec, q("subpath", real(t, ancestor))) {
			t.Fatalf("seatbelt profile missing RW allow for ancestor %s:\n%s", ancestor, profile)
		}
		denyIdx, denySec := sbSection(profile, "(deny file-write*\n", allowIdx+len("(allow file-write*\n"))
		if denyIdx <= allowIdx || !strings.Contains(denySec, q("subpath", real(t, hubState))) {
			t.Fatalf("seatbelt profile must deny file-write* on HubStateDir %s after RW allow:\n%s", hubState, profile)
		}
	})
}

func TestSandboxMasksSupervisorTokenFiles(t *testing.T) {
	outside := t.TempDir()
	sup := filepath.Join(outside, "supervisor.token")
	if err := os.WriteFile(sup, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := Spec{
		WorktreeDir: t.TempDir(), HomeDir: fakeHome(t), ServerSupervisorTokenFiles: []string{sup},
		ExtraRO: []string{outside},
	}
	ms := bwrapMounts(t, bwrapWrap(t, fakeHost("linux"), spec).Argv)
	bind := slices.IndexFunc(ms, func(m mount) bool { return m.dest == outside })
	if last, m := lastMount(ms, sup); bind < 0 || last < bind || m.op != "--ro-bind" || m.src != "/dev/null" {
		t.Errorf("supervisor token %s must be masked after the bind that holds it: %v", sup, ms)
	}
	_, profile := seatbeltWrap(t, Host{TempDir: t.TempDir()}, spec)
	if !strings.Contains(profile, "(literal "+sbString(real(t, sup))+")") {
		t.Errorf("seatbelt profile does not deny the supervisor token %s:\n%s", sup, profile)
	}
}
