package main

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/pflag"
)

func argvProbeFlags() (*pflag.FlagSet, *string, *bool) {
	fs := newSubcommandFlags("probe")
	run := fs.String("run", "", "")
	clearFlag := fs.Bool("clear", false, "")
	return fs, run, clearFlag
}

func TestArgvUsageDiagnostic(t *testing.T) {
	tests := []struct {
		name string
		argv []string
		want string
	}{
		{"undeclared long", []string{"--nope"}, "unrecognized arguments: --nope"},
		{"undeclared long with value", []string{"--nope=2"}, "unrecognized arguments: --nope"},
		{"undeclared short with value", []string{"-x=1"}, "unrecognized arguments: -x=1"},
		{"single-dash long spelling", []string{"-run"}, "unrecognized arguments: -run"},
		{"missing value", []string{"--run"}, "argument --run: expected one argument"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs, _, _ := argvProbeFlags()
			err := fs.Parse(tc.argv)
			if err == nil {
				t.Fatal("parse succeeded")
			}
			if got := usageDiagnostic(err); got != tc.want {
				t.Fatalf("usageDiagnostic = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("invalid value keeps pflag text", func(t *testing.T) {
		fs, _, _ := argvProbeFlags()
		err := fs.Parse([]string{"--clear=x"})
		if err == nil {
			t.Fatal("parse succeeded")
		}
		if got := usageDiagnostic(err); got != err.Error() {
			t.Fatalf("usageDiagnostic = %q, want %q", got, err.Error())
		}
	})
}

func TestArgvResidue(t *testing.T) {
	tests := []struct {
		name        string
		positionals int
		argv        []string
		want        []string
	}{
		{"none", 0, nil, nil},
		{"bare marker", 0, []string{"--"}, []string{"--"}},
		{"marker then extra", 0, []string{"--", "extra"}, []string{"--", "extra"}},
		{"extra then marker", 0, []string{"extra", "--"}, []string{"extra", "--"}},
		{"extra marker extra", 0, []string{"extra", "--", "x"}, []string{"extra", "--", "x"}},
		{"option took the marker", 0, []string{"--run", "--"}, nil},
		{"extra", 0, []string{"extra"}, []string{"extra"}},
		{"one positional, marker", 1, []string{"--"}, nil},
		{"one positional given, marker", 1, []string{"a", "--"}, nil},
		{"one positional, marker, extra", 1, []string{"a", "--", "b"}, []string{"b"}},
		{"one positional after marker", 1, []string{"--", "a", "b"}, []string{"b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs, _, _ := argvProbeFlags()
			if err := fs.Parse(tc.argv); err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got := residue(fs, tc.positionals); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("residue = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestArgvParseSubcommand(t *testing.T) {
	usageText := func(w io.Writer) {
		if _, err := io.WriteString(w, "USAGE\n"); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}
	for _, argv := range [][]string{{"-h"}, {"--help"}, {"-hh"}, {"-hfoo"}, {"--help=x"}} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			fs, _, _ := argvProbeFlags()
			code, ok := parseSubcommand(fs, argv, usageText, &stdout, &stderr)
			if code != exitOK || ok || stdout.String() != "USAGE\n" || stderr.Len() != 0 {
				t.Fatalf("code=%d ok=%v stdout=%q stderr=%q", code, ok, stdout.String(), stderr.String())
			}
		})
	}
	t.Run("undeclared option", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		fs, _, _ := argvProbeFlags()
		code, ok := parseSubcommand(fs, []string{"--nope"}, usageText, &stdout, &stderr)
		want := "shachar: unrecognized arguments: --nope\nUSAGE\n"
		if code != exitUsage || ok || stderr.String() != want || stdout.Len() != 0 {
			t.Fatalf("code=%d ok=%v stdout=%q stderr=%q", code, ok, stdout.String(), stderr.String())
		}
	})
	t.Run("valid", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		fs, run, _ := argvProbeFlags()
		code, ok := parseSubcommand(fs, []string{"--run", "r1"}, usageText, &stdout, &stderr)
		if code != exitOK || !ok || *run != "r1" || stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("code=%d ok=%v stdout=%q stderr=%q", code, ok, stdout.String(), stderr.String())
		}
	})
}

