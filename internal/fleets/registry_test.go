package fleets

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

// mkReg is a Registration with sensible
// defaults, so each test only states the fields it actually cares about.
func mkReg(domain string) Registration {
	return Registration{
		Domain:       domain,
		TabBase:      "Tab-" + domain,
		HomePaneID:   nil,
		Source:       SourceConfig,
		RegisteredAt: "2026-08-08T00:00:00+00:00",
		UpdatedAt:    "2026-08-08T00:00:00+00:00",
	}
}

func strPtr(s string) *string { return &s }

func intPtr(n int) *int { return &n }

// regEqual compares two Registrations BY VALUE, including HomePaneID —
// Registration's `!=` compares HomePaneID as a pointer, and Register/Scan
// each allocate their own *string, so two logically-identical Registrations
// coming from two different calls almost always have different HomePaneID
// pointer values even when they name the same pane id.
func regEqual(a, b Registration) bool {
	if a.Domain != b.Domain || a.TabBase != b.TabBase || a.Source != b.Source ||
		a.RegisteredAt != b.RegisteredAt || a.UpdatedAt != b.UpdatedAt {
		return false
	}
	if (a.HomePaneID == nil) != (b.HomePaneID == nil) {
		return false
	}
	if (a.MaxPriority == nil) != (b.MaxPriority == nil) {
		return false
	}
	if a.MaxPriority != nil && *a.MaxPriority != *b.MaxPriority {
		return false
	}
	return a.HomePaneID == nil || *a.HomePaneID == *b.HomePaneID
}

// --- round trip ----------------------------------------------------------

// TestRegistryRegisterWritesTheDocumentedOnDiskShape guards against a
// symmetric bug: a key renamed identically in both ToJSONDict and
// parseRegistration would still pass the round-trip test above, since both
// directions go through the same pair of functions. This compares against
// the LITERAL expected bytes (not a parsed map), so the wire format itself
// is pinned in-repo -- 2-space indent, keys sorted (code-point/byte order),
// no HTML escaping, exactly one trailing newline.
//
// A parsed-map comparison (what an earlier version of this test did)
// cannot catch a mutant that drops SetIndent/SetEscapeHTML from
// encodeRegistration: indent=4, unsorted keys, or a missing trailing
// newline all parse back to the identical map REGARDLESS of what the
// fixture's field values are, so the literal-bytes comparison above
// already catches those on any payload.
//
// HTML escaping is the ONE thing a literal comparison can miss too, if the
// fixture never contains a character Go's default encoder would escape: an
// all-alphanumeric payload (the fixture this test shipped with originally)
// round-trips byte-identically whether or not SetEscapeHTML(false) is present,
// because there is nothing in it for HTML escaping to change. TabBase below is
// "A&B <tab>" for exactly that reason -- it contains '&', '<', and '>', the
// three characters Go's encoding/json escapes to &/</> by default -- so
// deleting SetEscapeHTML(false) changes THIS fixture's bytes and this test
// catches it.
func TestRegistryRegisterWritesTheDocumentedOnDiskShape(t *testing.T) {
	dir := t.TempDir()
	reg := mkReg("alpha")
	reg.TabBase = "A&B <tab>"
	reg.HomePaneID = strPtr("pane-1")

	if _, err := Register(dir, reg); err != nil {
		t.Fatalf("Register: %v", err)
	}

	path, err := RegistrationPath(dir, "alpha")
	if err != nil {
		t.Fatalf("RegistrationPath: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	// Keys in code-point/byte order: domain,
	// home_pane_id, registered_at, source, tab_base, updated_at.
	want := "{\n" +
		"  \"domain\": \"alpha\",\n" +
		"  \"home_pane_id\": \"pane-1\",\n" +
		"  \"registered_at\": \"2026-08-08T00:00:00+00:00\",\n" +
		"  \"source\": \"config\",\n" +
		"  \"tab_base\": \"A&B <tab>\",\n" +
		"  \"updated_at\": \"2026-08-08T00:00:00+00:00\"\n" +
		"}\n"
	if string(raw) != want {
		t.Errorf("on-disk bytes = %q, want %q", raw, want)
	}

	// st_mode: os.CreateTemp creates the temp file 0o600 and the
	// atomic write never chmods after the rename, so the FINAL
	// registration file (not just the temp file) is 0600 —
	// os.Rename preserves the mode of the file being renamed. A mutant
	// that writes the target through any path defaulting to a wider mode
	// (e.g. os.WriteFile's own default of 0o666 masked by umask, commonly
	// 0o644) passes every other assertion in this test, since the
	// byte-compare only ever compares CONTENT, never permissions.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("registration file mode = %o, want 0600", perm)
	}

	// Belt-and-suspenders: the parsed value must ALSO be right, independent
	// of the exact byte shape above.
	var onDisk map[string]any
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	wantParsed := map[string]any{
		"domain":        "alpha",
		"tab_base":      "A&B <tab>",
		"home_pane_id":  "pane-1",
		"source":        "config",
		"registered_at": "2026-08-08T00:00:00+00:00",
		"updated_at":    "2026-08-08T00:00:00+00:00",
	}
	if len(onDisk) != len(wantParsed) {
		t.Fatalf("on-disk shape has %d keys, want %d: %v", len(onDisk), len(wantParsed), onDisk)
	}
	for k, v := range wantParsed {
		if onDisk[k] != v {
			t.Errorf("on-disk[%q] = %v, want %v", k, onDisk[k], v)
		}
	}
}

func TestRegistryScanOfAMissingDirectoryIsEmptyNotAnError(t *testing.T) {
	regs, scanErrors := Scan(filepath.Join(t.TempDir(), "nope"))
	if len(regs) != 0 || len(scanErrors) != 0 {
		t.Errorf("Scan(missing) = (%v, %v), want (nil, nil)", regs, scanErrors)
	}
}

func TestRegistryScanSortsByDomain(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"zulu", "alpha", "mike"} {
		if _, err := Register(dir, mkReg(d)); err != nil {
			t.Fatalf("Register(%q): %v", d, err)
		}
	}

	regs, scanErrors := Scan(dir)
	if len(scanErrors) != 0 {
		t.Fatalf("Scan errors = %v", scanErrors)
	}
	var got []string
	for _, r := range regs {
		got = append(got, r.Domain)
	}
	want := []string{"alpha", "mike", "zulu"}
	if !equalStrings(got, want) {
		t.Errorf("domains = %v, want %v", got, want)
	}
}

// --- lowercasing -----------------------------------------------------------

func TestRegistryRegisterLowercasesTheDomainOnWrite(t *testing.T) {
	dir := t.TempDir()
	reg, err := Register(dir, mkReg("Alpha"))
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if reg.Domain != "alpha" {
		t.Errorf("Domain = %q, want alpha", reg.Domain)
	}
	path, _ := RegistrationPath(dir, "alpha")
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected registration file at %s: %v", path, err)
	}
	matches, _ := filepath.Glob(filepath.Join(RegistryDir(dir), "*.json"))
	if len(matches) != 1 || filepath.Base(matches[0]) != "alpha.json" {
		t.Errorf("registry dir contents = %v, want exactly [alpha.json]", matches)
	}
}

