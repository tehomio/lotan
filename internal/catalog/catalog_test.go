package catalog

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const fixturePath = "testdata/pi-list-models.txt"

func loadFixture(t *testing.T) Catalog {
	t.Helper()
	f, err := os.Open(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	}()
	c, err := Parse(f)
	if err != nil {
		t.Fatalf("Parse fixture: %v", err)
	}
	return c
}

func TestParseFixture(t *testing.T) {
	c := loadFixture(t)
	if got, want := c.Providers(), []string{"anthropic", "openai-codex"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Providers() = %v, want %v", got, want)
	}
	wantAnthropic := []string{
		"claude-fable-5",
		"claude-fable-5-1",
		"claude-fable-5-2",
		"claude-haiku-4-5",
		"claude-haiku-4-5-20251001",
		"claude-haiku-5-5",
		"claude-opus-4-5",
		"claude-opus-4-5-20251101",
		"claude-opus-4-6",
		"claude-opus-4-7",
		"claude-opus-4-8",
		"claude-opus-5",
		"claude-opus-5-5",
		"claude-sonnet-4-5",
		"claude-sonnet-4-5-20250929",
		"claude-sonnet-4-6",
		"claude-sonnet-5",
		"claude-sonnet-5-5",
	}
	if got := c.Models("anthropic"); !reflect.DeepEqual(got, wantAnthropic) {
		t.Fatalf("Models(anthropic) = %v, want %v", got, wantAnthropic)
	}
	wantCodex := []string{
		"gpt-5.6-luna",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-6-astra",
		"gpt-6-luna",
		"gpt-6-sol",
		"gpt-6.1-sol",
		"gpt-6.1-terra",
	}
	if got := c.Models("openai-codex"); !reflect.DeepEqual(got, wantCodex) {
		t.Fatalf("Models(openai-codex) = %v, want %v", got, wantCodex)
	}
	m, ok := c.Lookup("anthropic", "claude-fable-5-2")
	if !ok || !m.Thinking {
		t.Fatalf("Lookup(anthropic, claude-fable-5-2) = %+v, %v; want Thinking true", m, ok)
	}
	if !c.LoggedIn("openai-codex") {
		t.Fatal("LoggedIn(openai-codex) = false, want true")
	}
	if c.LoggedIn("google") {
		t.Fatal("LoggedIn(google) = true, want false")
	}
	if got := c.Models("google"); got == nil || len(got) != 0 {
		t.Fatalf("Models(google) = %#v, want empty non-nil", got)
	}
}

func TestParseEmpty(t *testing.T) {
	for _, in := range []string{"", "\n\n"} {
		c, err := Parse(strings.NewReader(in))
		if err != nil {
			t.Fatalf("Parse(%q) error: %v", in, err)
		}
		if got := c.Providers(); len(got) != 0 || got == nil {
			t.Fatalf("Parse(%q) Providers() = %#v, want empty non-nil", in, got)
		}
	}
}

const header = "provider model context max-out thinking images\n"

func TestParseHeaderOnly(t *testing.T) {
	c, err := Parse(strings.NewReader(header))
	if err != nil {
		t.Fatalf("Parse header-only error: %v", err)
	}
	if got := c.Providers(); len(got) != 0 {
		t.Fatalf("Providers() = %v, want empty", got)
	}
}

func TestParseRefusals(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"wrong header", "provider model context max-out thinking\n", "unrecognized header"},
		{"five columns", header + "anthropic m 1M 128K yes\n", "line 2: want 6 columns, got 5"},
		{"bad thinking", header + "anthropic m 1M 128K yes yes\nanthropic m2 1M 128K maybe yes\n", "line 3: thinking column \"maybe\" is neither yes nor no"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tt.in))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Parse error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestParseThinkingNo(t *testing.T) {
	c, err := Parse(strings.NewReader(header + "anthropic  m-nothink  200K  64K  no  yes\n"))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := c.Lookup("anthropic", "m-nothink")
	if !ok || m.Thinking {
		t.Fatalf("Lookup = %+v, %v; want Thinking false", m, ok)
	}
}

func TestParseFirstRowWins(t *testing.T) {
	in := header + "anthropic m 1M 128K yes yes\nanthropic m 1M 128K no yes\n"
	c, err := Parse(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := c.Lookup("anthropic", "m")
	if !ok || !m.Thinking {
		t.Fatalf("Lookup = %+v, %v; want first row Thinking true", m, ok)
	}
}

func writeStub(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stubs need a POSIX sh")
	}
	p := filepath.Join(t.TempDir(), "pi")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProbe(t *testing.T) {
	abs, err := filepath.Abs(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("fixture stub", func(t *testing.T) {
		stub := writeStub(t, "cat "+abs)
		c, err := Probe(context.Background(), stub)
		if err != nil {
			t.Fatalf("Probe error: %v", err)
		}
		want := loadFixture(t)
		if !reflect.DeepEqual(c, want) {
			t.Fatalf("Probe catalog differs from fixture catalog")
		}
	})
	t.Run("exit 3", func(t *testing.T) {
		stub := writeStub(t, "exit 3")
		_, err := Probe(context.Background(), stub)
		if err == nil || !strings.Contains(err.Error(), "--list-models") {
			t.Fatalf("Probe error = %v, want containing --list-models", err)
		}
	})
	t.Run("deadline with grandchild holding stdout", func(t *testing.T) {
		stub := writeStub(t, "sleep 5; echo hi")
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := Probe(ctx, stub)
		if elapsed := time.Since(start); elapsed >= 4*time.Second {
			t.Fatalf("Probe took %v, want prompt return under the 300ms deadline", elapsed)
		}
		if err == nil || !strings.Contains(err.Error(), "--list-models") {
			t.Fatalf("Probe error = %v, want containing --list-models", err)
		}
	})
	t.Run("missing binary", func(t *testing.T) {
		_, err := Probe(context.Background(), filepath.Join(t.TempDir(), "nope"))
		if !errors.Is(err, exec.ErrNotFound) && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Probe error = %v, want exec.ErrNotFound or fs.ErrNotExist", err)
		}
	})
	t.Run("over 4 MiB", func(t *testing.T) {
		row := "anthropic m 1M 128K yes yes\n"
		n := (4<<20)/len(row) + 2
		stub := writeStub(t, "printf '%s' '"+header+"'; i=0; while [ $i -lt "+strconv.Itoa(n)+" ]; do printf '%s' '"+strings.TrimSpace(row)+"\n'; i=$((i+1)); done")
		_, err := Probe(context.Background(), stub)
		if err == nil || !strings.Contains(err.Error(), "more than 4 MiB") {
			t.Fatalf("Probe error = %v, want containing \"more than 4 MiB\"", err)
		}
	})
}