func TestArgvRunRootAndConfig(t *testing.T) {
	var configHelp bytes.Buffer
	configUsage(&configHelp)
	var worktreesHelp bytes.Buffer
	worktreesUsage(&worktreesHelp)
	var rootHelp bytes.Buffer
	usage(&rootHelp, newGlobalFlags(&options{}))

	tests := []struct {
		name      string
		argv      []string
		code      int
		stdout    string
		stderrPre string
		stderrHas string
	}{
		{name: "single-dash long", argv: []string{"-repo", "/tmp", "config"}, code: exitUsage, stderrPre: "shachar: unrecognized arguments: -repo"},
		{name: "undeclared global", argv: []string{"--nope", "config"}, code: exitUsage, stderrPre: "shachar: unrecognized arguments: --nope\nusage: shachar"},
		{name: "root help", argv: []string{"-h"}, code: exitOK, stdout: rootHelp.String()},
		{name: "config -hh", argv: []string{"--repo", "R", "config", "-hh"}, code: exitOK, stdout: configHelp.String()},
		{name: "config -hfoo", argv: []string{"--repo", "R", "config", "-hfoo"}, code: exitOK, stdout: configHelp.String()},
		{name: "marker with extra", argv: []string{"--repo", "R", "config", "--", "extra"}, code: exitUsage, stderrHas: "unrecognized arguments: -- extra"},
		{name: "worktrees help", argv: []string{"--repo", "R", "worktrees", "--help"}, code: exitOK, stdout: worktreesHelp.String()},
		{name: "worktrees extra positional", argv: []string{"--repo", "R", "worktrees", "extra"}, code: exitUsage, stderrHas: "unrecognized arguments: extra"},
		{name: "global after subcommand", argv: []string{"--repo", "R", "config", "--json"}, code: exitUsage, stderrHas: "unrecognized arguments: --json"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.argv, &stdout, &stderr)
			if code != tc.code {
				t.Fatalf("code = %d, want %d (stderr %q)", code, tc.code, stderr.String())
			}
			if tc.stdout != "" && stdout.String() != tc.stdout {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tc.stdout)
			}
			if !strings.HasPrefix(stderr.String(), tc.stderrPre) {
				t.Fatalf("stderr = %q, want prefix %q", stderr.String(), tc.stderrPre)
			}
			if !strings.Contains(stderr.String(), tc.stderrHas) {
				t.Fatalf("stderr = %q, want to contain %q", stderr.String(), tc.stderrHas)
			}
		})
	}

	t.Run("terminator before the subcommand", func(t *testing.T) {
		repo := t.TempDir()
		var stdout, stderr bytes.Buffer
		if code := run([]string{"--repo", repo, "--", "config"}, &stdout, &stderr); code != 0 {
			t.Fatalf("code = %d, stderr %q", code, stderr.String())
		}
	})
}

// TestRootUsageNamesTheDrainFamilyAndTheOneFleet pins the root usage's
// subcommand lines: drain replaces focus, and serve and attach act on the
// fleet, not on a named domain.
func TestRootUsageNamesTheDrainFamilyAndTheOneFleet(t *testing.T) {
	var help bytes.Buffer
	usage(&help, newGlobalFlags(&options{}))
	for _, want := range []string{
		"  drain       manage the drain list\n",
		"  serve       serve the fleet\n",
		"  attach      attach to the fleet\n",
	} {
		if !strings.Contains(help.String(), want) {
			t.Errorf("root usage lacks %q:\n%s", want, help.String())
		}
	}
	for _, unwanted := range []string{"  focus ", "fleet domain"} {
		if strings.Contains(help.String(), unwanted) {
			t.Errorf("root usage still carries %q:\n%s", unwanted, help.String())
		}
	}
}

