package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/spf13/pflag"
)

func TestRootHelpAndUsagesNameShachar(t *testing.T) {
	render := func(f func(*bytes.Buffer)) string {
		var buf bytes.Buffer
		f(&buf)
		return buf.String()
	}
	outputs := map[string]string{
		"root help":         render(func(b *bytes.Buffer) { usage(b, pflag.NewFlagSet("x", pflag.ContinueOnError)) }),
		"drainUsage":        render(func(b *bytes.Buffer) { drainUsage(b) }),
		"drainAddUsage":     render(func(b *bytes.Buffer) { drainAddUsage(b) }),
		"pauseUsage":        render(func(b *bytes.Buffer) { pauseUsage(b) }),
		"pauseParserUsage":  render(func(b *bytes.Buffer) { pauseParserUsage(b) }),
		"moleculeUsage":     render(func(b *bytes.Buffer) { moleculeUsage(b) }),
		"briefUsage":        render(func(b *bytes.Buffer) { briefUsage(b) }),
		"briefParserUsage":  render(func(b *bytes.Buffer) { briefParserUsage(b) }),
		"admissionUsageErr": render(func(b *bytes.Buffer) { admissionUsageError(b, "x") }),
	}
	for name, out := range outputs {
		if !strings.HasPrefix(out, "usage: shachar ") {
			t.Errorf("%s does not start with \"usage: shachar \":\n%s", name, out)
		}
	}
	var sub bytes.Buffer
	subparserError(&sub, "drain add", drainAddUsage, "x")
	if !strings.HasPrefix(sub.String(), "usage: shachar ") || !strings.HasSuffix(sub.String(), "\nshachar drain add: error: x\n") {
		t.Errorf("subparserError = %q, want usage: shachar ... and a shachar drain add: error: x\\n suffix", sub.String())
	}
	if !strings.HasSuffix(outputs["admissionUsageErr"], "shachar: error: x\n") {
		t.Errorf("admissionUsageError = %q, want a shachar: error: x\\n suffix", outputs["admissionUsageErr"])
	}
}

// TestAdmissionRootUsageListsEverySubcommand pins the root usage's choice list
// to the dispatch registry, so a new subcommand cannot be left out of it.
func TestAdmissionRootUsageListsEverySubcommand(t *testing.T) {
	start := strings.Index(admissionRootUsage, "{")
	end := strings.Index(admissionRootUsage, "}")
	if start < 0 || end < start {
		t.Fatalf("admissionRootUsage has no {choice,list}:\n%s", admissionRootUsage)
	}
	listed := map[string]bool{}
	for _, name := range strings.Split(admissionRootUsage[start+1:end], ",") {
		listed[name] = true
	}
	registered := commandHandlers(options{}, io.Discard, io.Discard)
	for name := range registered {
		if !listed[name] {
			t.Errorf("admissionRootUsage choice list omits %q", name)
		}
	}
	for name := range listed {
		if _, ok := registered[name]; !ok {
			t.Errorf("admissionRootUsage choice list names %q, which is not a registered subcommand", name)
		}
	}
}
