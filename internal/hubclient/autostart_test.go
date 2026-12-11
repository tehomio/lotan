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
	if len(warns) != 1 || !strings.Contains(warns[0], "no shachar-server") {
		t.Fatalf("warnings = %q", warns)
	}
}
