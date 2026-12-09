package fleets

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func sessReg(domain string, pane, session *string, source string) Registration {
	r := mkReg(domain)
	r.HomePaneID = pane
	r.HomePaneSession = session
	r.Source = source
	return r
}

func sessOf(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func wantPair(t *testing.T, got *Registration, pane, session string) {
	t.Helper()
	if sessOf(got.HomePaneID) != pane || sessOf(got.HomePaneSession) != session {
		t.Fatalf("stored pane/session = %s/%s, want %s/%s",
			sessOf(got.HomePaneID), sessOf(got.HomePaneSession), pane, session)
	}
}

func scanOne(t *testing.T, dir string) Registration {
	t.Helper()
	regs, errs := Scan(dir)
	if len(errs) != 0 || len(regs) != 1 {
		t.Fatalf("Scan = %v, %v", regs, errs)
	}
	return regs[0]
}

func TestRegistrySessionRoundTripsAndOmitsWhenNil(t *testing.T) {
	dir := t.TempDir()
	if _, err := Register(dir, sessReg("alpha", strPtr("terminal_1"), strPtr("A"), SourceAttach)); err != nil {
		t.Fatal(err)
	}
	if raw := readRegFile(t, dir, "alpha"); !strings.Contains(raw, `"home_pane_session": "A"`) {
		t.Fatalf("file lacks session: %s", raw)
	}
	got := scanOne(t, dir)
	wantPair(t, &got, "terminal_1", "A")

	dir2 := t.TempDir()
	if _, err := Register(dir2, sessReg("alpha", strPtr("terminal_1"), nil, SourceAttach)); err != nil {
		t.Fatal(err)
	}
	if raw := readRegFile(t, dir2, "alpha"); strings.Contains(raw, "home_pane_session") {
		t.Fatalf("nil session was written: %s", raw)
	}
}

func TestRegistrySessionReadPath(t *testing.T) {
	base := func() map[string]any {
		return map[string]any{
			"domain": "alpha", "tab_base": "T", "home_pane_id": "p1", "source": "attach",
			"registered_at": "2026-08-08T00:00:00+00:00", "updated_at": "2026-08-08T00:00:00+00:00",
		}
	}
	cases := []struct {
		name  string
		set   bool
		value any
		ok    bool
	}{
		{"legacy", false, nil, true},
		{"null", true, nil, true},
		{"empty", true, "", false},
		{"number", true, 7, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			body := base()
			if c.set {
				body["home_pane_session"] = c.value
			}
			writeRawJSON(t, dir, "alpha.json", body)
			regs, anomalies := Scan(dir)
			if c.ok {
				if len(regs) != 1 || len(anomalies) != 0 || regs[0].HomePaneSession != nil {
					t.Fatalf("regs=%v anomalies=%v", regs, anomalies)
				}
			} else if len(regs) != 0 || len(anomalies) != 1 {
				t.Fatalf("regs=%v anomalies=%v", regs, anomalies)
			}
		})
	}
}

