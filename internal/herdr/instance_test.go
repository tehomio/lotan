package herdr

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/process"
)

func statusJSON(t *testing.T, socket string) string {
	t.Helper()
	b, err := json.Marshal(socket)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"running":true,"socket":%s,"extra":1}`, b)
}

func fakeSocket(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "herdr.sock")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func statusRunner(session, stdout string) *process.RecordingRunner {
	r := &process.RecordingRunner{}
	r.Register(prefix(session, "status", "server"), stdout, 0)
	return r
}

func statusCount(r *process.RecordingRunner) int { return len(r.CallsMatching(Bin, "status")) }

func wantStatus(t *testing.T, r *process.RecordingRunner, want int, when string) {
	t.Helper()
	if n := statusCount(r); n != want {
		t.Fatalf("%s: status ran %d times, want %d", when, n, want)
	}
}

// wantID fails unless got is path's socket identity with no error.
func wantID(t *testing.T, path, got string, err error, when string) {
	t.Helper()
	want, serr := socketInstance(path)
	if serr != nil {
		t.Fatal(serr)
	}
	if err != nil || got != want {
		t.Fatalf("%s: ServerInstance = %q, %v; want %q", when, got, err, want)
	}
}

// cachedPath is the path the CLI holds for its next reusing call.
func cachedPath(c *CLI) string {
	c.instanceMu.Lock()
	defer c.instanceMu.Unlock()
	return c.socket
}

func notRunningJSON(t *testing.T, socket string) string {
	t.Helper()
	b, err := json.Marshal(socket)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"running":false,"socket":%s}`, b)
}

func TestServerInstanceArgv(t *testing.T) {
	p := fakeSocket(t)
	r := statusRunner("S", statusJSON(t, p))
	if _, err := NewCLI(r, "S", map[string]string{}, 2).ServerInstance(false); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, r, [][]string{{"herdr", "--session", "S", "status", "server", "--json"}})

	r = statusRunner("", statusJSON(t, p))
	if _, err := NewCLI(r, "", map[string]string{}, 2).ServerInstance(false); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, r, [][]string{{"herdr", "status", "server", "--json"}})
}

func TestServerInstanceIdentity(t *testing.T) {
	p := fakeSocket(t)
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%d:%d:%d.%09d", st.Dev, st.Ino, st.Ctim.Sec, st.Ctim.Nsec)
	c := NewCLI(statusRunner("", statusJSON(t, p)), "", map[string]string{}, 2)
	for _, reuse := range []bool{false, true, false} {
		got, err := c.ServerInstance(reuse)
		if err != nil || got != want {
			t.Fatalf("ServerInstance(%t) = %q, %v; want %q", reuse, got, err, want)
		}
	}
}

func TestServerInstanceChangesWhenSocketReplaced(t *testing.T) {
	p := fakeSocket(t)
	r := statusRunner("", statusJSON(t, p))
	c := NewCLI(r, "", map[string]string{}, 2)
	before, err := c.ServerInstance(false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p+".new", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p+".new", p); err != nil {
		t.Fatal(err)
	}
	after, err := c.ServerInstance(true)
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatalf("identity unchanged after replacing the socket: %q", before)
	}
	wantStatus(t, r, 1, "replacement seen through the reused path's stat")
}

