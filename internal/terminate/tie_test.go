package terminate

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func TestParseEnviron(t *testing.T) {
	keys := []string{"A", "B", "C"}
	cases := []struct {
		name string
		data []byte
		keys []string
		want map[string]string
	}{
		{"filter drops unlisted keys", []byte("A=1\x00Z=9\x00B=2\x00"), keys, map[string]string{"A": "1", "B": "2"}},
		{"first occurrence wins", []byte("A=1\x00A=2\x00"), keys, map[string]string{"A": "1"}},
		{"noeq and empty key skipped", []byte("noeq\x00=v\x00A=1\x00A\x00"), keys, map[string]string{"A": "1"}},
		{"value keeps equals", []byte("B=x=y\x00"), keys, map[string]string{"B": "x=y"}},
		{"empty value kept", []byte("C=\x00"), keys, map[string]string{"C": ""}},
		{"no trailing NUL", []byte("A=1\x00B=2"), keys, map[string]string{"A": "1", "B": "2"}},
		{"nil data", nil, keys, map[string]string{}},
		{"nil keys", []byte("A=1\x00"), nil, map[string]string{}},
		{"prefix of a key is not the key", []byte("AA=1\x00"), keys, map[string]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseEnviron(tc.data, tc.keys)
			if got == nil || !maps.Equal(got, tc.want) {
				t.Fatalf("ParseEnviron = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestParseEnvironDoesNotAliasItsInput(t *testing.T) {
	data := []byte("A=value\x00")
	got := ParseEnviron(data, []string{"A"})
	clear(data)
	if got["A"] != "value" {
		t.Fatalf("A = %q after the input was zeroed", got["A"])
	}
}

func TestReadProcEnvironReturnsOnlyTheTieKeys(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/environ is Linux only")
	}
	cmd := exec.Command("sleep", "60")
	cmd.Env = []string{
		"ZELLIJ_PANE_ID=7", "ZELLIJ_SESSION_NAME=tie-s", "HERDR_PANE_ID=w1:p3",
		"SHACHAR_TIE_SECRET=x", "PATH=" + os.Getenv("PATH"),
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	// Between fork and exec the child still carries the PARENT's environment, so poll until the
	// exec has replaced it: a value only the child carries (the parent may already hold tie keys).
	var env map[string]string
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if env, err = ReadProcEnviron(cmd.Process.Pid); err != nil || env["ZELLIJ_SESSION_NAME"] == "tie-s" {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"ZELLIJ_PANE_ID": "7", "ZELLIJ_SESSION_NAME": "tie-s", "HERDR_PANE_ID": "w1:p3"}
	if !maps.Equal(env, want) {
		t.Fatalf("ReadProcEnviron = %v, want %v", env, want)
	}

	if got, err := ReadProcEnviron(1 << 30); err == nil || got != nil {
		t.Fatalf("nonexistent pid: map=%v err=%v", got, err)
	}
}

func TestTiedVia(t *testing.T) {
	paneOf := func(env map[string]string) string { return env["P"] }
	denied := errors.New("denied")
	cases := []struct {
		name   string
		pid    int64
		paneID string
		env    map[string]string
		err    error
		want   error
		reads  int
	}{
		{"equal", 4242, "p1", map[string]string{"P": "p1"}, nil, nil, 1},
		{"different", 4242, "p1", map[string]string{"P": "p2"}, nil, ErrNotTied, 1},
		{"read error", 4242, "p1", nil, denied, denied, 1},
		{"gone", 4242, "p1", nil, os.ErrNotExist, fs.ErrNotExist, 1},
		{"empty pane of env", 4242, "p1", map[string]string{}, nil, ErrNotTied, 1},
		{"empty paneID", 4242, "", map[string]string{"P": ""}, nil, ErrNotTied, 0},
		{"pid 0", 0, "p1", map[string]string{"P": "p1"}, nil, ErrNotTied, 0},
		{"pid 1", 1, "p1", map[string]string{"P": "p1"}, nil, ErrNotTied, 0},
		{"negative pid", -5, "p1", map[string]string{"P": "p1"}, nil, ErrNotTied, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reads []int
			read := func(pid int) (map[string]string, error) {
				reads = append(reads, pid)
				return tc.env, tc.err
			}
			got := TiedVia(read, paneOf)(tc.pid, tc.paneID)
			if tc.want == nil && got != nil {
				t.Fatalf("tied = %v, want nil", got)
			}
			if tc.want != nil && !errors.Is(got, tc.want) {
				t.Fatalf("tied = %v, want %v", got, tc.want)
			}
			if tc.name == "read error" && errors.Is(got, fs.ErrNotExist) {
				t.Fatalf("a denied read must not read as not-exist: %v", got)
			}
			if len(reads) != tc.reads {
				t.Fatalf("reads = %v, want %d", reads, tc.reads)
			}
			if tc.reads == 1 && reads[0] != int(tc.pid) {
				t.Fatalf("read pid %d, want %d", reads[0], tc.pid)
			}
		})
	}
}

func TestTiedViaProcReportsAGonePidAsNotExist(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/environ is Linux only")
	}
	got := TiedVia(ReadProcEnviron, func(map[string]string) string { return "p" })(1<<30, "p")
	if !errors.Is(got, fs.ErrNotExist) {
		t.Fatalf("tied = %v, want fs.ErrNotExist", got)
	}
}

// keepingReader serves data in chunks of at most step bytes and keeps every
// window it wrote into, so a test can check that readZeroing zeroed each
// buffer it dropped (and, once the caller clears the result, the final one).
type keepingReader struct {
	data    []byte
	step    int
	err     error // returned once data is exhausted; nil means io.EOF
	written [][]byte
}

func (r *keepingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), r.step)], r.data)
	r.data = r.data[n:]
	r.written = append(r.written, p[:n])
	return n, nil
}

