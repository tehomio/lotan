package pressure

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// meminfoSample and pressureSample are the /proc/meminfo and pressure-file
// bytes every fixture below is built from.
const meminfoSample = "" +
	"MemTotal:       32797868 kB\n" +
	"MemFree:         1234567 kB\n" +
	"MemAvailable:    2097152 kB\n" +
	"SwapTotal:       2097148 kB\n"

const pressureSample = "" +
	"some avg10=1.50 avg60=0.00 avg300=0.00 total=0\n" +
	"full avg10=0.25 avg60=0.00 avg300=0.00 total=0\n"

// --- helpers ---------------------------------------------------------------

func ptrF(v float64) *float64 { return &v }

func mustF(t *testing.T, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("got nil, want %v", want)
	}
	if diff := *got - want; diff > 0.01 || diff < -0.01 {
		t.Fatalf("got %v, want %v (within 0.01)", *got, want)
	}
}

func mustNil(t *testing.T, got *float64, label string) {
	t.Helper()
	if got != nil {
		t.Fatalf("%s = %v, want nil", label, *got)
	}
}

func mustExactly(t *testing.T, got *float64, want float64, label string) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %v", label, want)
	}
	if *got != want {
		t.Fatalf("%s = %v, want %v", label, *got, want)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// --- ParseMeminfo -------------------------------------

func TestParseMeminfoConvertsKBToMiB(t *testing.T) {
	availableMB, totalMB := ParseMeminfo(meminfoSample)
	mustF(t, availableMB, 2048.0)
	mustF(t, totalMB, 32029.16)
}

func TestParseMeminfoUnrelatedKeysOnly(t *testing.T) {
	availableMB, totalMB := ParseMeminfo("MemFree:  123 kB\nSwapTotal: 456 kB\n")
	mustNil(t, availableMB, "availableMB")
	mustNil(t, totalMB, "totalMB")
}

func TestParseMeminfoSkipsMalformedLine(t *testing.T) {
	text := "MemAvailable: banana kB\nMemTotal: 1024 kB\n"
	availableMB, totalMB := ParseMeminfo(text)
	mustNil(t, availableMB, "availableMB")
	mustF(t, totalMB, 1.0)
}

// TestParseMeminfoRejectsNearMissKey pins that "MemAvailableFoo" -- a key
// containing "MemAvailable" as a PREFIX but not equal to it -- is refused.
// A substring-match implementation (strings.Contains rather than ==) would
// pass every other row here and fail only this one.
func TestParseMeminfoRejectsNearMissKey(t *testing.T) {
	availableMB, totalMB := ParseMeminfo("MemAvailableFoo: 1024 kB\n")
	mustNil(t, availableMB, "availableMB")
	mustNil(t, totalMB, "totalMB")
}

// --- C0 separators (U+001C-U+001F) and line endings --------------------------
//
// Lines end only at "\n"; a "\r\n" terminator is absorbed by TrimSpace/Fields.
// U+001C-U+001F are ordinary non-space characters: they neither split lines nor
// fields nor get trimmed. Written as \x1c..\x1f escapes, never literal
// characters, because they are invisible in source.

// --- ParsePressure -----------------------------------

func TestParsePressureFullSample(t *testing.T) {
	someAvg10, fullAvg10 := ParsePressure(pressureSample)
	mustExactly(t, someAvg10, 1.50, "someAvg10")
	mustExactly(t, fullAvg10, 0.25, "fullAvg10")
}

func TestParsePressureOnlySomeLine(t *testing.T) {
	someAvg10, fullAvg10 := ParsePressure("some avg10=3.00 avg60=0.00 avg300=0.00 total=0\n")
	mustExactly(t, someAvg10, 3.00, "someAvg10")
	mustNil(t, fullAvg10, "fullAvg10")
}

func TestParsePressureOnlyFullLine(t *testing.T) {
	someAvg10, fullAvg10 := ParsePressure("full avg10=4.00 avg60=0.00 avg300=0.00 total=0\n")
	mustNil(t, someAvg10, "someAvg10")
	mustExactly(t, fullAvg10, 4.00, "fullAvg10")
}

// TestParsePressureNonNumericAvg10 pins ParsePressure's break: a malformed
// avg10= value stops the scan for THAT line rather than letting a later
// field on the same line supply the value. There is no later avg10= field in
// this fixture, so it pins only that a bad value yields nil; see the comment
// on ParsePressure's break for the code it covers.
func TestParsePressureNonNumericAvg10(t *testing.T) {
	text := "some avg10=banana avg60=0.00 avg300=0.00 total=0\n"
	someAvg10, fullAvg10 := ParsePressure(text)
	mustNil(t, someAvg10, "someAvg10")
	mustNil(t, fullAvg10, "fullAvg10")
}

// --- Genuine zero vs absent -------------------------------------------------
//
// The package doc emphasises "absent is nil and never 0" -- the converse
// deserves its own proof: a MEASURED value of exactly 0.0 must come back as a
// non-nil pointer TO 0.0, distinct from the unrelated-keys-only nil case.

// TestParseMeminfoGenuineZeroIsNotNil pins that a present-and-measured
// "MemAvailable: 0 kB" round-trips to a non-nil pointer to 0.0 -- distinct
// from TestParseMeminfoUnrelatedKeysOnly's nil case, which never saw a
// MemAvailable/MemTotal key at all. A `*float64` field left at its Go zero
// value and a genuinely-parsed 0.0 are bit-identical once dereferenced, so
// only a nil-check distinguishes the bug this test would catch (e.g. a stray
// `if valueMB == 0 { continue }`) from a passing implementation -- an
// assertion against a nonzero fixture cannot see it.
func TestParseMeminfoGenuineZeroIsNotNil(t *testing.T) {
	availableMB, totalMB := ParseMeminfo("MemAvailable: 0 kB\n")
	mustExactly(t, availableMB, 0.0, "availableMB")
	mustNil(t, totalMB, "totalMB")

	availableMB, totalMB = ParseMeminfo("MemTotal: 0 kB\n")
	mustNil(t, availableMB, "availableMB")
	mustExactly(t, totalMB, 0.0, "totalMB")
}

// TestParsePressureGenuineZeroIsNotNil is ParseMeminfo's zero proof extended
// to ParsePressure's two fields.
func TestParsePressureGenuineZeroIsNotNil(t *testing.T) {
	text := "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\n" +
		"full avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
	someAvg10, fullAvg10 := ParsePressure(text)
	mustExactly(t, someAvg10, 0.0, "someAvg10")
	mustExactly(t, fullAvg10, 0.0, "fullAvg10")
}

// --- Probe -----------------------------------------------------

// requireProcProbe skips a test that feeds Probe a fixture /proc tree: only the
// Linux probe reads one, and on macOS Probe reads sysctl instead (see
// darwin_test.go).
func requireProcProbe(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("Probe reads /proc only on Linux")
	}
}