func TestRegistryScanLowercasesDomainsItReadsBack(t *testing.T) {
	dir := t.TempDir()
	// Written directly (bypassing Register) to prove Scan itself normalizes,
	// not just the write path.
	path := RegistryDir(dir) + "/alpha.json"
	if err := os.MkdirAll(RegistryDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	body := mkReg("alpha").ToJSONDict()
	body["domain"] = "Alpha"
	raw, _ := json.Marshal(body)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	regs, scanErrors := Scan(dir)
	if len(scanErrors) != 0 {
		t.Fatalf("Scan errors = %v, want none", scanErrors)
	}
	if len(regs) != 1 || regs[0].Domain != "alpha" {
		t.Errorf("Scan = %+v, want domain alpha", regs)
	}
}

// --- path traversal: a domain can never escape the registry dir ------------

var traversalDomains = []string{
	"../../etc/passwd",
	"..",
	"a/b",
	"/etc/passwd",
	"foo/../bar",
	`a\b`,
	`..\..\windows`,
	"\x00",
	"  ",
	"",
}

func TestRegistryRegisterRejectsAPathTraversalDomainBeforeWritingAnything(t *testing.T) {
	for _, domain := range traversalDomains {
		t.Run(domain, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := Register(dir, mkReg(domain)); !errors.Is(err, ErrInvalidDomain) {
				t.Errorf("Register(%q): err = %v, want ErrInvalidDomain", domain, err)
			}
			if _, err := os.Stat(RegistryDir(dir)); !os.IsNotExist(err) {
				t.Errorf("registry dir exists after a rejected Register(%q)", domain)
			}
		})
	}
}

func TestRegistryClearPaneRejectsAPathTraversalDomain(t *testing.T) {
	dir := t.TempDir()
	_, err := ClearPane(dir, "../../etc/passwd")
	if !errors.Is(err, ErrInvalidDomain) {
		t.Errorf("err = %v, want ErrInvalidDomain", err)
	}
}

// TestRegistrationPathConfinesEveryAcceptedDomainUnderTheRegistryDir pins the
// structural guarantee directly, rather than only by enumerating bad inputs:
// for every domain RegistrationPath accepts, the resulting path's directory
// is exactly RegistryDir(stateDir).
func TestRegistrationPathConfinesEveryAcceptedDomainUnderTheRegistryDir(t *testing.T) {
	dir := t.TempDir()
	registry := RegistryDir(dir)
	for _, domain := range []string{"alpha", "Zulu", "  mike  ", "a-b_c.123", "beta2"} {
		path, err := RegistrationPath(dir, domain)
		if err != nil {
			t.Fatalf("RegistrationPath(%q): %v", domain, err)
		}
		if filepath.Dir(path) != registry {
			t.Errorf("RegistrationPath(%q) = %q, parent %q, want %q", domain, path, filepath.Dir(path), registry)
		}
	}
}

// --- write-path validation: anything written can be read back --------------
//
// A wrong-typed registered_at/updated_at/home_pane_id/source reaching
// Register is UNREPRESENTABLE in Go:
// Registration.RegisteredAt/UpdatedAt/Source are typed string,
// Registration.HomePaneID is typed *string, so Go's compiler refuses the
// program before Register ever runs. The read-path
// equivalents (a stored JSON field of the wrong type) ARE representable —
// see the "torn / mismatched files" section below, which covers exactly
// those via Scan.

func TestRegistryRegisterRejectsAnEmptyTabBaseBeforeWritingAnything(t *testing.T) {
	dir := t.TempDir()
	reg := mkReg("alpha")
	reg.TabBase = ""
	if _, err := Register(dir, reg); !errors.Is(err, ErrInvalidRegistration) {
		t.Errorf("err = %v, want ErrInvalidRegistration", err)
	}
	if _, err := os.Stat(RegistryDir(dir)); !os.IsNotExist(err) {
		t.Errorf("registry dir exists after a rejected Register")
	}
}

func TestRegistryRegisterRejectsAnInvalidSourceBeforeWritingAnything(t *testing.T) {
	dir := t.TempDir()
	reg := mkReg("alpha")
	reg.Source = "bogus"
	if _, err := Register(dir, reg); !errors.Is(err, ErrInvalidRegistration) {
		t.Errorf("err = %v, want ErrInvalidRegistration", err)
	}
	if _, err := os.Stat(RegistryDir(dir)); !os.IsNotExist(err) {
		t.Errorf("registry dir exists after a rejected Register")
	}
}

func TestRegistryRegisterRejectsAnEmptyTimestampBeforeWritingAnything(t *testing.T) {
	for _, field := range []string{"registered_at", "updated_at"} {
		t.Run(field, func(t *testing.T) {
			dir := t.TempDir()
			reg := mkReg("alpha")
			if field == "registered_at" {
				reg.RegisteredAt = ""
			} else {
				reg.UpdatedAt = ""
			}
			if _, err := Register(dir, reg); !errors.Is(err, ErrInvalidRegistration) {
				t.Errorf("err = %v, want ErrInvalidRegistration", err)
			}
			if _, err := os.Stat(RegistryDir(dir)); !os.IsNotExist(err) {
				t.Errorf("registry dir exists after a rejected Register")
			}
		})
	}
}

// TestRegistryAnythingRegisterAcceptsScanCanReadBack is a smaller-matrix
// property-style pin of the invariant: for every combination this
// module is willing to write, Scan must read the exact same record back.
func TestRegistryAnythingRegisterAcceptsScanCanReadBack(t *testing.T) {
	cases := []Registration{
		mkReg("alpha"),
		{
			Domain: "beta", TabBase: "Beta", HomePaneID: strPtr("pane-1"),
			Source: SourceAttach, RegisteredAt: "2020-01-01T00:00:00+00:00",
			UpdatedAt: "2020-01-02T03:04:05+00:00",
		},
		{
			Domain: strings.Repeat("a", MaxDomainLength), TabBase: "🚀-fleet",
			HomePaneID: nil, Source: SourceLoop,
			RegisteredAt: "2026-08-08T00:00:00.123456+00:00",
			UpdatedAt:    "2026-08-08T00:00:00.123456+00:00",
		},
		{
			Domain: "p", TabBase: "p", HomePaneID: strPtr("p"),
			Source: SourceServe, RegisteredAt: "x", UpdatedAt: "y",
		},
	}

	for _, reg := range cases {
		t.Run(reg.Domain[:min(8, len(reg.Domain))], func(t *testing.T) {
			dir := t.TempDir()
			if _, err := Register(dir, reg); err != nil {
				t.Fatalf("Register: %v", err)
			}
			regs, scanErrors := Scan(dir)
			if len(scanErrors) != 0 {
				t.Fatalf("Scan errors = %v", scanErrors)
			}
			if len(regs) != 1 || !regEqual(regs[0], reg) {
				t.Errorf("Scan = %+v, want [%+v]", regs, reg)
			}
		})
	}
}

