package usage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const stateFixturePath = "testdata/provider-failover-state.json"

func writeStateFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), FailoverStateFileName)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// stateEntry builds a one-entry document for key "k".
func stateEntry(fetched string, slots string) string {
	return `{"stateVersion":5,"usageByProvider":{"k":{"fetchedAt":` + fetched + slots + `}}}`
}

func stateReadK(t *testing.T, body string) (StateReading, bool) {
	t.Helper()
	m, err := ReadFailoverState(writeStateFile(t, body), []string{"k"})
	if err != nil || m == nil {
		t.Fatalf("err=%v map=%v", err, m)
	}
	r, ok := m["k"]
	return r, ok
}

func stateMustFail(t *testing.T, body string, target error) {
	t.Helper()
	m, err := ReadFailoverState(writeStateFile(t, body), []string{"k", "anthropic"})
	if err == nil || m != nil {
		t.Fatalf("body %q: want error and nil map, got %v %v", body, m, err)
	}
	if target != nil && !errors.Is(err, target) {
		t.Fatalf("body %q: err %v is not %v", body, err, target)
	}
	if strings.Contains(err.Error(), "STATEFILE-SENTINEL") {
		t.Fatalf("error leaks content: %v", err)
	}
}

func readFixture(t *testing.T, keys ...string) map[string]StateReading {
	t.Helper()
	m, err := ReadFailoverState(stateFixturePath, keys)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Readings identify their windows by length
func TestReadFailoverStateMapsWindowsByWindowSeconds(t *testing.T) {
	r, ok := readFixture(t, "anthropic")["anthropic"]
	if !ok || r.Key != "anthropic" {
		t.Fatalf("reading: %+v", r)
	}
	at := time.UnixMilli(1767225600000)
	if !r.FetchedAt.Equal(at) || !r.Sample.ObservedAt.Equal(at) {
		t.Fatalf("times: %v %v", r.FetchedAt, r.Sample.ObservedAt)
	}
	want5 := Window{Utilization: 42.5, ResetsAt: time.UnixMilli(1767240000000), Present: true}
	want7 := Window{Utilization: 61, ResetsAt: time.UnixMilli(1767744000000), Present: true}
	if r.Sample.FiveHour != want5 || r.Sample.SevenDay != want7 {
		t.Fatalf("windows: %+v", r.Sample)
	}
	r, _ = stateReadK(t, stateEntry("1000",
		`,"primary":{"usedPercent":70,"windowSeconds":604800},"secondary":{"usedPercent":20,"windowSeconds":18000}`))
	if r.Sample.SevenDay.Utilization != 70 || r.Sample.FiveHour.Utilization != 20 {
		t.Fatalf("by seconds: %+v", r.Sample)
	}
	r, _ = stateReadK(t, stateEntry("1000", `,"primary":{"usedPercent":150},"secondary":{"usedPercent":-5}`))
	if r.Sample.FiveHour.Utilization != 100 || r.Sample.SevenDay.Utilization != 0 || !r.Sample.SevenDay.Present {
		t.Fatalf("clamp: %+v", r.Sample)
	}
}

func TestReadFailoverStateSlotFallbackWhenWindowSecondsAbsent(t *testing.T) {
	for _, ws := range []string{``, `,"windowSeconds":0`, `,"windowSeconds":null`} {
		r, ok := stateReadK(t, stateEntry("1000",
			`,"primary":{"usedPercent":1`+ws+`},"secondary":{"usedPercent":2`+ws+`}`))
		if !ok || !r.Sample.FiveHour.Present || r.Sample.FiveHour.Utilization != 1 ||
			!r.Sample.SevenDay.Present || r.Sample.SevenDay.Utilization != 2 {
			t.Fatalf("ws %q: %+v", ws, r.Sample)
		}
	}
}

func TestReadFailoverStateUnknownWindowSecondsIgnored(t *testing.T) {
	r, ok := stateReadK(t, stateEntry("1000",
		`,"primary":{"usedPercent":1,"windowSeconds":3600},"secondary":{"usedPercent":2,"windowSeconds":604800}`))
	if !ok || r.Sample.FiveHour.Present || !r.Sample.SevenDay.Present {
		t.Fatalf("%+v", r.Sample)
	}
	r, ok = stateReadK(t, stateEntry("1000",
		`,"primary":{"usedPercent":1,"windowSeconds":"18000"},"secondary":{"usedPercent":2,"windowSeconds":604800}`))
	if !ok || r.Sample.FiveHour.Present || !r.Sample.SevenDay.Present {
		t.Fatalf("string seconds: %+v", r.Sample)
	}
	if _, ok := stateReadK(t, stateEntry("1000",
		`,"primary":{"usedPercent":1,"windowSeconds":3600},"secondary":{"usedPercent":2,"windowSeconds":86400}`)); ok {
		t.Fatal("both unknown must yield no entry")
	}
}

func TestReadFailoverStateSameWindowPrimaryWins(t *testing.T) {
	r, _ := stateReadK(t, stateEntry("1000",
		`,"primary":{"usedPercent":30,"windowSeconds":18000},"secondary":{"usedPercent":90,"windowSeconds":18000}`))
	if r.Sample.FiveHour.Utilization != 30 || r.Sample.SevenDay.Present {
		t.Fatalf("5h pair: %+v", r.Sample)
	}
	r, _ = stateReadK(t, stateEntry("1000",
		`,"primary":{"usedPercent":30,"windowSeconds":604800},"secondary":{"usedPercent":90,"windowSeconds":604800}`))
	if r.Sample.SevenDay.Utilization != 30 || r.Sample.FiveHour.Present {
		t.Fatalf("7d pair: %+v", r.Sample)
	}
	r, _ = stateReadK(t, stateEntry("1000",
		`,"primary":{"usedPercent":30,"windowSeconds":0},"secondary":{"usedPercent":90,"windowSeconds":18000}`))
	if r.Sample.FiveHour.Utilization != 30 || r.Sample.SevenDay.Present {
		t.Fatalf("fallback primary: %+v", r.Sample)
	}
	r, _ = stateReadK(t, stateEntry("1000",
		`,"primary":{"windowSeconds":18000},"secondary":{"usedPercent":90,"windowSeconds":18000}`))
	if r.Sample.FiveHour.Utilization != 90 || r.Sample.SevenDay.Present {
		t.Fatalf("absent primary: %+v", r.Sample)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Readings identify their windows by length
func TestReadFailoverStateSevenDayOnlyAccount(t *testing.T) {
	r, ok := readFixture(t, "anthropic-account-2")["anthropic-account-2"]
	if !ok {
		t.Fatal("no reading")
	}
	reset := time.UnixMilli(1767700000000)
	if r.Sample.FiveHour != (Window{}) {
		t.Fatalf("5h synthesised: %+v", r.Sample.FiveHour)
	}
	if r.Sample.SevenDay != (Window{Utilization: 60, ResetsAt: reset, Present: true}) {
		t.Fatalf("7d: %+v", r.Sample.SevenDay)
	}
	pct, at, eok := r.Sample.Effective()
	if pct != 60 || !at.Equal(reset) || !eok {
		t.Fatalf("effective: %v %v %v", pct, at, eok)
	}
	for _, th := range []float64{95, 50} {
		w, bok := r.Sample.BindingWindow(th)
		if !bok || w != r.Sample.SevenDay {
			t.Fatalf("binding(%v): %+v %v", th, w, bok)
		}
	}
	if !r.FetchedAt.Equal(time.UnixMilli(1767225000000)) {
		t.Fatalf("fetched: %v", r.FetchedAt)
	}
}

func TestReadFailoverStateAbsentWindowAndAbsentKey(t *testing.T) {
	m := readFixture(t, "anthropic-account-3", "anthropic-account-9")
	if m == nil || len(m) != 0 {
		t.Fatalf("want empty non-nil, got %v", m)
	}
	if m := readFixture(t, "anthropic"); len(m) != 1 {
		t.Fatalf("only requested keys: %v", m)
	}
	if m := readFixture(t); m == nil || len(m) != 0 {
		t.Fatalf("nil keys: %v", m)
	}
	for name, slots := range map[string]string{
		"string pct":   `,"primary":{"usedPercent":"60"}`,
		"number slot":  `,"primary":5,"secondary":7`,
		"array slot":   `,"primary":[1],"secondary":[]`,
		"null pct":     `,"primary":{"usedPercent":null}`,
		"missing slot": ``,
	} {
		if _, ok := stateReadK(t, stateEntry("1000", slots)); ok {
			t.Errorf("%s: want no entry", name)
		}
	}
	if _, ok := stateReadK(t, `{"stateVersion":5,"usageByProvider":{"k":[1]}}`); ok {
		t.Error("non-object entry")
	}
	if _, ok := stateReadK(t, `{"stateVersion":5,"usageByProvider":{"k":5}}`); ok {
		t.Error("number entry")
	}
	slot := `,"primary":{"usedPercent":10}`
	for _, body := range []string{
		`{"stateVersion":5,"usageByProvider":{"k":{"primary":{"usedPercent":10}}}}`,
		`{"stateVersion":5,"usageByProvider":{"k":{"fetchedAt":null` + slot + `}}}`,
		stateEntry("0", slot), stateEntry("-1", slot), stateEntry(`"5"`, slot), stateEntry("1e19", slot),
	} {
		if _, ok := stateReadK(t, body); ok {
			t.Errorf("fetchedAt case %s: want no entry", body)
		}
	}
	r, ok := stateReadK(t, stateEntry("1e15", slot))
	if !ok || !r.FetchedAt.Equal(time.UnixMilli(1000000000000000)) {
		t.Fatalf("1e15: %+v %v", r, ok)
	}
	// Wrong-case top-level keys are ignored (exact-key lookup).
	wrong := writeStateFile(t, `{"stateVersion":5,"UsageByProvider":{"anthropic":{"fetchedAt":1767225600000,"primary":{"usedPercent":10,"windowSeconds":18000}}}}`)
	wm, err := ReadFailoverState(wrong, []string{"anthropic"})
	if err != nil || wm == nil || len(wm) != 0 {
		t.Fatalf("wrong-case key: %v %v", wm, err)
	}
}

func TestReadFailoverStateMissingResetAtIsNominal(t *testing.T) {
	fetched := time.UnixMilli(1000000)
	nominal := func(slots string) StateReading {
		r, ok := stateReadK(t, stateEntry("1000000", slots))
		if !ok {
			t.Fatalf("no reading for %s", slots)
		}
		return r
	}
	r := nominal(`,"primary":{"usedPercent":5}`)
	if w := r.Sample.FiveHour; !w.NominalReset || !w.Present || !w.ResetsAt.Equal(fetched.Add(FiveHour)) {
		t.Fatalf("missing: %+v", w)
	}
	r = nominal(`,"secondary":{"usedPercent":5,"resetAt":0}`)
	if w := r.Sample.SevenDay; !w.NominalReset || !w.ResetsAt.Equal(fetched.Add(SevenDay)) {
		t.Fatalf("zero: %+v", w)
	}
	for _, v := range []string{"-1", "null", "1e19", `"5"`} {
		r = nominal(`,"primary":{"usedPercent":5,"resetAt":` + v + `}`)
		if !r.Sample.FiveHour.NominalReset {
			t.Fatalf("resetAt %s should be nominal", v)
		}
	}
	r = nominal(`,"primary":{"usedPercent":5,"resetAt":2000000}`)
	if w := r.Sample.FiveHour; w.NominalReset || !w.ResetsAt.Equal(time.UnixMilli(2000000)) {
		t.Fatalf("positive: %+v", w)
	}
	r = nominal(`,"primary":{"usedPercent":5,"resetAt":1e15}`)
	if w := r.Sample.FiveHour; w.NominalReset || !w.ResetsAt.Equal(time.UnixMilli(1000000000000000)) {
		t.Fatalf("1e15: %+v", w)
	}
}

func TestReadFailoverStateIgnoresCredentialHashAndExtraKeys(t *testing.T) {
	keys := []string{"anthropic", "anthropic-account-2", "anthropic-account-3"}
	a := readFixture(t, keys...)
	body := `{"stateVersion":5,"other":{"x":1},"usageByProvider":{
	"anthropic":{"fetchedAt":1767225600000,"credentialHash":"zzz","unknownKey":{"a":[1]},
	  "primary":{"usedPercent":42.5,"resetAt":1767240000000,"windowSeconds":18000},
	  "secondary":{"usedPercent":61,"resetAt":1767744000000,"windowSeconds":604800}},
	"anthropic-account-2":{"fetchedAt":1767225000000,
	  "secondary":{"usedPercent":60,"resetAt":1767700000000,"windowSeconds":604800}},
	"anthropic-account-3":{"fetchedAt":1767225600000,"primary":null,
	  "secondary":{"resetAt":1767700000000,"windowSeconds":604800}}}}`
	b, err := ReadFailoverState(writeStateFile(t, body), keys)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("differ:\n%+v\n%+v", a, b)
	}
	s := fmt.Sprintf("%+v", a)
	if strings.Contains(s, "a1b2c3d4e5f6") || strings.Contains(s, "STATEFILE-SENTINEL-EXTRA") {
		t.Fatalf("leak: %s", s)
	}
}

func TestReadFailoverStateUnknownVersionIsError(t *testing.T) {
	if _, err := ReadFailoverState(writeStateFile(t, `{"stateVersion":5,"usageByProvider":{}}`), nil); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{`4`, `6`, `null`, `"5"`, `5.5`, `[5]`} {
		stateMustFail(t, `{"stateVersion":`+v+`,"usageByProvider":{}}`, errFailoverStateVersion)
	}
	stateMustFail(t, `{"usageByProvider":{}}`, errFailoverStateVersion)
	stateMustFail(t, `{"StateVersion":5,"usageByProvider":{}}`, errFailoverStateVersion)
	if _, err := ReadFailoverState(writeStateFile(t, `{"stateVersion":5,"STATEVERSION":4,"usageByProvider":{}}`), nil); err != nil {
		t.Fatalf("other-case key must be ignored: %v", err)
	}
}

func TestReadFailoverStateUnparseableIsError(t *testing.T) {
	for _, body := range []string{
		`{`, ``, `[]`, `null`, `{"stateVersion":5,"usageByProvider":[]}`,
		`{"stateVersion":5,"usageByProvider":3}`,
		`{"stateVersion":5,"usageByProvider":{"k":{"fetchedAt":1,"credentialHash":"STATEFILE-SENTINEL-BODY`,
	} {
		stateMustFail(t, body, errFailoverStateSyntax)
	}
}

func stateWithTimeout(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return within 5s", what)
	}
}

const stateValidDoc = `{"stateVersion":5,"usageByProvider":{"k":{"fetchedAt":1000,"primary":{"usedPercent":10}}}}`

func TestReadFailoverStateRefusesNonRegularAndOversize(t *testing.T) {
	if MaxFailoverStateBytes != 4<<20 {
		t.Fatalf("MaxFailoverStateBytes = %d", MaxFailoverStateBytes)
	}
	dir := t.TempDir()
	m, err := ReadFailoverState(filepath.Join(dir, "missing.json"), []string{"k"})
	if m != nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: %v %v", m, err)
	}
	m, err = ReadFailoverState(dir, []string{"k"})
	if m != nil || !errors.Is(err, errFailoverStateShape) {
		t.Fatalf("dir: %v %v", m, err)
	}
	fifo := filepath.Join(dir, "fifo")
	stateWithTimeout(t, "mkfifo", func() {
		if e := syscall.Mkfifo(fifo, 0o600); e != nil {
			t.Error(e)
		}
	})
	stateWithTimeout(t, "fifo read", func() { m, err = ReadFailoverState(fifo, []string{"k"}) })
	if m != nil || err == nil {
		t.Fatalf("fifo: %v %v", m, err)
	}
	target := writeStateFile(t, stateValidDoc)
	link := filepath.Join(dir, "link")
	if e := os.Symlink(target, link); e != nil {
		t.Fatal(e)
	}
	if m, err = ReadFailoverState(link, []string{"k"}); m != nil || err == nil {
		t.Fatalf("symlink: %v %v", m, err)
	}
	pad := func(n int) string { return stateValidDoc + strings.Repeat(" ", n-len(stateValidDoc)) }
	m, err = ReadFailoverState(writeStateFile(t, pad(MaxFailoverStateBytes+1)), []string{"k"})
	if m != nil || !errors.Is(err, errFailoverStateShape) {
		t.Fatalf("oversize: %v %v", m, err)
	}
	m, err = ReadFailoverState(writeStateFile(t, pad(MaxFailoverStateBytes)), []string{"k"})
	if err != nil || len(m) != 1 {
		t.Fatalf("exact bound: %v %v", m, err)
	}
}