func TestProbeFullSnapshot(t *testing.T) {
	requireProcProbe(t)
	tmp := t.TempDir()
	writeFile(t, filepath.Join(tmp, "meminfo"), meminfoSample)
	writeFile(t, filepath.Join(tmp, "pressure", "memory"), pressureSample)

	snap := Probe(tmp, "")
	if snap == nil {
		t.Fatal("Probe returned nil, want a snapshot")
	}
	mustF(t, snap.AvailableMB, 2048.0)
	if snap.TotalMB == nil {
		t.Fatal("TotalMB = nil, want a value")
	}
	mustExactly(t, snap.SomeAvg10, 1.50, "SomeAvg10")
	mustExactly(t, snap.FullAvg10, 0.25, "FullAvg10")
}

// TestProbeMissingMeminfoReturnsNil is criterion "Probe returns nil (not an
// empty Snapshot) when meminfo is missing": a caller must be able to tell
// "unmeasurable" from "measured everything as absent" by a nil check alone.
func TestProbeMissingMeminfoReturnsNil(t *testing.T) {
	requireProcProbe(t)
	tmp := t.TempDir()
	if got := Probe(tmp, ""); got != nil {
		t.Fatalf("Probe = %+v, want nil", got)
	}
}

func TestProbeMissingPressureDegradesGracefully(t *testing.T) {
	requireProcProbe(t)
	tmp := t.TempDir()
	writeFile(t, filepath.Join(tmp, "meminfo"), meminfoSample)

	snap := Probe(tmp, "")
	if snap == nil {
		t.Fatal("Probe returned nil, want a snapshot with degraded pressure fields")
	}
	mustF(t, snap.AvailableMB, 2048.0)
	mustNil(t, snap.SomeAvg10, "SomeAvg10")
	mustNil(t, snap.FullAvg10, "FullAvg10")
}