// --- torn / mismatched files are skipped, not fatal -------------------------

func writeRaw(t *testing.T, dir, name, contents string) string {
	t.Helper()
	regDir := RegistryDir(dir)
	if err := os.MkdirAll(regDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := regDir + "/" + name
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeRawJSON(t *testing.T, dir, name string, body map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return writeRaw(t, dir, name, string(raw))
}

func TestRegistryScanSkipsInvalidJSONAndReportsIt(t *testing.T) {
	dir := t.TempDir()
	writeRaw(t, dir, "alpha.json", `{"domain": "alpha", "tab_ba`) // torn

	regs, scanErrors := Scan(dir)
	if len(regs) != 0 {
		t.Errorf("regs = %v, want none", regs)
	}
	if len(scanErrors) != 1 || !strings.Contains(scanErrors[0], "alpha.json") {
		t.Errorf("scanErrors = %v, want one entry naming alpha.json", scanErrors)
	}
}

func TestRegistryScanSkipsAFileMissingRequiredFieldsAndReportsIt(t *testing.T) {
	dir := t.TempDir()
	writeRawJSON(t, dir, "alpha.json", map[string]any{"domain": "alpha"})

	regs, scanErrors := Scan(dir)
	if len(regs) != 0 || len(scanErrors) != 1 {
		t.Errorf("Scan = (%v, %v), want (nil, one error)", regs, scanErrors)
	}
}

func TestRegistryScanSkipsAFileWithAnInvalidSourceAndReportsIt(t *testing.T) {
	dir := t.TempDir()
	body := mkReg("alpha").ToJSONDict()
	body["source"] = "bogus"
	writeRawJSON(t, dir, "alpha.json", body)

	regs, scanErrors := Scan(dir)
	if len(regs) != 0 || len(scanErrors) != 1 {
		t.Errorf("Scan = (%v, %v), want (nil, one error)", regs, scanErrors)
	}
}

func TestRegistryScanSkipsAFileWithAnInvalidHomePaneIDAndReportsIt(t *testing.T) {
	dir := t.TempDir()
	body := mkReg("alpha").ToJSONDict()
	body["home_pane_id"] = 123
	writeRawJSON(t, dir, "alpha.json", body)

	regs, scanErrors := Scan(dir)
	if len(regs) != 0 || len(scanErrors) != 1 {
		t.Errorf("Scan = (%v, %v), want (nil, one error)", regs, scanErrors)
	}
}

func TestRegistryScanSkipsValidJSONThatIsNotAnObjectAndReportsIt(t *testing.T) {
	for name, contents := range map[string]string{"array": "[]", "number": "42", "string": `"just a string"`} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, dir, "alpha.json", contents)

			regs, scanErrors := Scan(dir)
			if len(regs) != 0 || len(scanErrors) != 1 || !strings.Contains(scanErrors[0], "alpha.json") {
				t.Errorf("Scan = (%v, %v), want (nil, one error naming alpha.json)", regs, scanErrors)
			}
		})
	}
}

func TestRegistryScanSkipsAFileWhoseDomainFieldIsAPathTraversalAttempt(t *testing.T) {
	dir := t.TempDir()
	body := mkReg("alpha").ToJSONDict()
	body["domain"] = "../../etc/passwd"
	writeRawJSON(t, dir, "alpha.json", body)

	regs, scanErrors := Scan(dir)
	if len(regs) != 0 || len(scanErrors) != 1 {
		t.Errorf("Scan = (%v, %v), want (nil, one error)", regs, scanErrors)
	}
}

func TestRegistryHomePaneIDAbsentFromJSONParsesTheSameAsExplicitNull(t *testing.T) {
	dir := t.TempDir()
	body := mkReg("alpha").ToJSONDict()
	delete(body, "home_pane_id")
	writeRawJSON(t, dir, "alpha.json", body)

	regs, scanErrors := Scan(dir)
	if len(scanErrors) != 0 {
		t.Fatalf("scanErrors = %v, want none", scanErrors)
	}
	if len(regs) != 1 || regs[0].HomePaneID != nil {
		t.Errorf("regs = %+v, want one with HomePaneID nil", regs)
	}
}

func TestRegistryScanSkipsAFileWhoseDomainDisagreesWithItsFilename(t *testing.T) {
	dir := t.TempDir()
	writeRawJSON(t, dir, "alpha.json", mkReg("beta").ToJSONDict())

	regs, scanErrors := Scan(dir)
	if len(regs) != 0 {
		t.Errorf("regs = %v, want none", regs)
	}
	if len(scanErrors) != 1 {
		t.Fatalf("scanErrors = %v, want exactly one", scanErrors)
	}
	if !strings.Contains(scanErrors[0], "alpha.json") || !strings.Contains(scanErrors[0], "beta") {
		t.Errorf("scanErrors[0] = %q, want it to name alpha.json and beta", scanErrors[0])
	}
}

func TestRegistryOneBadFileDoesNotCostTheOthers(t *testing.T) {
	dir := t.TempDir()
	if _, err := Register(dir, mkReg("alpha")); err != nil {
		t.Fatal(err)
	}
	if _, err := Register(dir, mkReg("zulu")); err != nil {
		t.Fatal(err)
	}
	writeRaw(t, dir, "broken.json", "not json")

	regs, scanErrors := Scan(dir)
	var domains []string
	for _, r := range regs {
		domains = append(domains, r.Domain)
	}
	if !equalStrings(domains, []string{"alpha", "zulu"}) {
		t.Errorf("domains = %v, want [alpha zulu]", domains)
	}
	if len(scanErrors) != 1 {
		t.Errorf("scanErrors = %v, want exactly one", scanErrors)
	}
}

// --- ClearPane --------------------------------------------------

func TestRegistryClearPaneUnsetsHomePaneID(t *testing.T) {
	dir := t.TempDir()
	reg := mkReg("alpha")
	reg.HomePaneID = strPtr("pane-42")
	if _, err := Register(dir, reg); err != nil {
		t.Fatal(err)
	}
	got, err := ClearPane(dir, "alpha")
	if err != nil {
		t.Fatalf("ClearPane: %v", err)
	}
	if got.HomePaneID != nil {
		t.Errorf("HomePaneID = %v, want nil", got.HomePaneID)
	}
}

func TestRegistryClearPaneOnlyTouchesHomePaneIDAndUpdatedAt(t *testing.T) {
	dir := t.TempDir()
	reg := mkReg("alpha")
	reg.HomePaneID = strPtr("pane-1")
	reg.TabBase = "KeepMe"
	reg.Source = SourceLoop
	reg.RegisteredAt = "2020-01-01T00:00:00+00:00"
	if _, err := Register(dir, reg); err != nil {
		t.Fatal(err)
	}
	got, err := ClearPane(dir, "alpha")
	if err != nil {
		t.Fatalf("ClearPane: %v", err)
	}
	if got.TabBase != "KeepMe" || got.Source != SourceLoop || got.RegisteredAt != "2020-01-01T00:00:00+00:00" {
		t.Errorf("got = %+v, expected TabBase/Source/RegisteredAt preserved", got)
	}
}