func TestServerInstanceRefusals(t *testing.T) {
	p := fakeSocket(t)
	q, _ := json.Marshal(p)
	missing, _ := json.Marshal(filepath.Join(t.TempDir(), "gone.sock"))
	cases := map[string]string{
		"not running":      fmt.Sprintf(`{"running":false,"socket":%s}`, q),
		"running absent":   fmt.Sprintf(`{"socket":%s}`, q),
		"running wrong":    fmt.Sprintf(`{"running":"yes","socket":%s}`, q),
		"socket absent":    `{"running":true}`,
		"socket empty":     `{"running":true,"socket":""}`,
		"socket relative":  `{"running":true,"socket":"herdr.sock"}`,
		"not json":         `not json`,
		"trailing garbage": fmt.Sprintf(`{"running":true,"socket":%s} garbage`, q),
		"missing path":     fmt.Sprintf(`{"running":true,"socket":%s}`, missing),
	}
	// reuse=false runs on a fresh CLI. reuse=true runs on a CLI whose cache a
	// resolve filled and a reusing call then consumed, so it must resolve
	// again rather than stat a path it no longer holds.
	refused := func(t *testing.T, reuse bool, out string, code int) {
		t.Helper()
		r := statusRunner("", statusJSON(t, p))
		c := NewCLI(r, "", map[string]string{}, 2)
		calls := 1
		if reuse {
			for _, prime := range []bool{false, true} {
				got, err := c.ServerInstance(prime)
				wantID(t, p, got, err, fmt.Sprintf("priming call (reuse %t)", prime))
			}
			wantStatus(t, r, 1, "after priming")
			calls = 2
		}
		r.Register(prefix("", "status", "server"), out, code)
		got, err := c.ServerInstance(reuse)
		if got != "" {
			t.Fatalf("got %q, want empty", got)
		}
		assertHerdr(t, err, "")
		wantStatus(t, r, calls, "the refused call asked herdr")
	}
	for _, reuse := range []bool{false, true} {
		for name, out := range cases {
			t.Run(fmt.Sprintf("%s/reuse=%t", name, reuse), func(t *testing.T) { refused(t, reuse, out, 0) })
		}
		t.Run(fmt.Sprintf("non-zero exit/reuse=%t", reuse), func(t *testing.T) { refused(t, reuse, "", 1) })
	}
}

func TestServerInstanceScrubsSocketPathInErrors(t *testing.T) {
	bad, _ := json.Marshal("/nonexistent/\x1b[31mred/herdr.sock")
	out := fmt.Sprintf(`{"running":true,"socket":%s}`, bad)
	_, err := NewCLI(statusRunner("", out), "", map[string]string{}, 2).ServerInstance(false)
	assertHerdr(t, err, "")
	if strings.ContainsRune(err.Error(), 0x1b) {
		t.Fatalf("error carries an ESC byte: %q", err.Error())
	}
}

func TestServerInstanceCacheIsConsumedByOneCall(t *testing.T) {
	p := fakeSocket(t)
	r := statusRunner("", statusJSON(t, p))
	c := NewCLI(r, "", map[string]string{}, 2)
	// A resolve caches; a reusing call consumes it; the next reusing call
	// finds nothing, resolves, and caches again.
	for i, step := range []struct {
		reuse bool
		want  int
	}{{false, 1}, {true, 1}, {true, 2}, {true, 2}} {
		if _, err := c.ServerInstance(step.reuse); err != nil {
			t.Fatal(err)
		}
		wantStatus(t, r, step.want, fmt.Sprintf("after call %d (reuse %t)", i+1, step.reuse))
	}
}

func TestServerInstanceReuseFalseAlwaysResolves(t *testing.T) {
	p := fakeSocket(t)
	r := statusRunner("", statusJSON(t, p))
	c := NewCLI(r, "", map[string]string{}, 2)
	for i := 1; i <= 3; i++ {
		got, err := c.ServerInstance(false)
		wantID(t, p, got, err, fmt.Sprintf("reuse-false call %d", i))
		wantStatus(t, r, i, fmt.Sprintf("after reuse-false call %d", i))
	}
}

func TestServerInstanceOneStatusPerBracket(t *testing.T) {
	p := fakeSocket(t)
	r := statusRunner("", statusJSON(t, p))
	c := NewCLI(r, "", map[string]string{}, 2)
	// Three brackets (reuse true, then false). The first resolves twice from
	// cold; later ones once, the before-call reusing the previous after-call's path.
	for i, step := range []struct {
		reuse bool
		want  int
	}{{true, 1}, {false, 2}, {true, 2}, {false, 3}, {true, 3}, {false, 4}} {
		got, err := c.ServerInstance(step.reuse)
		wantID(t, p, got, err, fmt.Sprintf("call %d (reuse %t)", i+1, step.reuse))
		wantStatus(t, r, step.want, fmt.Sprintf("after call %d (reuse %t)", i+1, step.reuse))
	}
}