func TestProbeSliceDirReadsSlicePressure(t *testing.T) {
	requireProcProbe(t)
	tmp := t.TempDir()
	writeFile(t, filepath.Join(tmp, "meminfo"), meminfoSample)
	writeFile(t, filepath.Join(tmp, "pressure", "memory"), pressureSample)

	sliceDir := filepath.Join(tmp, "slice")
	writeFile(t, filepath.Join(sliceDir, "memory.pressure"),
		"some avg10=9.99 avg60=0.00 avg300=0.00 total=0\n"+
			"full avg10=8.88 avg60=0.00 avg300=0.00 total=0\n")

	snap := Probe(tmp, sliceDir)
	if snap == nil {
		t.Fatal("Probe returned nil, want a snapshot")
	}
	// MemAvailable stays host-wide regardless of sliceDir.
	mustF(t, snap.AvailableMB, 2048.0)
	// Pressure comes from the slice, not the host pressure file.
	mustExactly(t, snap.SomeAvg10, 9.99, "SomeAvg10")
	mustExactly(t, snap.FullAvg10, 8.88, "FullAvg10")
}

func TestProbeSliceDirUnreadableFallsBackToHost(t *testing.T) {
	requireProcProbe(t)
	tmp := t.TempDir()
	writeFile(t, filepath.Join(tmp, "meminfo"), meminfoSample)
	writeFile(t, filepath.Join(tmp, "pressure", "memory"), pressureSample)

	// sliceDir does not exist, so memory.pressure cannot be read -> fall back.
	sliceDir := filepath.Join(tmp, "missing-slice")

	snap := Probe(tmp, sliceDir)
	if snap == nil {
		t.Fatal("Probe returned nil, want a snapshot falling back to the host")
	}
	mustExactly(t, snap.SomeAvg10, 1.50, "SomeAvg10")
	mustExactly(t, snap.FullAvg10, 0.25, "FullAvg10")
}

func TestProbeSliceDirGarbageContentYieldsNoneNotZero(t *testing.T) {
	requireProcProbe(t)
	tmp := t.TempDir()
	writeFile(t, filepath.Join(tmp, "meminfo"), meminfoSample)

	sliceDir := filepath.Join(tmp, "slice")
	writeFile(t, filepath.Join(sliceDir, "memory.pressure"), "garbage not psi format\n")

	snap := Probe(tmp, sliceDir)
	if snap == nil {
		t.Fatal("Probe returned nil, want a snapshot")
	}
	mustNil(t, snap.SomeAvg10, "SomeAvg10")
	mustNil(t, snap.FullAvg10, "FullAvg10")
}

// --- Darwin parsers (portable: pure functions of their arguments) ----------

func TestParseDarwinVMStatsComputesAvailableAndTotal(t *testing.T) {
	// 16 GiB total, 16 KiB pages: (100+200+50) pages = 350 * 16384 B = 5600 KiB.
	snap := ParseDarwinVMStats(16<<30, 16384, 100, 200, 50, 1)
	mustExactly(t, snap.TotalMB, 16384, "TotalMB")
	mustExactly(t, snap.AvailableMB, 350*16384.0/MiB, "AvailableMB")
	mustNil(t, snap.FullAvg10, "FullAvg10")
}

func TestParseDarwinVMStatsMapsPressureLevelOntoSomeAvg10(t *testing.T) {
	for level, want := range map[int]float64{1: 0.0, 2: 50.0, 4: 90.0} {
		mustExactly(t, ParseDarwinVMStats(1<<30, 4096, 1, 1, 1, level).SomeAvg10, want, "SomeAvg10")
	}
	for _, level := range []int{0, 3, 8, -1} {
		mustNil(t, ParseDarwinVMStats(1<<30, 4096, 1, 1, 1, level).SomeAvg10, "SomeAvg10")
	}
}

func TestParseDarwinVMStatsUnmeasuredFiguresStayNil(t *testing.T) {
	snap := ParseDarwinVMStats(0, 0, 100, 100, 100, 0)
	mustNil(t, snap.TotalMB, "TotalMB")
	mustNil(t, snap.AvailableMB, "AvailableMB")
}

// TestDarwinPressureLevelsDriveHoldReason is the end-to-end mapping: warn (50)
// is under a 60 ceiling, critical (90) is over it, normal (0) never holds.
func TestDarwinPressureLevelsDriveHoldReason(t *testing.T) {
	for level, wantHold := range map[int]bool{1: false, 2: false, 4: true} {
		snap := ParseDarwinVMStats(1<<30, 4096, 1<<20, 0, 0, level)
		if got := HoldReason(snap, 0, 60) != ""; got != wantHold {
			t.Errorf("level %d: held = %v, want %v", level, got, wantHold)
		}
	}
}