func TestRegistryClearPaneOnAnUnregisteredDomainErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := ClearPane(dir, "ghost"); !errors.Is(err, ErrUnregisteredFleet) {
		t.Errorf("err = %v, want ErrUnregisteredFleet", err)
	}
	if !errors.Is(func() error { _, err := ClearPane(dir, "ghost"); return err }(), errs.ErrScheduler) {
		t.Errorf("ClearPane error does not also match errs.ErrScheduler")
	}
}

// --- RegisterSelf: the non-clobber rule, for one invocation's own fleet ----

func TestRegistryRegisterSelfCreatesAFleetNobodyHasRegistered(t *testing.T) {
	dir := t.TempDir()
	reg := mkReg("alpha")
	reg.HomePaneID = strPtr("pane-1")
	stored, errString, err := RegisterSelf(dir, reg)
	if err != nil || errString != "" {
		t.Fatalf("RegisterSelf: stored=%v errString=%q err=%v", stored, errString, err)
	}
	if stored == nil || !regEqual(*stored, reg) {
		t.Errorf("stored = %+v, want %+v", stored, reg)
	}
	path, _ := RegistrationPath(dir, "alpha")
	if _, err := os.Stat(path); err != nil {
		t.Errorf("expected %s to exist: %v", path, err)
	}
}

func TestRegistryRegisterSelfRestampsThePaneOfAFleetThatAlreadyExists(t *testing.T) {
	dir := t.TempDir()
	existing := mkReg("alpha")
	existing.HomePaneID = strPtr("pane-1")
	existing.Source = SourceConfig
	if _, err := Register(dir, existing); err != nil {
		t.Fatal(err)
	}

	incoming := mkReg("alpha")
	incoming.HomePaneID = strPtr("pane-2")
	incoming.Source = SourceAttach
	stored, errString, err := RegisterSelf(dir, incoming)
	if err != nil || errString != "" {
		t.Fatalf("RegisterSelf: errString=%q err=%v", errString, err)
	}
	if stored.HomePaneID == nil || *stored.HomePaneID != "pane-2" {
		t.Errorf("HomePaneID = %v, want pane-2", stored.HomePaneID)
	}
	// Only the pane moved: an attach does not rewrite who declared the fleet.
	if stored.Source != SourceConfig {
		t.Errorf("Source = %q, want %q (unchanged)", stored.Source, SourceConfig)
	}
}

func TestRegistryAPanelessRegisterSelfNeverDetachesTheTabAlreadyWatching(t *testing.T) {
	dir := t.TempDir()
	existing := mkReg("alpha")
	existing.HomePaneID = strPtr("pane-1")
	if _, err := Register(dir, existing); err != nil {
		t.Fatal(err)
	}
	path, _ := RegistrationPath(dir, "alpha")
	before, _ := os.ReadFile(path)

	incoming := mkReg("alpha")
	incoming.HomePaneID = nil
	incoming.Source = SourceServe
	stored, errString, err := RegisterSelf(dir, incoming)
	if err != nil || errString != "" {
		t.Fatalf("RegisterSelf: errString=%q err=%v", errString, err)
	}
	if stored.HomePaneID == nil || *stored.HomePaneID != "pane-1" {
		t.Errorf("HomePaneID = %v, want pane-1 (untouched)", stored.HomePaneID)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Errorf("file changed on a paneless RegisterSelf:\nbefore: %s\nafter:  %s", before, after)
	}
}

func TestRegistryRegisterSelfRefusesAFileItCannotReadAndWritesNothing(t *testing.T) {
	dir := t.TempDir()
	torn := `{"domain": "alpha", "tab_ba`
	path := writeRaw(t, dir, "alpha.json", torn)

	incoming := mkReg("alpha")
	incoming.HomePaneID = strPtr("pane-1")
	stored, errString, err := RegisterSelf(dir, incoming)
	if err != nil {
		t.Fatalf("RegisterSelf err = %v, want nil", err)
	}
	if stored != nil {
		t.Errorf("stored = %v, want nil", stored)
	}
	if !strings.HasPrefix(errString, "alpha.json:") {
		t.Errorf("errString = %q, want it to start with alpha.json:", errString)
	}
	got, _ := os.ReadFile(path)
	if string(got) != torn {
		t.Errorf("file changed: got %q, want %q", got, torn)
	}
}

func TestRegistryRegisterSelfRefusesARecordWhoseDomainDisagreesWithItsFilename(t *testing.T) {
	dir := t.TempDir()
	path := writeRawJSON(t, dir, "alpha.json", mkReg("rust").ToJSONDict())
	before, _ := os.ReadFile(path)

	incoming := mkReg("alpha")
	incoming.HomePaneID = strPtr("pane-1")
	stored, errString, err := RegisterSelf(dir, incoming)
	if err != nil {
		t.Fatalf("RegisterSelf err = %v, want nil", err)
	}
	if stored != nil {
		t.Errorf("stored = %v, want nil", stored)
	}
	if !strings.Contains(errString, "disagrees with filename") {
		t.Errorf("errString = %q, want it to mention the mismatch", errString)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Errorf("file changed on a refused RegisterSelf")
	}
}

func TestRegistryRegisterSelfRefusesADomainThatCouldNotBeAFilename(t *testing.T) {
	dir := t.TempDir()
	_, _, err := RegisterSelf(dir, mkReg("../escape"))
	if !errors.Is(err, ErrInvalidDomain) {
		t.Errorf("err = %v, want ErrInvalidDomain", err)
	}
	if _, statErr := os.Stat(RegistryDir(dir)); !os.IsNotExist(statErr) {
		t.Errorf("registry dir exists after a rejected RegisterSelf")
	}
}