func TestServerInstanceAfterCallSeesAMovedPath(t *testing.T) {
	p := fakeSocket(t)
	q := fakeSocket(t)
	r := statusRunner("", statusJSON(t, p))
	c := NewCLI(r, "", map[string]string{}, 2)
	first, err := c.ServerInstance(false) // caches P
	if err != nil {
		t.Fatal(err)
	}
	r.Register(prefix("", "status", "server"), statusJSON(t, q), 0)
	// second and third are one bracket, which disagrees, so measureAround proves nothing.
	second, err := c.ServerInstance(true) // stats the stale P
	if err != nil || second != first {
		t.Fatalf("reusing call = %q, %v; want %q", second, err, first)
	}
	wantStatus(t, r, 1, "after the reusing call")
	third, err := c.ServerInstance(false) // re-resolves to Q
	if err != nil {
		t.Fatal(err)
	}
	if third == second {
		t.Fatalf("bracket would bind to the stale socket: both %q", third)
	}
	wantStatus(t, r, 2, "after the reuse-false call")
}

func TestServerInstanceAfterCallRechecksRunning(t *testing.T) {
	p := fakeSocket(t)
	r := statusRunner("", statusJSON(t, p))
	c := NewCLI(r, "", map[string]string{}, 2)
	first, err := c.ServerInstance(false) // caches P
	if err != nil {
		t.Fatal(err)
	}
	r.Register(prefix("", "status", "server"), notRunningJSON(t, p), 0) // P still on disk
	second, err := c.ServerInstance(true)
	if err != nil || second != first {
		t.Fatalf("reusing call = %q, %v; want %q", second, err, first)
	}
	got, err := c.ServerInstance(false)
	if got != "" {
		t.Fatalf("got %q, want empty: a stale socket must be refused", got)
	}
	assertHerdr(t, err, "herdr status server: the server is not running")
}

// The reuse-false call runs with a path still cached (unlike the two tests
// above, where a reusing call consumed it first), so honouring that cache
// would return the stale P instead of asking herdr.
func TestServerInstanceReuseFalseIgnoresACachedPath(t *testing.T) {
	t.Run("moved path", func(t *testing.T) {
		p := fakeSocket(t)
		q := fakeSocket(t)
		r := statusRunner("", statusJSON(t, p))
		c := NewCLI(r, "", map[string]string{}, 2)
		first, err := c.ServerInstance(false) // caches P
		if err != nil {
			t.Fatal(err)
		}
		if got := cachedPath(c); got != p {
			t.Fatalf("precondition: cached path = %q, want P %q", got, p)
		}
		r.Register(prefix("", "status", "server"), statusJSON(t, q), 0)
		want, err := socketInstance(q)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ServerInstance(false)
		if err != nil || got != want || got == first {
			t.Fatalf("reuse-false call with P cached = %q, %v; want Q's %q (P's is %q)", got, err, want, first)
		}
		wantStatus(t, r, 2, "after the second reuse-false call")
	})
	t.Run("server not running", func(t *testing.T) {
		p := fakeSocket(t)
		r := statusRunner("", statusJSON(t, p))
		c := NewCLI(r, "", map[string]string{}, 2)
		if _, err := c.ServerInstance(false); err != nil { // caches P
			t.Fatal(err)
		}
		if got := cachedPath(c); got != p {
			t.Fatalf("precondition: cached path = %q, want P %q", got, p)
		}
		r.Register(prefix("", "status", "server"), notRunningJSON(t, p), 0) // P still on disk
		got, err := c.ServerInstance(false)
		if got != "" {
			t.Fatalf("got %q, want empty: a stale cached socket must be refused", got)
		}
		assertHerdr(t, err, "herdr status server: the server is not running")
	})
}