func TestParseVMStatReadsPageSizeAndCounters(t *testing.T) {
	text := "Mach Virtual Memory Statistics: (page size of 16384 bytes)\n" +
		"Pages free:                               4321.\n" +
		"Pages active:                           99999.\n" +
		"Pages inactive:                           800.\n" +
		"Pages purgeable:                           70.\n"
	size, free, inactive, purgeable, ok := ParseVMStat(text)
	if !ok || size != 16384 || free != 4321 || inactive != 800 || purgeable != 70 {
		t.Fatalf("got %d %d %d %d ok=%v", size, free, inactive, purgeable, ok)
	}
	if _, _, _, _, ok := ParseVMStat("Pages free: 1.\n"); ok {
		t.Fatal("partial vm_stat output must not be ok")
	}
}

// --- HoldReason ------------------------------------------

func TestHoldReasonUnmeasurableNeverHolds(t *testing.T) {
	if got := HoldReason(nil, 1024, 20); got != "" {
		t.Fatalf("HoldReason(nil, ...) = %q, want empty", got)
	}
}

func TestHoldReasonLowMemoryHolds(t *testing.T) {
	snap := &Snapshot{AvailableMB: ptrF(512)}
	reason := HoldReason(snap, 1024, 0)
	if reason == "" {
		t.Fatal("HoldReason returned empty, want a hold reason")
	}
	if !strings.Contains(reason, "512") || !strings.Contains(reason, "1024") {
		t.Fatalf("HoldReason = %q, want it to mention 512 and 1024", reason)
	}
	if got := HoldReason(snap, 0, 0); got != "" {
		t.Fatalf("HoldReason with floor<=0 = %q, want empty (the floor check is skipped)", got)
	}
}

func TestHoldReasonHighPressureHolds(t *testing.T) {
	snap := &Snapshot{AvailableMB: ptrF(4096), SomeAvg10: ptrF(35.0)}
	reason := HoldReason(snap, 1024, 20)
	if reason == "" {
		t.Fatal("HoldReason returned empty, want a hold reason")
	}
	if !strings.Contains(reason, "pressure") {
		t.Fatalf("HoldReason = %q, want it to mention pressure", reason)
	}
	if got := HoldReason(snap, 1024, 0); got != "" {
		t.Fatalf("HoldReason with ceiling<=0 = %q, want empty (the pressure check is skipped)", got)
	}
}

func TestHoldReasonExactlyAtMemoryFloorDoesNotHold(t *testing.T) {
	snap := &Snapshot{AvailableMB: ptrF(1024)}
	if got := HoldReason(snap, 1024, 20); got != "" {
		t.Fatalf("HoldReason at exactly the floor = %q, want empty (comparison is strict <)", got)
	}
}

func TestHoldReasonExactlyAtPressureCeilingDoesNotHold(t *testing.T) {
	snap := &Snapshot{AvailableMB: ptrF(4096), SomeAvg10: ptrF(20.0)}
	if got := HoldReason(snap, 1024, 20); got != "" {
		t.Fatalf("HoldReason at exactly the ceiling = %q, want empty (comparison is strict >)", got)
	}
}

func TestHoldReasonMissingMeasurementNeverHolds(t *testing.T) {
	snap := &Snapshot{AvailableMB: nil, SomeAvg10: nil}
	if got := HoldReason(snap, 1024, 20); got != "" {
		t.Fatalf("HoldReason with nil measurements = %q, want empty", got)
	}
}

func TestHoldReasonHealthyMachine(t *testing.T) {
	snap := &Snapshot{AvailableMB: ptrF(4096), SomeAvg10: ptrF(1.0)}
	if got := HoldReason(snap, 1024, 20); got != "" {
		t.Fatalf("HoldReason on a healthy machine = %q, want empty", got)
	}
}

// TestHoldReasonMemoryCheckedBeforePressure pins the ORDER: with both thresholds
// breached, the returned reason is the memory one, never the pressure one.
func TestHoldReasonMemoryCheckedBeforePressure(t *testing.T) {
	snap := &Snapshot{AvailableMB: ptrF(512), SomeAvg10: ptrF(99.0)}
	reason := HoldReason(snap, 1024, 20)
	if !strings.Contains(reason, "MemAvailable") {
		t.Fatalf("HoldReason = %q, want it to mention MemAvailable", reason)
	}
	if strings.Contains(reason, "pressure") {
		t.Fatalf("HoldReason = %q, want it NOT to mention pressure (memory is checked first and returns immediately)", reason)
	}
}
