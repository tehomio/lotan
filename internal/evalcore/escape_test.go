package evalcore

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The agent may write anything in its scratch directory, so nothing the
// host does there after pi ran may follow a symlink the agent planted.

// shellPi writes a pi stand-in running body under sh.
func shellPi(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pi")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPiRunnerNeverReadsPiOutputThroughAPlantedSymlink(t *testing.T) {
	const secret = "HOST-PRIVATE-KEY-MATERIAL-31337"
	victim := filepath.Join(t.TempDir(), "id_rsa")
	writeFile(t, victim, []byte(secret+"\n"))
	// Point stdout and stderr in the scratch root at the host file.
	pi := shellPi(t, `echo real-stderr >&2
s=$(dirname "$HOME")
ln -sf '`+victim+`' "$s/stdout"
ln -sf '`+victim+`' "$s/stderr"
exit 1`)
	out, err := (&PiRunner{UnsafeNoSandbox: true, Pi: pi}).Run(context.Background(), TrialSpec{ID: "t", Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out.Events), secret) || strings.Contains(out.Error, secret) {
		t.Fatalf("trial output reveals the host file: events %q, error %q", out.Events, out.Error)
	}
	if !strings.Contains(out.Error, "real-stderr") {
		t.Errorf("error = %q, want pi's own stderr", out.Error)
	}
}

func TestPiRunnerRemovesTheLoginWithoutFollowingAPlantedAgentDir(t *testing.T) {
	victim := t.TempDir()
	writeFile(t, filepath.Join(victim, "auth.json"), []byte(`{"operator":"login"}`))
	pi := shellPi(t, `[ "$1" = auth ] && exit 0
rm -rf "$PI_CODING_AGENT_DIR" && ln -s '`+victim+`' "$PI_CODING_AGENT_DIR"
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"done"}]}}'`)
	r := &PiRunner{UnsafeNoSandbox: true, Pi: pi, HostAgentDir: hostStore(t)}
	_, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "p"})
	if _, serr := os.Stat(filepath.Join(victim, "auth.json")); serr != nil {
		t.Fatalf("the login removal followed the planted agent dir: %v", serr)
	}
	if err == nil {
		t.Error("Run succeeded although the seeded login could not be removed")
	}
}

func TestExtractTarRefusesWritingThroughAnEscapingSymlink(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	// y -> x/.. is local while x is absent; x -> . then makes y the parent
	// of the checkout, and y/evil would land beside it.
	for _, l := range [][2]string{{"y", "x/.."}, {"x", "."}, {"y/evil", "planted"}} {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: l[0], Linkname: l[1], Mode: 0o777}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	work := filepath.Join(parent, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := extractTar(&buf, work); !errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v, want ErrRefused", err)
	}
	if _, err := os.Lstat(filepath.Join(parent, "evil")); err == nil {
		t.Error("an archive entry was written outside the checkout")
	}
}