func TestServerInstanceReusedPathIsConsumedBeforeItsStat(t *testing.T) {
	p := fakeSocket(t)
	r := statusRunner("", statusJSON(t, p))
	c := NewCLI(r, "", map[string]string{}, 2)
	if _, err := c.ServerInstance(false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	got, err := c.ServerInstance(true)
	if got != "" {
		t.Fatalf("got %q, want empty", got)
	}
	assertHerdr(t, err, "")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ServerInstance(true); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, r, 2, "the failed stat left nothing cached")
}

func TestServerInstanceReResolveRechecksRunning(t *testing.T) {
	p := fakeSocket(t)
	r := statusRunner("", statusJSON(t, p))
	c := NewCLI(r, "", map[string]string{}, 2)
	if _, err := c.ServerInstance(false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ServerInstance(true); err == nil {
		t.Fatal("stat of a removed socket succeeded")
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.Register(prefix("", "status", "server"), notRunningJSON(t, p), 0)
	got, err := c.ServerInstance(true) // nothing cached: a reusing call re-checks
	if got != "" {
		t.Fatalf("got %q, want empty: a stale socket must be refused on re-resolve", got)
	}
	assertHerdr(t, err, "herdr status server: the server is not running")
}

func TestServerInstanceCachesOnlyFullSuccess(t *testing.T) {
	t.Run("refused status", func(t *testing.T) {
		p := fakeSocket(t)
		r := statusRunner("", notRunningJSON(t, p))
		c := NewCLI(r, "", map[string]string{}, 2)
		if _, err := c.ServerInstance(false); err == nil {
			t.Fatal("not-running status accepted")
		}
		r.Register(prefix("", "status", "server"), statusJSON(t, p), 0)
		if _, err := c.ServerInstance(true); err != nil {
			t.Fatal(err)
		}
		wantStatus(t, r, 2, "the refused status cached nothing")
	})
	t.Run("failed stat", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "later.sock")
		r := statusRunner("", statusJSON(t, p))
		c := NewCLI(r, "", map[string]string{}, 2)
		if _, err := c.ServerInstance(false); err == nil {
			t.Fatal("missing socket accepted")
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.ServerInstance(true); err != nil {
			t.Fatal(err)
		}
		wantStatus(t, r, 2, "the failed stat cached nothing")
	})
}

func TestServerInstanceFailedResolveLeavesNothingCached(t *testing.T) {
	p := fakeSocket(t)
	r := statusRunner("", statusJSON(t, p))
	c := NewCLI(r, "", map[string]string{}, 2)
	got, err := c.ServerInstance(false) // caches P
	wantID(t, p, got, err, "the first resolve")
	wantStatus(t, r, 1, "after the first resolve")
	r.Register(prefix("", "status", "server"), notRunningJSON(t, p), 0)
	if got, err := c.ServerInstance(false); got != "" || err == nil {
		t.Fatalf("not-running status accepted: %q, %v", got, err)
	}
	wantStatus(t, r, 2, "after the failed resolve")
	r.Register(prefix("", "status", "server"), statusJSON(t, p), 0)
	got, err = c.ServerInstance(true)
	wantID(t, p, got, err, "the reusing call after the failed resolve")
	wantStatus(t, r, 3, "the failed reuse-false call cleared the cache on entry")
}

func TestServerInstanceFailedOpBracketDoesNotShiftTheResolve(t *testing.T) {
	p := fakeSocket(t)
	r := statusRunner("", statusJSON(t, p))
	c := NewCLI(r, "", map[string]string{}, 2)
	for i, step := range []struct {
		what  string
		reuse bool
		want  int
	}{
		{"an earlier after-call", false, 1},
		{"a bracket whose op fails: no after-call", true, 1},
		{"the next bracket's before: nothing cached", true, 2},
		{"its after-call", false, 3},
	} {
		got, err := c.ServerInstance(step.reuse)
		wantID(t, p, got, err, fmt.Sprintf("call %d, %s", i+1, step.what))
		wantStatus(t, r, step.want, fmt.Sprintf("call %d, %s", i+1, step.what))
	}
}
