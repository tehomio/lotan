package fleets

import (
	"errors"
	"math"
	"os"
	"strings"
	"testing"
)

func readFileString(t *testing.T, dir, domain string) string {
	t.Helper()
	path, err := RegistrationPath(dir, domain)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func mustScanOne(t *testing.T, dir string) Registration {
	t.Helper()
	regs, errs := Scan(dir)
	if len(errs) != 0 || len(regs) != 1 {
		t.Fatalf("Scan = %+v, %v; want one clean registration", regs, errs)
	}
	return regs[0]
}

func loopReg(domain string, pid *int) Registration {
	r := mkReg(domain)
	r.Source = SourceLoop
	r.HomePaneID = strPtr("pane-1")
	r.LoopPID = pid
	return r
}

func TestLoopPIDRoundTripAndBytePin(t *testing.T) {
	dir := t.TempDir()
	if _, err := Register(dir, loopReg("alpha", intPtr(4242))); err != nil {
		t.Fatal(err)
	}
	want := "{\n" +
		"  \"domain\": \"alpha\",\n" +
		"  \"home_pane_id\": \"pane-1\",\n" +
		"  \"loop_pid\": 4242,\n" +
		"  \"registered_at\": \"2026-08-08T00:00:00+00:00\",\n" +
		"  \"source\": \"loop\",\n" +
		"  \"tab_base\": \"Tab-alpha\",\n" +
		"  \"updated_at\": \"2026-08-08T00:00:00+00:00\"\n" +
		"}\n"
	if got := readFileString(t, dir, "alpha"); got != want {
		t.Errorf("bytes = %q, want %q", got, want)
	}
	if got := mustScanOne(t, dir); got.LoopPID == nil || *got.LoopPID != 4242 {
		t.Errorf("LoopPID = %v, want 4242", got.LoopPID)
	}

	dir2 := t.TempDir()
	if _, err := Register(dir2, loopReg("alpha", nil)); err != nil {
		t.Fatal(err)
	}
	if got := readFileString(t, dir2, "alpha"); strings.Contains(got, "loop_pid") {
		t.Errorf("record without LoopPID encodes loop_pid: %q", got)
	}
	if got := mustScanOne(t, dir2); got.LoopPID != nil {
		t.Errorf("LoopPID = %v, want nil", *got.LoopPID)
	}
}

func TestLoopPIDParseRefusals(t *testing.T) {
	for _, tc := range []struct{ name, val string }{
		{"zero", `0`}, {"negative", `-3`}, {"string", `"12"`}, {"float", `1.5`}, {"array", `[]`},
		{"above MaxInt32", `2147483648`}, {"uint32 max", `4294967295`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, dir, "alpha.json", `{"domain":"alpha","tab_base":"T","home_pane_id":null,"source":"loop",`+
				`"registered_at":"2026-08-08T00:00:00+00:00","updated_at":"2026-08-08T00:00:00+00:00","loop_pid":`+tc.val+`}`)
			regs, scanErrs := Scan(dir)
			if len(regs) != 0 || len(scanErrs) != 1 || !strings.Contains(scanErrs[0], "loop_pid") {
				t.Errorf("Scan = %+v, %v; want one error naming loop_pid", regs, scanErrs)
			}
			path, _ := RegistrationPath(dir, "alpha")
			if _, errString, _ := readExisting(path); !strings.Contains(errString, "loop_pid") {
				t.Errorf("readExisting errString = %q", errString)
			}
		})
	}
	dir := t.TempDir()
	writeRaw(t, dir, "alpha.json", `{"domain":"alpha","tab_base":"T","home_pane_id":null,"source":"loop",`+
		`"registered_at":"2026-08-08T00:00:00+00:00","updated_at":"2026-08-08T00:00:00+00:00","loop_pid":null}`)
	if got := mustScanOne(t, dir); got.LoopPID != nil {
		t.Errorf("null loop_pid read as %v", *got.LoopPID)
	}
}

func TestRegisterRefusesOutOfRangeLoopPID(t *testing.T) {
	for _, pid := range []int{0, -1, math.MaxInt32 + 1} {
		_, err := Register(t.TempDir(), loopReg("alpha", intPtr(pid)))
		if !errors.Is(err, ErrInvalidRegistration) || !strings.Contains(err.Error(), "loop_pid") {
			t.Errorf("pid %d: err = %v", pid, err)
		}
	}
}

