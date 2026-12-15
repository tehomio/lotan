package hubclient

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func freeLoopback(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func TestAutoStartLaunchesTheServerBesideShachar(t *testing.T) {
	bin := t.TempDir()
	exe := filepath.Join(bin, "shachar")
	server := filepath.Join(bin, ServerBinary)
	for _, p := range []string{exe, server} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	addr := freeLoopback(t)
	var launches [][]string
	s := &Starter{
		Address: addr, Home: t.TempDir(), Executable: exe, TokenFile: "/etc/shachar/hub.token",
		LookPath: func(string) (string, error) { return "/on/path/" + ServerBinary, nil },
		Start: func(cmd *exec.Cmd) error {
			launches = append(launches, cmd.Args)
			l, err := net.Listen("tcp", addr) // the "child" comes up
			if err == nil {
				t.Cleanup(func() { _ = l.Close() })
			}
			return err
		},
	}
	s.AutoStart(context.Background())
	s.AutoStart(context.Background()) // rate-limited, and the hub answers now
	if len(launches) != 1 || !slices.Equal(launches[0], []string{server, "serve", "--listen", addr, "--token-file", "/etc/shachar/hub.token"}) {
		t.Fatalf("launches = %q", launches)
	}
}

func TestAutoStartNeverStartsForARemoteHubOrWithoutABinary(t *testing.T) {
	started := 0
	start := func(*exec.Cmd) error { started++; return nil }
	(&Starter{Address: "10.1.2.3:7420", Home: t.TempDir(), Start: start}).AutoStart(context.Background())
	var warns []string
	missing := &Starter{
		Address: freeLoopback(t), Home: t.TempDir(), Executable: filepath.Join(t.TempDir(), "shachar"),
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Warn:     func(m string) { warns = append(warns, m) }, Start: start,
	}
	missing.AutoStart(context.Background())
	if started != 0 {
		t.Fatalf("started %d servers", started)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "no lotan-server or shachar-server") {
		t.Fatalf("warnings = %q", warns)
	}
}

// Before a lotan-server is installed the legacy shachar-server is launched;
// once one is, it wins over shachar-server wherever each was found.
func TestAutoStartPrefersLotanServerAndFallsBackToShacharServer(t *testing.T) {
	for name, tc := range map[string]struct {
		beside, onPath []string
		want           string
	}{
		"legacy beside only":             {beside: []string{"shachar-server"}, want: "shachar-server"},
		"legacy on PATH only":            {onPath: []string{"shachar-server"}, want: "/on/path/shachar-server"},
		"both beside":                    {beside: []string{"shachar-server", "lotan-server"}, want: "lotan-server"},
		"both on PATH":                   {onPath: []string{"shachar-server", "lotan-server"}, want: "/on/path/lotan-server"},
		"legacy beside beats PATH lotan": {beside: []string{"shachar-server"}, onPath: []string{"lotan-server"}, want: "shachar-server"},
	} {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			exe := filepath.Join(bin, "shachar")
			for _, n := range append([]string{"shachar"}, tc.beside...) {
				if err := os.WriteFile(filepath.Join(bin, n), []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			want := tc.want
			if !filepath.IsAbs(want) {
				want = filepath.Join(bin, want)
			}
			addr := freeLoopback(t)
			var launched string
			(&Starter{
				Address: addr, Home: t.TempDir(), Executable: exe,
				LookPath: func(n string) (string, error) {
					if slices.Contains(tc.onPath, n) {
						return "/on/path/" + n, nil
					}
					return "", errors.New("not found")
				},
				Start: func(cmd *exec.Cmd) error { launched = cmd.Path; return errors.New("not really") },
			}).AutoStart(context.Background())
			if launched != want {
				t.Fatalf("launched %q, want %q", launched, want)
			}
		})
	}
}