// --- atomicity ---------------------------------------------------------
//
// EARLIER VERSIONS OF THIS COMMENT CLAIMED THE TESTS BELOW "PROVE THIS FILE
// NEVER HANDS OS.RENAME A TARGET IT STARTED WRITING TO DIRECTLY" — THAT WAS
// FALSE AS WRITTEN, and a verifier caught it: every test in this section
// BEFORE TestRegistryTargetPathIsASymlinkIsReplacedNotFollowed only asserts
// an OBSERVABLE OUTCOME — target unchanged or absent, no *.tmp debris — and
// a non-atomic writer (a bare os.WriteFile(path, body, 0o600), with
// tmp+rename deleted outright) satisfies every one of those assertions
// too: it still leaves no target when it fails outright, and it never
// creates a temp file to begin with, so "no leftover .tmp" is vacuously
// true for it. None of those tests, alone or together, tell a real
// tmp+rename writer apart from one that writes straight to path — they
// prove this file cleans up correctly, not that it is atomic.
//
// TestRegistryTargetPathIsASymlinkIsReplacedNotFollowed is what actually
// discriminates: it is the one property a straight-to-path writer gets
// STRUCTURALLY wrong rather than merely failing to prove right.
// os.Rename/rename(2) operates on the DIRECTORY ENTRY at its destination
// and never dereferences a symlink sitting there — the atomic swap REPLACES
// the symlink itself with a regular file — where any writer that opens
// path directly (os.WriteFile, os.OpenFile without O_EXCL) follows the
// symlink and writes through it to whatever the symlink names. An
// attacker-controlled tab_base cannot forge this (tab_base never reaches a
// path), but ANYTHING that can place a symlink inside `.scheduler/fleets/`
// (a stale NFS mount remnant, a prior crash leaving a symlink, or simply an
// operator's mistake) turns a straight-to-path writer into a
// confused-deputy that clobbers whatever file the link happens to point at
// — outside the registry entirely if the link is absolute. This is a
// property of rename(2) itself, not a Go-only nicety: os.Rename is a
// non-dereferencing rename(2) syscall.
//
// The remaining tests below still earn their place — a temp-file-left-
// behind bug and a target-corrupted-by-a-half-write bug are real, distinct
// defects the symlink test does not exercise, and they cannot prove
// atomicity against an actual process kill or power loss either (that
// guarantee is os.Rename being one syscall on a POSIX filesystem, outside
// what a unit test can exercise) — but between the symlink test above and
// the encode/rename failure tests below, this section as a whole now
// covers both "does the mechanism behave atomically" and "does a genuine
// failure clean up after itself."
//
// KNOWN LIMITS OF WHAT THIS SECTION CAN PROVE, STATED RATHER THAN IMPLIED —
// there are two more gaps and the fix here is to say so, not to chase
// either with a fragile test (fleet memory
// comment-enumerations-rot-weaken-dont-refine: weaken the claim instead of
// papering over it):
//
//   - fsync IS NOT, AND CANNOT BE, PROVEN BY THIS SUITE. There is no
//     portable, non-flaky way from a Go unit test to observe that
//     writeTempAndCommit's f.Sync() call actually reached the disk (as
//     opposed to being a no-op the kernel silently accepted, or being
//     skipped by a mutant that deletes the call — a deleted f.Sync() still
//     passes every test in this file, because every test here reads back
//     through the SAME process's page cache, which a missing fsync does
//     not affect). fsync's presence was verified ONCE, by inspection and
//     by strace showing the fsync(2) syscall immediately before renameat(2)
//     — not by anything in this repo that runs on every `go test`. Treat
//     that as an external fact recorded here, not a suite-enforced
//     invariant.
//   - THE SYMLINK TEST BELOW HAS ITS OWN BLIND SPOT: a mutant that calls
//     os.Remove(path) immediately before the rename (rather than replacing
//     path directly) unlinks the SYMLINK, not the victim, so
//     TestRegistryTargetPathIsASymlinkIsReplacedNotFollowed still passes
//     against it — the victim is untouched and the symlink is gone, which
//     is what that test checks for. What such a mutant actually breaks is
//     atomicity itself: a real gap of a few milliseconds with NO
//     registration file on disk at all, where the real tmp+rename code has
//     no such gap (the old file, or the symlink, stays in place until the
//     single rename syscall swaps it for the new one). Proving THAT
//     deterministically needs a concurrency window — a goroutine polling
//     for "file absent" during a raced write — which is exactly the shape
//     of test that flakes under load ([[agent-load-probe-orphans-busy-
//     loops]], [[pytest-subprocess-suites-flaky-under-load]]). Recorded as
//     a known limit of this discriminator rather than built, on purpose.
//
// This file is white-box (package fleets), so
// the unexported atomicWrite is directly callable — no injectable seam is
// needed to reach either failure point.
// TestRegistryAtomicWriteLeavesNoTargetOrTempFileWhenEncodingFails forces
// an encode failure (the payload cannot be encoded — math.NaN() has no JSON
// representation), and
// TestRegistryAtomicWriteLeavesThePreviousTargetUntouchedWhenRenameFails
// forces a rename failure (the
// rename itself fails), by pre-creating a directory at the target path so
// encode/write/fsync/close all succeed and only the rename fails.

// TestRegistryTargetPathIsASymlinkIsReplacedNotFollowed is the
// discriminator described in the section header above: it puts a symlink
// at the registration path, pointing OUTSIDE the registry directory
// entirely, then registers that domain and asserts (1) the file the
// symlink pointed at is byte-for-byte untouched, and (2) the registration
// path itself is no longer a symlink — Lstat, not Stat, so following the
// link is not what answers the question.
//
// A correct tmp+rename writer passes both: os.Rename replaces the
// directory entry at path (the symlink) with the temp file, never
// dereferencing it, so the rename NEVER touches whatever the symlink
// pointed at. A writer that opens path directly (the exact mutant a
// verifier constructed: os.WriteFile(path, body, 0o600) in place of
// createTempFile+writeTempAndCommit) follows the symlink like any other
// open() on that path would, and overwrites the victim file's content in
// place — while leaving the symlink itself a symlink, since nothing ever
// replaced the directory entry.
func TestRegistryTargetPathIsASymlinkIsReplacedNotFollowed(t *testing.T) {
	dir := t.TempDir()
	registry := RegistryDir(dir)
	if err := os.MkdirAll(registry, 0o755); err != nil {
		t.Fatal(err)
	}

	outsideDir := t.TempDir()
	victim := filepath.Join(outsideDir, "victim.txt")
	victimContent := []byte("do not touch")
	if err := os.WriteFile(victim, victimContent, 0o644); err != nil {
		t.Fatal(err)
	}

	linkPath := registry + "/alpha.json"
	if err := os.Symlink(victim, linkPath); err != nil {
		t.Fatal(err)
	}

	if _, err := Register(dir, mkReg("alpha")); err != nil {
		t.Fatalf("Register: %v", err)
	}

	gotVictim, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read victim file: %v", err)
	}
	if string(gotVictim) != string(victimContent) {
		t.Errorf("victim file was modified: got %q, want %q (unchanged) — the write followed "+
			"the symlink instead of replacing it, exactly what a bare os.WriteFile mutant does",
			gotVictim, victimContent)
	}

	info, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatalf("Lstat(%s): %v", linkPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("%s is still a symlink after Register — a real tmp+rename write replaces the "+
			"directory entry itself", linkPath)
	}
	if !info.Mode().IsRegular() {
		t.Errorf("%s is not a regular file after Register: mode = %v", linkPath, info.Mode())
	}
}