func TestLoopPIDWritePathMatrix(t *testing.T) {
	const stored = 1
	seed := func(t *testing.T, source string, pid *int) string {
		dir := t.TempDir()
		r := loopReg("alpha", pid)
		r.Source = source
		if _, err := Register(dir, r); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	pidOf := func(t *testing.T, dir string) *int { return mustScanOne(t, dir).LoopPID }

	t.Run("loop self-registration replaces the stored pid", func(t *testing.T) {
		dir := seed(t, SourceLoop, intPtr(stored))
		_, es, err := RegisterSelf(dir, loopReg("alpha", intPtr(777)))
		if err != nil || es != "" {
			t.Fatal(err, es)
		}
		if p := pidOf(t, dir); p == nil || *p != 777 {
			t.Errorf("pid = %v, want 777", p)
		}
	})
	t.Run("loop self-registration without a pid clears", func(t *testing.T) {
		dir := seed(t, SourceLoop, intPtr(stored))
		if _, _, err := RegisterSelf(dir, loopReg("alpha", nil)); err != nil {
			t.Fatal(err)
		}
		if p := pidOf(t, dir); p != nil {
			t.Errorf("pid = %v, want nil", *p)
		}
	})
	t.Run("ClearPane preserves", func(t *testing.T) {
		dir := seed(t, SourceLoop, intPtr(stored))
		if _, err := ClearPane(dir, "alpha"); err != nil {
			t.Fatal(err)
		}
		if p := pidOf(t, dir); p == nil || *p != stored {
			t.Errorf("pid = %v, want %d", p, stored)
		}
	})
	t.Run("attach clears", func(t *testing.T) {
		dir := seed(t, SourceLoop, intPtr(stored))
		if _, err := restampAttach(dir, "alpha", strPtr("pane-2"), nil, nil); err != nil {
			t.Fatal(err)
		}
		if p := pidOf(t, dir); p != nil {
			t.Errorf("pid = %v, want nil", *p)
		}
		dir = seed(t, SourceLoop, intPtr(stored))
		a := loopReg("alpha", intPtr(5))
		a.Source = SourceAttach
		if _, _, err := RegisterSelf(dir, a); err != nil {
			t.Fatal(err)
		}
		if p := pidOf(t, dir); p != nil {
			t.Errorf("RegisterSelf attach: pid = %v, want nil", *p)
		}
	})
	t.Run("serve over a pid clears and bumps updated_at", func(t *testing.T) {
		dir := seed(t, SourceLoop, intPtr(stored))
		s := mkReg("alpha")
		s.Source = SourceServe
		s.LoopPID = intPtr(9)
		if _, _, err := RegisterSelf(dir, s); err != nil {
			t.Fatal(err)
		}
		got := mustScanOne(t, dir)
		if got.LoopPID != nil || got.UpdatedAt == "2026-08-08T00:00:00+00:00" || got.HomePaneID == nil {
			t.Errorf("got %+v", got)
		}
	})
	for _, src := range []string{SourceServe, SourceConfig} {
		t.Run(src+" bringing a pane over a pid clears it", func(t *testing.T) {
			dir := seed(t, SourceLoop, intPtr(stored))
			r := mkReg("alpha")
			r.Source = src
			r.HomePaneID = strPtr("pane-2")
			r.LoopPID = intPtr(9)
			ret, _, err := RegisterSelf(dir, r)
			if err != nil {
				t.Fatal(err)
			}
			got := mustScanOne(t, dir)
			if got.LoopPID != nil || got.HomePaneID == nil || *got.HomePaneID != "pane-2" {
				t.Errorf("scanned %+v", got)
			}
			if ret == nil || ret.LoopPID != nil {
				t.Errorf("returned %+v", ret)
			}
		})
	}
	t.Run("serve over a record without a pid writes nothing", func(t *testing.T) {
		dir := seed(t, SourceLoop, nil)
		before := readFileString(t, dir, "alpha")
		s := mkReg("alpha")
		s.Source = SourceServe
		if _, _, err := RegisterSelf(dir, s); err != nil {
			t.Fatal(err)
		}
		if after := readFileString(t, dir, "alpha"); after != before {
			t.Errorf("file changed: %q -> %q", before, after)
		}
	})
}

func TestRegisterAcceptsMaxInt32LoopPID(t *testing.T) {
	dir := t.TempDir()
	if _, err := Register(dir, loopReg("alpha", intPtr(math.MaxInt32))); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if got := mustScanOne(t, dir).LoopPID; got == nil || *got != math.MaxInt32 {
		t.Errorf("LoopPID = %v, want %d", got, math.MaxInt32)
	}
}

func TestReadRegistrationReturnsTheStoredRecordOrNil(t *testing.T) {
	dir := t.TempDir()
	if got, err := ReadRegistration(dir, "alpha"); err != nil || got != nil {
		t.Fatalf("missing: got %v, %v; want nil, nil", got, err)
	}
	if _, err := Register(dir, loopReg("alpha", intPtr(7))); err != nil {
		t.Fatal(err)
	}
	got, err := ReadRegistration(dir, "alpha")
	if err != nil || got == nil || got.LoopPID == nil || *got.LoopPID != 7 {
		t.Fatalf("stored: got %+v, %v; want loop_pid 7", got, err)
	}
	writeRaw(t, dir, "alpha.json", `{not json`)
	if got, err := ReadRegistration(dir, "alpha"); err != nil || got != nil {
		t.Errorf("unreadable: got %v, %v; want nil, nil", got, err)
	}
	if _, err := ReadRegistration(dir, "a/b"); !errors.Is(err, ErrInvalidDomain) {
		t.Errorf("invalid domain: err = %v, want ErrInvalidDomain", err)
	}
}
