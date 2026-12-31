package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
)

// @spec-ref: openspec/specs/lotan/worker/isolation/spec.md#Per-runner Linux network namespace isolation via `pasta`
func TestSandboxBwrapIsolatedArgv(t *testing.T) {
	home := fakeHome(t, ".ssh/")
	host := fakeHost("linux", "bwrap", "pasta")
	w, err := Select(config.Sandbox{Backend: "bwrap", Network: NetworkIsolated}, host)
	if err != nil {
		t.Fatal(err)
	}
	res, err := w.Wrap([]string{"agent", "--flag"}, Spec{
		WorktreeDir: t.TempDir(),
		HomeDir:     home,
		Network:     NetworkIsolated,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Cleanup()

	if !res.ProcessGroup {
		t.Errorf("ProcessGroup = false, want true for pasta-wrapped bwrap")
	}
	wantPrefix := []string{
		"/fake/bin/pasta", "--quiet", "--config-net",
		"-t", "none", "-u", "none",
		"-T", "none", "-U", "none",
		"--no-map-gw", "--",
		"/fake/bin/bwrap", "--die-with-parent", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--new-session",
		"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp",
	}
	if len(res.Argv) < len(wantPrefix) || !slices.Equal(res.Argv[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("argv prefix =\n%v\nwant prefix:\n%v", res.Argv, wantPrefix)
	}
	for _, forbidden := range []string{"--unshare-net", "--no-pidns", "--dns-host", "--dns-forward"} {
		if slices.Contains(res.Argv, forbidden) {
			t.Errorf("isolated argv must not contain %q: %v", forbidden, res.Argv)
		}
	}
	if !slices.Equal(res.Argv[len(res.Argv)-3:], []string{"--", "agent", "--flag"}) {
		t.Errorf("agent argv must come last after --: %v", res.Argv)
	}
}

// @spec-ref: openspec/specs/lotan/worker/isolation/spec.md#Per-runner Linux network namespace isolation via `pasta`
func TestSandboxBwrapIsolatedPortForwarding(t *testing.T) {
	home := fakeHome(t)
	host := fakeHost("linux", "bwrap", "pasta")
	w, err := Select(config.Sandbox{Backend: "bwrap", Network: NetworkIsolated}, host)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("merges deduplicates and sorts allow_host_ports and tracker port", func(t *testing.T) {
		res, err := w.Wrap([]string{"agent"}, Spec{
			WorktreeDir:     t.TempDir(),
			HomeDir:         home,
			Network:         NetworkIsolated,
			AllowHostPorts:  []int{5432, 4318, 5432},
			TrackerHostPort: 3307,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Cleanup()
		i := slices.Index(res.Argv, "-T")
		if i < 0 || i+1 >= len(res.Argv) || res.Argv[i+1] != "3307,4318,5432" {
			t.Errorf("-T arg = %v, want 3307,4318,5432", res.Argv)
		}
		u := slices.Index(res.Argv, "-U")
		if u < 0 || u+1 >= len(res.Argv) || res.Argv[u+1] != "none" {
			t.Errorf("-U arg = %v, want none", res.Argv)
		}
	})

	t.Run("never forwards tracker port equal to local lotan-server port", func(t *testing.T) {
		res, err := w.Wrap([]string{"agent"}, Spec{
			WorktreeDir:     t.TempDir(),
			HomeDir:         home,
			Network:         NetworkIsolated,
			TrackerHostPort: 7420,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Cleanup()
		i := slices.Index(res.Argv, "-T")
		if i < 0 || i+1 >= len(res.Argv) || res.Argv[i+1] != "none" {
			t.Errorf("-T arg = %v, want none when tracker port equals lotan-server port", res.Argv)
		}
	})

	t.Run("allows port matching remote lotan-server", func(t *testing.T) {
		res, err := w.Wrap([]string{"agent"}, Spec{
			WorktreeDir:    t.TempDir(),
			HomeDir:        home,
			Network:        NetworkIsolated,
			ServerAddress:  "hub.example.com:7420",
			AllowHostPorts: []int{7420},
		})
		if err != nil {
			t.Fatalf("remote server port should not be refused: %v", err)
		}
		defer res.Cleanup()
		i := slices.Index(res.Argv, "-T")
		if i < 0 || i+1 >= len(res.Argv) || res.Argv[i+1] != "7420" {
			t.Errorf("-T arg = %v, want 7420", res.Argv)
		}
	})

	refusalCases := []struct {
		name       string
		serverAddr string
		ports      []int
	}{
		{"default local lotan-server", "", []int{7420}},
		{"wildcard IPv4 lotan-server", "0.0.0.0:8420", []int{4318, 8420}},
		{"wildcard empty host lotan-server", ":8420", []int{8420}},
		{"wildcard IPv6 lotan-server", "[::]:8420", []int{8420}},
		{"localhost lotan-server", "localhost:8420", []int{8420}},
		{"port zero", "", []int{0}},
		{"negative port", "", []int{-1}},
		{"port above 65535", "", []int{65536}},
	}
	for _, tc := range refusalCases {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			_, err := w.Wrap([]string{"agent"}, Spec{
				WorktreeDir:    t.TempDir(),
				HomeDir:        home,
				Network:        NetworkIsolated,
				ServerAddress:  tc.serverAddr,
				AllowHostPorts: tc.ports,
			})
			if err == nil || !errors.Is(err, errs.ErrConfig) {
				t.Errorf("Wrap error = %v, want errs.ErrConfig", err)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/worker/isolation/spec.md#Per-runner Linux network namespace isolation via `pasta`
func TestSandboxBwrapIsolatedLoopbackDNSForwarding(t *testing.T) {
	home := fakeHome(t)

	cases := []struct {
		name           string
		resolvContent  string
		readErr        error
		wantDNSForward []string
		wantResolv     bool
		wantLines      []string
		forbidLines    []string
	}{
		{
			name:          "non-loopback resolv.conf is a no-op",
			resolvContent: "search corp.example\nnameserver 192.168.1.1\n",
			wantResolv:    false,
		},
		{
			name:       "unreadable resolv.conf is a no-op",
			readErr:    os.ErrNotExist,
			wantResolv: false,
		},
		{
			name:           "systemd-resolved IPv4 loopback forwards via 169.254.0.53",
			resolvContent:  "# managed by systemd-resolved\nsearch corp.local\nnameserver 127.0.0.53\nnameserver 127.0.0.1\noptions edns0 trust-ad\n",
			wantDNSForward: []string{"169.254.0.53"},
			wantResolv:     true,
			wantLines:      []string{"# managed by systemd-resolved", "search corp.local", "nameserver 169.254.0.53", "options edns0 trust-ad"},
			forbidLines:    []string{"127.0.0.53", "127.0.0.1", "fd00::53"},
		},
		{
			name:           "IPv6 loopback forwards via fd00::53",
			resolvContent:  "nameserver ::1\n",
			wantDNSForward: []string{"fd00::53"},
			wantResolv:     true,
			wantLines:      []string{"nameserver fd00::53"},
			forbidLines:    []string{"::1", "169.254.0.53"},
		},
		{
			name:           "dual-stack loopback preserves non-loopback nameservers and domain",
			resolvContent:  "domain example.org\nnameserver 127.0.0.53\nnameserver ::1\nnameserver 9.9.9.9\n",
			wantDNSForward: []string{"169.254.0.53", "fd00::53"},
			wantResolv:     true,
			wantLines:      []string{"domain example.org", "nameserver 169.254.0.53", "nameserver fd00::53", "nameserver 9.9.9.9"},
			forbidLines:    []string{"127.0.0.53", "::1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			host := fakeHost("linux", "bwrap", "pasta")
			host.TempDir = tmp
			host.ReadFile = func(name string) ([]byte, error) {
				if name != hostResolvConf {
					return nil, os.ErrNotExist
				}
				if tc.readErr != nil {
					return nil, tc.readErr
				}
				return []byte(tc.resolvContent), nil
			}
			w, err := Select(config.Sandbox{Backend: "bwrap", Network: NetworkIsolated}, host)
			if err != nil {
				t.Fatal(err)
			}
			res, err := w.Wrap([]string{"agent"}, Spec{
				WorktreeDir: t.TempDir(),
				HomeDir:     home,
				Network:     NetworkIsolated,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer res.Cleanup()

			var gotDNS []string
			sep := slices.Index(res.Argv, "--")
			if sep < 0 {
				t.Fatalf("missing pasta -- separator: %v", res.Argv)
			}
			for i := 0; i < sep; i++ {
				if res.Argv[i] == "--dns-forward" && i+1 < sep {
					gotDNS = append(gotDNS, res.Argv[i+1])
				}
			}
			if !slices.Equal(gotDNS, tc.wantDNSForward) {
				t.Errorf("--dns-forward = %v, want %v (argv: %v)", gotDNS, tc.wantDNSForward, res.Argv)
			}

			bwrapArgv := res.Argv[sep+1:]
			ms := bwrapMounts(t, bwrapArgv)
			idx, m := lastMount(ms, hostResolvConf)
			if !tc.wantResolv {
				if idx >= 0 {
					t.Errorf("unexpected /etc/resolv.conf mount: %+v", m)
				}
				if files, _ := filepath.Glob(filepath.Join(tmp, "lotan-resolv-*.conf")); len(files) != 0 {
					t.Errorf("unexpected temp resolv.conf created: %v", files)
				}
				return
			}
			rootIdx := firstMount(ms, "--ro-bind", "/")
			if rootIdx < 0 || idx <= rootIdx || m.op != "--ro-bind" {
				t.Fatalf("want --ro-bind <tmp> /etc/resolv.conf after --ro-bind / / (root=%d, got=%d %+v)", rootIdx, idx, m)
			}
			raw, err := os.ReadFile(m.src)
			if err != nil {
				t.Fatalf("temp resolv.conf %s unreadable: %v", m.src, err)
			}
			content := string(raw)
			for _, want := range tc.wantLines {
				if !strings.Contains(content, want) {
					t.Errorf("temp resolv.conf missing %q:\n%s", want, content)
				}
			}
			for _, forbid := range tc.forbidLines {
				if strings.Contains(content, forbid) {
					t.Errorf("temp resolv.conf must not contain %q:\n%s", forbid, content)
				}
			}
			// Deduplication: synthetic IPv4 nameserver appears at most once.
			if strings.Count(content, "nameserver "+pastaDNSForwardV4) > 1 {
				t.Errorf("duplicate synthetic IPv4 nameserver:\n%s", content)
			}
			res.Cleanup()
			res.Cleanup()
			if _, err := os.Stat(m.src); !os.IsNotExist(err) {
				t.Errorf("Cleanup did not remove %s: %v", m.src, err)
			}
		})
	}
}