func TestRegistryAtomicWriteLeavesNoTargetOrTempFileWhenEncodingFails(t *testing.T) {
	dir := t.TempDir()
	registry := RegistryDir(dir)
	path := registry + "/alpha.json"

	// math.NaN() has no JSON representation — encoding/json's Encoder
	// refuses it (measured: "json: unsupported value: NaN"): a failure
	// inside the encode step, before anything has touched the temp file's
	// content.
	payload := map[string]any{"domain": "alpha", "broken": math.NaN()}

	if err := atomicWrite(path, payload); err == nil {
		t.Fatal("atomicWrite with an unencodable payload succeeded, want an error")
	}

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("target %s exists after a failed encode, want absent", path)
	}
	leftovers, _ := filepath.Glob(filepath.Join(registry, "*.tmp"))
	if len(leftovers) != 0 {
		t.Errorf("leftover temp files after a failed encode: %v", leftovers)
	}
	// The failure happens AFTER MkdirAll, so the registry directory itself
	// is expected to exist — only the target file and any temp file must
	// be absent.
	if _, err := os.Stat(registry); err != nil {
		t.Errorf("registry dir should still exist (MkdirAll ran before the encode failure): %v", err)
	}
}

func TestRegistryAtomicWriteLeavesThePreviousTargetUntouchedWhenRenameFails(t *testing.T) {
	dir := t.TempDir()
	registry := RegistryDir(dir)
	path := registry + "/alpha.json"

	// A directory sitting at the target path makes the final os.Rename fail
	// (measured: renaming a regular file onto an existing directory is refused)
	// — AFTER createTempFile, the encode, the write, the fsync, and the close
	// have all already succeeded, which is what makes this the rename-specific
	// failure, and not a repeat of the MkdirAll/ENOTDIR case
	// TestRegistryAnUnwritableRegistryFailsCleanly already covers.
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := atomicWrite(path, mkReg("alpha").ToJSONDict()); err == nil {
		t.Fatal("atomicWrite onto a directory target succeeded, want an error")
	}

	// The "previous target" here is the directory itself: it must be
	// completely unchanged, not partially replaced or removed.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("target %s: %v", path, err)
	}
	if !info.IsDir() {
		t.Errorf("target %s is no longer a directory after a failed rename", path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", path, err)
	}
	if len(entries) != 0 {
		t.Errorf("target directory %s is no longer empty after a failed rename: %v", path, entries)
	}
	leftovers, _ := filepath.Glob(filepath.Join(registry, "*.tmp"))
	if len(leftovers) != 0 {
		t.Errorf("leftover temp files after a failed rename: %v", leftovers)
	}
}

// TestRegistryRandomTempInfixIsAlwaysExactlyTempRandomCharsWide is a
// DETERMINISTIC regression guard for the os.CreateTemp bug randomTempInfix
// exists to avoid (see its own doc comment): os.CreateTemp's own random
// infix is 1-10 unpadded decimal digits, which measured out to a ~97%
// failure rate for a boundary-length domain — a probabilistic pin, not a
// guarantee. This test instead asserts the INVARIANT randomTempInfix must
// hold on every call, with no randomness in the outcome: it always fails if
// atomicWrite (or this function) is ever reverted to lean on
// os.CreateTemp's own pattern-based naming instead. Every character drawn
// is also checked against tempNameCharset, so a widened or narrowed
// alphabet is caught the same way a widened or narrowed length is.
func TestRegistryRandomTempInfixIsAlwaysExactlyTempRandomCharsWide(t *testing.T) {
	for i := 0; i < 1000; i++ {
		got := randomTempInfix()
		if len(got) != tempRandomChars {
			t.Fatalf("randomTempInfix() = %q is %d bytes, want exactly tempRandomChars (%d) — "+
				"this is the exact regression that made a boundary-length domain's temp "+
				"filename exceed NAME_MAX under os.CreateTemp's own naming", got, len(got), tempRandomChars)
		}
		for _, r := range got {
			if !strings.ContainsRune(tempNameCharset, r) {
				t.Fatalf("randomTempInfix() = %q contains %q, which is not in tempNameCharset %q", got, r, tempNameCharset)
			}
		}
	}
}

func TestRegistryScanNeverSeesAStrayTempFileLeftByAKilledWriter(t *testing.T) {
	dir := t.TempDir()
	writeRaw(t, dir, ".alpha.json.deadbeef.tmp", "{not even valid json")

	regs, scanErrors := Scan(dir)
	if len(regs) != 0 || len(scanErrors) != 0 {
		t.Errorf("Scan = (%v, %v), want (nil, nil) — a stray .tmp file must not match *.json", regs, scanErrors)
	}
}

// --- startup refusal: an unwritable registry --------------------------------
//
// The registry has no CLI startup routine of its own (the conductor's
// startup refusal is pinned in internal/conductor/startup_test.go); the
// refusal here is the plain error every write
// path already returns when the registry directory cannot be created — MOST
// commonly a permission problem, but MkdirAll also fails when a path
// component that needs to be a directory already exists as something else,
// which is the row below.

func TestRegistryAnUnwritableRegistryFailsCleanly(t *testing.T) {
	t.Run("permission denied (skipped for uid 0)", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root: chmod does not block root from writing; see the ENOTDIR row below for a root-proof companion")
		}
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Errorf("I/O: %v", err)
			}
		}()

		if _, err := Register(dir, mkReg("alpha")); err == nil {
			t.Error("Register into a read-only state dir succeeded, want an error")
		}
	})

	// Root-proof companion (cross-arm rule 5): a plain FILE sitting where
	// the registry directory needs to be makes MkdirAll fail with ENOTDIR
	// regardless of who owns the process — root can still not turn an
	// existing regular file into a directory. This is the same class of
	// unwritable-registry refusal the permission-denied row above tests,
	// provoked a way the CI-as-root environment cannot make vanish.
	t.Run("a plain file blocking the registry directory (ENOTDIR, fails for uid 0 too)", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(RegistryDir(dir), []byte("not a directory"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := Register(dir, mkReg("alpha")); err == nil {
			t.Error("Register with a file blocking the registry directory succeeded, want an error")
		}
		if _, _, err := RegisterSelf(dir, mkReg("alpha")); err == nil {
			t.Error("RegisterSelf with a file blocking the registry directory succeeded, want an error")
		}
	})
}

// --- helpers -----------------------------------------------------------

// equalStrings is a strict, ORDER-SENSITIVE comparison — deliberately, since
// every caller here compares against Scan's output, which is always sorted
// by domain (Scan's own contract), so the expected slices are written out
// in that same order rather than tolerated in any order.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// --- max_priority --------------------------------------------------------