func (r *keepingReader) allZero() bool {
	for _, w := range r.written {
		if bytes.ContainsFunc(w, func(c rune) bool { return c != 0 }) {
			return false
		}
	}
	return true
}

func TestReadZeroingZeroesEveryBufferItOutgrows(t *testing.T) {
	image := bytes.Repeat([]byte("SECRET=x\x00"), 3000) // 27000 bytes: several doublings past 4096
	r := &keepingReader{data: bytes.Clone(image), step: 1000}
	got, err := readZeroing(r, len(image))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, image) {
		t.Fatalf("read %d bytes, want the %d-byte image", len(got), len(image))
	}
	clear(got)
	if !r.allZero() {
		t.Fatal("a buffer readZeroing dropped still holds part of the image")
	}
}

func TestReadZeroingRefusesAnImageOverTheLimitAndZeroesIt(t *testing.T) {
	r := &keepingReader{data: bytes.Repeat([]byte("A"), 101), step: 7}
	if got, err := readZeroing(r, 100); !errors.Is(err, errEnvironTooLarge) || got != nil {
		t.Fatalf("readZeroing = %d bytes, %v; want nil, errEnvironTooLarge", len(got), err)
	}
	if !r.allZero() {
		t.Fatal("the refused image was not zeroed")
	}
}

func TestReadZeroingAcceptsAnImageExactlyAtTheLimit(t *testing.T) {
	r := &keepingReader{data: bytes.Repeat([]byte("A"), 100), step: 7}
	if got, err := readZeroing(r, 100); err != nil || len(got) != 100 {
		t.Fatalf("readZeroing = %d bytes, %v; want 100, nil", len(got), err)
	}
}

func TestReadZeroingZeroesThePartialImageOnAReadError(t *testing.T) {
	boom := errors.New("boom")
	r := &keepingReader{data: bytes.Repeat([]byte("A"), 5000), step: 900, err: boom}
	if got, err := readZeroing(r, 1<<20); !errors.Is(err, boom) || got != nil {
		t.Fatalf("readZeroing = %d bytes, %v; want nil, boom", len(got), err)
	}
	if !r.allZero() {
		t.Fatal("the partial image was not zeroed after a read error")
	}
}