// TestPriorityCeilingFlag pins focus --max-priority's value type: a decimal
// integer 0..4 only, as attach --max-priority takes, with no pN/PN form.
func TestPriorityCeilingFlag(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		var f priorityCeilingFlag
		if f.set || f.String() != "" || f.Type() != "int" {
			t.Fatalf("unset flag = %+v, String %q, Type %q; want unset, \"\", \"int\"", f, f.String(), f.Type())
		}
	})
	for _, raw := range []string{"0", "1", "2", "3", "4"} {
		t.Run("accepts "+raw, func(t *testing.T) {
			var f priorityCeilingFlag
			fs := newSubcommandFlags("probe")
			fs.Var(&f, "max-priority", "")
			if err := fs.Parse([]string{"--max-priority", raw}); err != nil {
				t.Fatalf("parse %q: %v", raw, err)
			}
			if !f.set || strconv.Itoa(f.value) != raw || f.String() != raw {
				t.Fatalf("flag after %q = %+v, String %q", raw, f, f.String())
			}
		})
	}
	for _, raw := range []string{"p2", "P2", "5", "-1", "P5", "2.0", "high", ""} {
		t.Run("rejects "+strconv.Quote(raw), func(t *testing.T) {
			var f priorityCeilingFlag
			if err := f.Set(raw); err == nil {
				t.Fatalf("Set(%q) accepted, flag %+v", raw, f)
			}
			if f.set || f.String() != "" {
				t.Fatalf("Set(%q) refused but left the flag set: %+v", raw, f)
			}
			fs := newSubcommandFlags("probe")
			fs.Var(&f, "max-priority", "")
			err := fs.Parse([]string{"--max-priority=" + raw})
			if err == nil || !strings.Contains(err.Error(), "must be an integer 0-4") {
				t.Fatalf("parse --max-priority=%q: err %v, want the 0-4 refusal", raw, err)
			}
		})
	}
}

// A writer that fails after a prefix catches both swallowed usage errors and
// attempts to continue producing a partial document after the first failure.
type failingCommandOutput struct {
	calls int
	short bool
}

func (w *failingCommandOutput) Write(p []byte) (int, error) {
	w.calls++
	if w.short {
		return len(p) - 1, nil
	}
	return 0, io.ErrClosedPipe
}
func TestCommandWriterKeepsFirstFailureAndStopsWriting(t *testing.T) {
	for _, short := range []bool{false, true} {
		sink := &failingCommandOutput{short: short}
		w := newCommandWriter(sink)
		want := error(io.ErrClosedPipe)
		if short {
			want = io.ErrShortWrite
		}
		if _, err := w.Write([]byte("first")); !errors.Is(err, want) {
			t.Fatalf("Write: %v, want %v", err, want)
		}
		if n, err := w.Write([]byte("second")); n != 0 || !errors.Is(err, want) || sink.calls != 1 {
			t.Fatalf("continued failed output: n=%d err=%v calls=%d", n, err, sink.calls)
		}
	}
}
func TestCommandHelpAndVersionRefuseBrokenOutput(t *testing.T) {
	for _, args := range [][]string{{"-h"}, {"--version"}, {"adherence", "-h"}, {"baseline", "-h"}} {
		for _, short := range []bool{false, true} {
			sink := &failingCommandOutput{short: short}
			if code := run(args, sink, io.Discard); code != exitUsage {
				t.Fatalf("run(%q), short=%v: %d, want %d", args, short, code, exitUsage)
			}
		}
	}
	for _, root := range []bool{false, true} {
		fs, _, _ := argvProbeFlags()
		sink := &failingCommandOutput{}
		var code int
		var ok bool
		if root {
			code, ok = parseRootReported(fs, "probe", []string{"-h"}, adherenceUsage, nil, sink, io.Discard)
		} else {
			code, ok = parseSubcommand(fs, []string{"-h"}, adherenceUsage, sink, io.Discard)
		}
		if code != exitUsage || ok {
			t.Fatalf("parse help root=%v: code=%d continue=%v", root, code, ok)
		}
	}
}

func TestCommandWriterSerializesSharedStreams(t *testing.T) {
	var sink bytes.Buffer
	out, diagnostic := newCommandWriter(&sink), newCommandWriter(&sink)
	diagnostic.mu = out.mu
	var wg sync.WaitGroup
	for _, w := range []*commandWriter{out, diagnostic} {
		wg.Go(func() {
			for range 1000 {
				if _, err := w.Write([]byte("x")); err != nil {
					t.Errorf("Write: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	if sink.Len() != 2000 || out.failed() || diagnostic.failed() {
		t.Fatalf("output: %d bytes, out failed=%v, diagnostic failed=%v", sink.Len(), out.failed(), diagnostic.failed())
	}
}