func readRegFile(t *testing.T, dir, domain string) string {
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

func TestRegistryMaxPriorityRoundTripsAndIsOmittedWhenUnset(t *testing.T) {
	dir := t.TempDir()
	reg := mkReg("alpha")
	reg.HomePaneID = strPtr("pane-1")
	reg.MaxPriority = intPtr(0)
	if _, err := Register(dir, reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
	want := "{\n" +
		"  \"domain\": \"alpha\",\n" +
		"  \"home_pane_id\": \"pane-1\",\n" +
		"  \"max_priority\": 0,\n" +
		"  \"registered_at\": \"2026-08-08T00:00:00+00:00\",\n" +
		"  \"source\": \"config\",\n" +
		"  \"tab_base\": \"Tab-alpha\",\n" +
		"  \"updated_at\": \"2026-08-08T00:00:00+00:00\"\n" +
		"}\n"
	if got := readRegFile(t, dir, "alpha"); got != want {
		t.Errorf("on-disk bytes = %q, want %q", got, want)
	}
	regs, scanErrors := Scan(dir)
	if len(scanErrors) != 0 || len(regs) != 1 || regs[0].MaxPriority == nil || *regs[0].MaxPriority != 0 {
		t.Fatalf("Scan = %v, %v; want one registration with MaxPriority 0", regs, scanErrors)
	}

	reg.MaxPriority = nil
	if _, err := Register(dir, reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if got := readRegFile(t, dir, "alpha"); strings.Contains(got, "max_priority") {
		t.Errorf("unset level still wrote max_priority: %q", got)
	}
}

func TestRegistryScanReadsAMaxPriorityAbsentAsNil(t *testing.T) {
	dir := t.TempDir()
	base := `"domain": "%s", "tab_base": "T", "home_pane_id": null, "source": "config", ` +
		`"registered_at": "2026-08-08T00:00:00+00:00", "updated_at": "2026-08-08T00:00:00+00:00"`
	writeRaw(t, dir, "absent.json", "{"+strings.Replace(base, "%s", "absent", 1)+"}")
	writeRaw(t, dir, "nulled.json", "{"+strings.Replace(base, "%s", "nulled", 1)+`, "max_priority": null}`)
	regs, scanErrors := Scan(dir)
	if len(scanErrors) != 0 || len(regs) != 2 {
		t.Fatalf("Scan = %v, %v; want two registrations and no errors", regs, scanErrors)
	}
	for _, r := range regs {
		if r.MaxPriority != nil {
			t.Errorf("%s: MaxPriority = %d, want nil", r.Domain, *r.MaxPriority)
		}
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#The conductor reads the cutoff from the registration
func TestRegistryParseRefusesAnOutOfRangeOrNonIntegerMaxPriority(t *testing.T) {
	for _, value := range []string{"5", "-1", "2.5", "1.0", "1e0", `"0"`, "true"} {
		t.Run(value, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, dir, "alpha.json", `{"domain": "alpha", "tab_base": "T", "home_pane_id": null, `+
				`"source": "config", "registered_at": "2026-08-08T00:00:00+00:00", `+
				`"updated_at": "2026-08-08T00:00:00+00:00", "max_priority": `+value+`}`)
			regs, scanErrors := Scan(dir)
			if len(regs) != 0 {
				t.Errorf("regs = %v, want none", regs)
			}
			if len(scanErrors) != 1 || !strings.Contains(scanErrors[0], "max_priority") {
				t.Errorf("scanErrors = %v, want exactly one naming max_priority", scanErrors)
			}
		})
	}
}

func TestRegistryRegisterRefusesAnOutOfRangeMaxPriority(t *testing.T) {
	for _, level := range []int{-1, 5} {
		dir := t.TempDir()
		reg := mkReg("alpha")
		reg.MaxPriority = intPtr(level)
		_, err := Register(dir, reg)
		if !errors.Is(err, ErrInvalidRegistration) {
			t.Fatalf("Register level %d err = %v, want ErrInvalidRegistration", level, err)
		}
		path, _ := RegistrationPath(dir, "alpha")
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("level %d: file written despite refusal (stat err %v)", level, statErr)
		}
	}
}

func TestRegistryAcceptsTheBoundaryMaxPriorityLevels(t *testing.T) {
	for _, level := range []int{MinPriorityLevel, MaxPriorityLevel} {
		dir := t.TempDir()
		reg := mkReg("alpha")
		reg.MaxPriority = intPtr(level)
		if _, err := Register(dir, reg); err != nil {
			t.Fatalf("Register level %d: %v", level, err)
		}
		regs, scanErrors := Scan(dir)
		if len(scanErrors) != 0 || len(regs) != 1 || regs[0].MaxPriority == nil || *regs[0].MaxPriority != level {
			t.Errorf("level %d: Scan = %+v, %v", level, regs, scanErrors)
		}
	}
	// The read path alone, from a hand-written file.
	dir := t.TempDir()
	writeRaw(t, dir, "beta.json", `{"domain": "beta", "tab_base": "T", "home_pane_id": null, `+
		`"source": "config", "registered_at": "2026-08-08T00:00:00+00:00", `+
		`"updated_at": "2026-08-08T00:00:00+00:00", "max_priority": 4}`)
	regs, scanErrors := Scan(dir)
	if len(scanErrors) != 0 || len(regs) != 1 || regs[0].MaxPriority == nil || *regs[0].MaxPriority != 4 {
		t.Errorf("hand-written 4: Scan = %+v, %v", regs, scanErrors)
	}
}

func TestRegistryRegisterSelfAttachRefusesAnOutOfRangeCutoffAndWritesNothing(t *testing.T) {
	dir := t.TempDir()
	if _, err := Register(dir, mkReg("alpha")); err != nil {
		t.Fatal(err)
	}
	before := readRegFile(t, dir, "alpha")
	in := mkReg("alpha")
	in.Source = SourceAttach
	in.HomePaneID = strPtr("pane-9")
	in.MaxPriority = intPtr(5)
	_, _, err := RegisterSelf(dir, in)
	if !errors.Is(err, ErrInvalidRegistration) {
		t.Fatalf("RegisterSelf err = %v, want ErrInvalidRegistration", err)
	}
	if after := readRegFile(t, dir, "alpha"); after != before {
		t.Errorf("file changed despite refusal:\n%s\nvs\n%s", before, after)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Only an attach states or clears a fleet cutoff
func TestRegistryRegisterSelfAttachStatesTheCutoff(t *testing.T) {
	dir := t.TempDir()
	if _, err := Register(dir, mkReg("alpha")); err != nil {
		t.Fatal(err)
	}
	in := mkReg("alpha")
	in.Source = SourceAttach
	in.HomePaneID = strPtr("pane-9")
	in.MaxPriority = intPtr(0)
	got, errString, err := RegisterSelf(dir, in)
	if err != nil || errString != "" {
		t.Fatalf("RegisterSelf: %v %q", err, errString)
	}
	if got.MaxPriority == nil || *got.MaxPriority != 0 || got.HomePaneID == nil || *got.HomePaneID != "pane-9" {
		t.Errorf("returned %+v", got)
	}
	regs, _ := Scan(dir)
	if len(regs) != 1 || regs[0].MaxPriority == nil || *regs[0].MaxPriority != 0 ||
		regs[0].HomePaneID == nil || *regs[0].HomePaneID != "pane-9" {
		t.Errorf("stored %+v", regs)
	}
}

func TestRegistryRegisterSelfFirstAttachStatesTheCutoff(t *testing.T) {
	dir := t.TempDir()
	in := mkReg("alpha")
	in.Source = SourceAttach
	in.HomePaneID = strPtr("pane-9")
	in.MaxPriority = intPtr(1)
	got, errString, err := RegisterSelf(dir, in)
	if err != nil || errString != "" {
		t.Fatalf("RegisterSelf: %v %q", err, errString)
	}
	if got.MaxPriority == nil || *got.MaxPriority != 1 {
		t.Errorf("returned %+v, want MaxPriority 1", got)
	}
	regs, _ := Scan(dir)
	if len(regs) != 1 || regs[0].MaxPriority == nil || *regs[0].MaxPriority != 1 {
		t.Errorf("stored %+v, want MaxPriority 1", regs)
	}
}

func TestRegistryRegisterSelfFirstNonAttachDropsTheCutoff(t *testing.T) {
	for _, source := range []string{SourceConfig, SourceLoop, SourceServe} {
		t.Run(source, func(t *testing.T) {
			dir := t.TempDir()
			in := mkReg("alpha")
			in.Source = source
			in.MaxPriority = intPtr(1)
			got, errString, err := RegisterSelf(dir, in)
			if err != nil || errString != "" {
				t.Fatalf("RegisterSelf: %v %q", err, errString)
			}
			if got.MaxPriority != nil {
				t.Errorf("returned MaxPriority = %d, want nil", *got.MaxPriority)
			}
			if strings.Contains(readRegFile(t, dir, "alpha"), "max_priority") {
				t.Error("non-attach source wrote max_priority")
			}
		})
	}
}

func TestRegistryRegisterSelfAttachWithoutAPaneClearsTheStoredPane(t *testing.T) {
	dir := t.TempDir()
	existing := mkReg("alpha")
	existing.HomePaneID = strPtr("pane-1")
	if _, err := Register(dir, existing); err != nil {
		t.Fatal(err)
	}
	in := mkReg("alpha")
	in.Source = SourceAttach
	got, errString, err := RegisterSelf(dir, in)
	if err != nil || errString != "" {
		t.Fatalf("RegisterSelf: %v %q", err, errString)
	}
	if got.HomePaneID != nil {
		t.Errorf("returned HomePaneID = %q, want nil", *got.HomePaneID)
	}
	regs, _ := Scan(dir)
	if len(regs) != 1 || regs[0].HomePaneID != nil {
		t.Errorf("stored %+v, want no pane", regs)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Only an attach states or clears a fleet cutoff
func TestRegistryRegisterSelfAttachWithoutACutoffClearsIt(t *testing.T) {
	dir := t.TempDir()
	existing := mkReg("alpha")
	existing.MaxPriority = intPtr(1)
	if _, err := Register(dir, existing); err != nil {
		t.Fatal(err)
	}
	in := mkReg("alpha")
	in.Source = SourceAttach
	in.HomePaneID = strPtr("pane-9")
	got, errString, err := RegisterSelf(dir, in)
	if err != nil || errString != "" {
		t.Fatalf("RegisterSelf: %v %q", err, errString)
	}
	if got.MaxPriority != nil {
		t.Errorf("returned MaxPriority = %d, want nil", *got.MaxPriority)
	}
	regs, _ := Scan(dir)
	if len(regs) != 1 || regs[0].MaxPriority != nil {
		t.Errorf("stored %+v, want nil level", regs)
	}
	if strings.Contains(readRegFile(t, dir, "alpha"), "max_priority") {
		t.Error("cleared level still on disk")
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Only an attach states or clears a fleet cutoff
func TestRegistryRegisterSelfServeAndLoopPreserveTheStoredCutoff(t *testing.T) {
	dir := t.TempDir()
	existing := mkReg("alpha")
	existing.MaxPriority = intPtr(0)
	if _, err := Register(dir, existing); err != nil {
		t.Fatal(err)
	}
	before := readRegFile(t, dir, "alpha")

	serve := mkReg("alpha")
	serve.Source = SourceServe
	if _, _, err := RegisterSelf(dir, serve); err != nil {
		t.Fatal(err)
	}
	if after := readRegFile(t, dir, "alpha"); after != before {
		t.Errorf("paneless serve changed the file: %q -> %q", before, after)
	}

	loop := mkReg("alpha")
	loop.Source = SourceLoop
	loop.HomePaneID = strPtr("pane-3")
	got, errString, err := RegisterSelf(dir, loop)
	if err != nil || errString != "" {
		t.Fatalf("RegisterSelf: %v %q", err, errString)
	}
	if got.MaxPriority == nil || *got.MaxPriority != 0 || got.HomePaneID == nil || *got.HomePaneID != "pane-3" {
		t.Errorf("returned %+v", got)
	}
	regs, _ := Scan(dir)
	if len(regs) != 1 || regs[0].MaxPriority == nil || *regs[0].MaxPriority != 0 ||
		regs[0].HomePaneID == nil || *regs[0].HomePaneID != "pane-3" {
		t.Errorf("stored %+v", regs)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Only an attach states or clears a fleet cutoff
func TestRegistryClearPanePreservesTheStoredCutoff(t *testing.T) {
	dir := t.TempDir()
	existing := mkReg("alpha")
	existing.MaxPriority = intPtr(0)
	existing.HomePaneID = strPtr("pane-2")
	if _, err := Register(dir, existing); err != nil {
		t.Fatal(err)
	}
	if _, err := ClearPane(dir, "alpha"); err != nil {
		t.Fatal(err)
	}
	regs, _ := Scan(dir)
	if len(regs) != 1 || regs[0].MaxPriority == nil || *regs[0].MaxPriority != 0 {
		t.Errorf("after ClearPane: %+v", regs)
	}
}

// An explicit tab (a loop's home-terminal label) replaces a stale stored
// tab_base; a defaulted one leaves the stored tab_base alone.
func TestRegistryRegisterSelfLoopAdoptsAnExplicitTabBaseOnly(t *testing.T) {
	dir := t.TempDir()
	existing := mkReg("alpha")
	existing.TabBase = "Stale"
	if _, err := Register(dir, existing); err != nil {
		t.Fatal(err)
	}

	defaulted := loopReg("alpha", intPtr(1))
	defaulted.TabBase = "lotan"
	stored, errString, err := RegisterSelf(dir, defaulted)
	if err != nil || errString != "" {
		t.Fatalf("defaulted RegisterSelf: errString=%q err=%v", errString, err)
	}
	if stored.TabBase != "Stale" {
		t.Errorf("defaulted TabBase replaced the stored one: %q", stored.TabBase)
	}

	explicit := loopReg("alpha", intPtr(1))
	explicit.TabBase = "lotan"
	explicit.TabExplicit = true
	stored, errString, err = RegisterSelf(dir, explicit)
	if err != nil || errString != "" {
		t.Fatalf("explicit RegisterSelf: errString=%q err=%v", errString, err)
	}
	if stored.TabBase != "lotan" {
		t.Errorf("returned TabBase = %q, want lotan", stored.TabBase)
	}
	scanned, _ := Scan(dir)
	if len(scanned) != 1 || scanned[0].TabBase != "lotan" {
		t.Errorf("persisted = %+v; want TabBase lotan", scanned)
	}
}