func TestReadFailoverStateReadsNoToken(t *testing.T) {
	const tok = "TOKEN-SENTINEL-XYZ"
	setup := func(t *testing.T) (state, auth, side string) {
		d := t.TempDir()
		auth = filepath.Join(d, "auth.json")
		side = filepath.Join(d, "pi-multi-account-proxy-oauth.json")
		state = FailoverStatePath(auth)
		if err := os.WriteFile(state, []byte(stateValidDoc), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	check := func(t *testing.T, state string) {
		var m map[string]StateReading
		var err error
		stateWithTimeout(t, "read", func() { m, err = ReadFailoverState(state, []string{"k"}) })
		if err != nil || len(m) != 1 {
			t.Fatalf("%v %v", m, err)
		}
		if strings.Contains(fmt.Sprintf("%+v", m), tok) {
			t.Fatal("token leaked")
		}
	}
	t.Run("absent", func(t *testing.T) { s, _, _ := setup(t); check(t, s) })
	t.Run("directories", func(t *testing.T) {
		s, a, p := setup(t)
		for _, x := range []string{a, p} {
			if err := os.Mkdir(x, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		check(t, s)
	})
	t.Run("fifos", func(t *testing.T) {
		s, a, p := setup(t)
		for _, x := range []string{a, p} {
			stateWithTimeout(t, "mkfifo", func() {
				if err := syscall.Mkfifo(x, 0o600); err != nil {
					t.Error(err)
				}
			})
		}
		check(t, s)
	})
	t.Run("unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 000 is not enforced for root; directory and FIFO siblings cover it")
		}
		s, a, p := setup(t)
		for _, x := range []string{a, p} {
			if err := os.WriteFile(x, []byte(tok), 0o000); err != nil {
				t.Fatal(err)
			}
		}
		check(t, s)
	})
}

func TestFailoverStatePathIsBesideAuthFile(t *testing.T) {
	for in, want := range map[string]string{
		"/home/u/.pi/agent/auth.json": "/home/u/.pi/agent/provider-failover-state.json",
		"auth.json":                   "provider-failover-state.json",
		"/x/y/custom.json":            "/x/y/provider-failover-state.json",
	} {
		if got := FailoverStatePath(in); got != want {
			t.Errorf("%q: %q want %q", in, got, want)
		}
	}
}

func TestFailoverStateExposure(t *testing.T) {
	uid := os.Getuid()
	mk := func(mode os.FileMode) string {
		p := writeStateFile(t, "STATEFILE-SENTINEL-BODY")
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, mode := range []os.FileMode{0o600, 0o400, 0o620} {
		if w, ex := FailoverStateExposure(mk(mode)); ex || w != "" {
			t.Errorf("%04o: %q %v", mode, w, ex)
		}
	}
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604} {
		p := mk(mode)
		w, ex := FailoverStateExposure(p)
		if !ex || !strings.HasPrefix(w, "lotan: warning: ") || !strings.Contains(w, strconv.Quote(p)) ||
			!strings.Contains(w, fmt.Sprintf("%04o", uint32(mode))) ||
			!strings.Contains(w, fmt.Sprintf("owner uid %d", uid)) || strings.Contains(w, "STATEFILE-SENTINEL") {
			t.Errorf("%04o: %q %v", mode, w, ex)
		}
	}
	old := failoverStateOwner
	t.Cleanup(func() { failoverStateOwner = old })
	failoverStateOwner = func(fs.FileInfo) (uint32, bool) { return uint32(uid) + 1, true }
	w, ex := FailoverStateExposure(mk(0o600))
	if !ex || !strings.Contains(w, fmt.Sprintf("owner uid %d", uid+1)) ||
		strings.Contains(w, "current uid") || strings.Contains(w, fmt.Sprintf("uid %d)", uid)) ||
		strings.Contains(w, "STATEFILE-SENTINEL") {
		t.Errorf("foreign owner: %q %v", w, ex)
	}
	failoverStateOwner = old
	d := t.TempDir()
	target := mk(0o644)
	link := filepath.Join(d, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{"missing": filepath.Join(d, "nope"), "dir": d, "symlink": link} {
		if w, ex := FailoverStateExposure(p); ex || w != "" {
			t.Errorf("%s: %q %v", name, w, ex)
		}
	}
}