func TestRegistryRegisterRefusesEmptySessionAndDropsPanelessOne(t *testing.T) {
	dir := t.TempDir()
	_, err := Register(dir, sessReg("alpha", strPtr("p"), strPtr(""), SourceAttach))
	if !errors.Is(err, ErrInvalidRegistration) {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(RegistryDir(dir)); statErr == nil {
		if entries, _ := os.ReadDir(RegistryDir(dir)); len(entries) != 0 {
			t.Fatalf("files written: %v", entries)
		}
	}
	got, err := Register(dir, sessReg("alpha", nil, strPtr("A"), SourceAttach))
	if err != nil {
		t.Fatal(err)
	}
	wantPair(t, &got, "<nil>", "<nil>")
	back := scanOne(t, dir)
	wantPair(t, &back, "<nil>", "<nil>")
}

func TestRegistrySessionRegisterSelfAndStamps(t *testing.T) {
	seed := func(t *testing.T) string {
		dir := t.TempDir()
		if _, err := Register(dir, sessReg("alpha", strPtr("p1"), strPtr("A"), SourceAttach)); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	self := func(t *testing.T, source string, pane, session *string, wantPane, wantSession string) {
		dir := seed(t)
		got, _, err := RegisterSelf(dir, sessReg("alpha", pane, session, source))
		if err != nil {
			t.Fatal(err)
		}
		wantPair(t, got, wantPane, wantSession)
		back := scanOne(t, dir)
		wantPair(t, &back, wantPane, wantSession)
	}
	t.Run("attach with session", func(t *testing.T) { self(t, SourceAttach, strPtr("p2"), strPtr("B"), "p2", "B") })
	t.Run("attach without session", func(t *testing.T) { self(t, SourceAttach, strPtr("p2"), nil, "p2", "<nil>") })
	t.Run("loop with session", func(t *testing.T) { self(t, SourceLoop, strPtr("p2"), strPtr("B"), "p2", "B") })
	t.Run("serve paneless keeps", func(t *testing.T) { self(t, SourceServe, nil, nil, "p1", "A") })

	t.Run("ClearPane", func(t *testing.T) {
		dir := seed(t)
		got, err := ClearPane(dir, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		wantPair(t, &got, "<nil>", "<nil>")
	})
}

func TestRegistrySessionDroppedWithoutPaneOverExisting(t *testing.T) {
	dir := t.TempDir()
	if _, err := Register(dir, sessReg("alpha", strPtr("terminal_1"), strPtr("A"), SourceAttach)); err != nil {
		t.Fatal(err)
	}
	// Reachable via RegisterSelf: attach with nil pane + non-nil session.
	got, _, err := RegisterSelf(dir, sessReg("alpha", nil, strPtr("B"), SourceAttach))
	if err != nil || got == nil {
		t.Fatalf("RegisterSelf = %v, %v", got, err)
	}
	if got.HomePaneSession != nil {
		t.Fatalf("returned session = %s, want nil", sessOf(got.HomePaneSession))
	}
	stored := scanOne(t, dir)
	if stored.HomePaneID != nil || stored.HomePaneSession != nil {
		t.Fatalf("stored pane/session = %s/%s, want nil/nil", sessOf(stored.HomePaneID), sessOf(stored.HomePaneSession))
	}
	if raw := readRegFile(t, dir, "alpha"); strings.Contains(raw, "home_pane_session") {
		t.Fatalf("session written without pane: %s", raw)
	}

	// restamp with nil pane is unreachable via RegisterSelf (a paneless
	// non-attach returns existing untouched), so exercise it directly.
	dir2 := t.TempDir()
	if _, err := Register(dir2, sessReg("alpha", strPtr("terminal_1"), strPtr("A"), SourceLoop)); err != nil {
		t.Fatal(err)
	}
	r, err := restamp(dir2, "alpha", nil, strPtr("B"))
	if err != nil {
		t.Fatal(err)
	}
	if r.HomePaneSession != nil {
		t.Fatalf("restamp returned session %s, want nil", sessOf(r.HomePaneSession))
	}
	stored = scanOne(t, dir2)
	if stored.HomePaneID != nil || stored.HomePaneSession != nil {
		t.Fatalf("restamp stored %s/%s, want nil/nil", sessOf(stored.HomePaneID), sessOf(stored.HomePaneSession))
	}
}

func TestRegistrySessionRegisterSelfRefusesEmptySessionOverExisting(t *testing.T) {
	for _, source := range []string{SourceAttach, SourceLoop} {
		dir := t.TempDir()
		if _, err := Register(dir, sessReg("alpha", strPtr("terminal_1"), strPtr("A"), source)); err != nil {
			t.Fatal(err)
		}
		before := readRegFile(t, dir, "alpha")
		_, _, err := RegisterSelf(dir, sessReg("alpha", strPtr("terminal_2"), strPtr(""), source))
		if !errors.Is(err, ErrInvalidRegistration) {
			t.Fatalf("%s: err = %v, want ErrInvalidRegistration", source, err)
		}
		if after := readRegFile(t, dir, "alpha"); after != before {
			t.Fatalf("%s: file changed:\n%s\n->\n%s", source, before, after)
		}
	}
}
