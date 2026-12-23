package evalcore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSandbox writes a pass-through sandbox binary: it logs one line per
// invocation to the returned log ("net" or "nonet" by whether the argv
// denies the network, plus " leak" when the argv names any of leaks), then
// runs the wrapped command, skipping a bwrap argv up to "--" or a
// sandbox-exec "-p <profile>".
func fakeSandbox(t *testing.T, leaks ...string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "sandbox"), filepath.Join(dir, "log")
	var leak strings.Builder
	for _, l := range leaks {
		leak.WriteString("case \"$*\" in *'" + l + "'*) line=\"$line leak\";; esac\n")
	}
	script := "#!/bin/sh\n" +
		"case \"$*\" in *--unshare-net*|*'(deny network*)'*) line=nonet;; *) line=net;; esac\n" +
		leak.String() +
		"echo \"$line\" >> '" + log + "'\n" +
		"if [ \"$1\" = -p ]; then shift 2; else while [ $# -gt 0 ] && [ \"$1\" != -- ]; do shift; done; shift; fi\n" +
		"exec \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

// fakeMise lays out a mise install tree under a temp dir: a shims
// directory holding a shim for each tool, a concrete install per tool at
// installs/<tool>/<version>/bin/<tool>, and a mise on bin/ answering
// `mise which <tool>` with that path and logging each call. scripts maps a
// tool to its install's content.
func fakeMise(t *testing.T, scripts map[string]string) (root, log string) {
	t.Helper()
	root = t.TempDir()
	log = filepath.Join(root, "mise.log")
	write := func(rel, data string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var cases strings.Builder
	for tool, data := range scripts {
		install := filepath.Join(root, "installs", tool, "1.0", "bin", tool)
		write("installs/"+tool+"/1.0/bin/"+tool, data)
		write("mise/shims/"+tool, "#!/bin/sh\necho broken-shim; exit 1\n")
		cases.WriteString("  " + tool + ") echo '" + install + "';;\n")
	}
	write("bin/mise", "#!/bin/sh\necho \"$*\" >> '"+log+"'\n[ \"$1\" = which ] || exit 2\ncase \"$2\" in\n"+
		cases.String()+"  *) exit 1;;\nesac\n")
	return root, log
}
