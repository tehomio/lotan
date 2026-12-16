// The supervisor-skill baseline: what serve does with the digest a tick
// reports. Driven at serve, like serve_test.go, with a fake delivery seam that
// records the digests it was asked to brief, so "zero briefs" is read from the
// seam itself.
//
// No row here may call t.Parallel: see harness_test.go's header.
package conductor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/scheduler"
)

const (
	skillDigestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	skillDigestB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// fakeSkillDelivery is Seams.NotifySupervisorSkill's test double.
type fakeSkillDelivery struct {
	digests []string
	err     error
}

func (d *fakeSkillDelivery) notify(digest string) (bool, error) {
	d.digests = append(d.digests, digest)
	return d.err == nil, d.err
}

// serveSkill serves one tick of f whose report carries digest.
func serveSkill(t *testing.T, f *serveFixture, digest string) {
	t.Helper()
	f.dictateReport(scheduler.TickReport{PromptsSupervisorSkill: digest})
	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func baselineOf(t *testing.T, f *serveFixture) string {
	t.Helper()
	got, err := readSupervisorSkillBaseline(SupervisorSkillBaselinePath(f.c.StateDir))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// TestSupervisorSkillFirstTickWritesBaselineAndBriefsNobody: the first
// sighting is a baseline, not a change; a private file holds it.
func TestSupervisorSkillFirstTickWritesBaselineAndBriefsNobody(t *testing.T) {
	f := newServeFixture(t)
	d := &fakeSkillDelivery{}
	f.c.Seams.NotifySupervisorSkill = d.notify

	serveSkill(t, f, skillDigestA)
	serveSkill(t, f, skillDigestA)

	if len(d.digests) != 0 {
		t.Fatalf("briefed %v, want nobody on a first sighting and an unchanged digest", d.digests)
	}
	if got := baselineOf(t, f); got != skillDigestA {
		t.Fatalf("baseline = %q, want %q", got, skillDigestA)
	}
	info, err := os.Stat(SupervisorSkillBaselinePath(f.c.StateDir))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("baseline mode = %v, want 0600", info.Mode().Perm())
	}
}

// TestSupervisorSkillChangeBriefsOnceAndAdvancesTheBaseline: a moved digest is
// delivered once, and the next tick with the same digest delivers nothing.
func TestSupervisorSkillChangeBriefsOnceAndAdvancesTheBaseline(t *testing.T) {
	f := newServeFixture(t)
	d := &fakeSkillDelivery{}
	f.c.Seams.NotifySupervisorSkill = d.notify

	serveSkill(t, f, skillDigestA)
	serveSkill(t, f, skillDigestB)
	serveSkill(t, f, skillDigestB)

	if len(d.digests) != 1 || d.digests[0] != skillDigestB {
		t.Fatalf("briefed %v, want exactly [%s]", d.digests, skillDigestB)
	}
	if got := baselineOf(t, f); got != skillDigestB {
		t.Fatalf("baseline = %q, want the new digest", got)
	}
}

// TestSupervisorSkillBaselineSurvivesAReloadReexec: a fresh conductor over the
// same state dir (what a reload re-exec builds) briefs nobody for an unchanged
// digest, and does brief for one that moved while it was down.
func TestSupervisorSkillBaselineSurvivesAReloadReexec(t *testing.T) {
	cfg := cycleRepo(t)
	first := newServeFixtureWith(t, cfg)
	serveSkill(t, first, skillDigestA)

	d := &fakeSkillDelivery{}
	restarted := newServeFixtureWith(t, cfg)
	restarted.c.Seams.NotifySupervisorSkill = d.notify
	serveSkill(t, restarted, skillDigestA)
	if len(d.digests) != 0 {
		t.Fatalf("restart with an unchanged digest briefed %v, want nobody", d.digests)
	}

	serveSkill(t, restarted, skillDigestB)
	if len(d.digests) != 1 || d.digests[0] != skillDigestB {
		t.Fatalf("a change landed during the update briefed %v, want exactly [%s]", d.digests, skillDigestB)
	}
}

// TestSupervisorSkillDeliveryFailureIsNonFatalAndRetried: a failing delivery is
// one note, never fails the tick, keeps the old baseline so the next tick
// retries, and is not repeated as a note while it keeps failing.
func TestSupervisorSkillDeliveryFailureIsNonFatalAndRetried(t *testing.T) {
	f := newServeFixture(t)
	d := &fakeSkillDelivery{}
	f.c.Seams.NotifySupervisorSkill = d.notify
	serveSkill(t, f, skillDigestA)

	d.err = errors.New("pane write refused")
	serveSkill(t, f, skillDigestB)
	serveSkill(t, f, skillDigestB)

	if f.c.lastFailed[testFleet] {
		t.Fatal("a failed brief failed the tick")
	}
	if got := baselineOf(t, f); got != skillDigestA {
		t.Fatalf("baseline = %q after failed delivery, want the old digest kept", got)
	}
	if len(d.digests) != 2 {
		t.Fatalf("delivery attempts = %d, want one per tick", len(d.digests))
	}
	notes := 0
	for _, note := range f.rec.notes {
		if strings.Contains(note, "pane write refused") {
			notes++
		}
	}
	if notes != 1 {
		t.Fatalf("failure notes = %d (%q), want exactly one", notes, f.rec.notes)
	}

	d.err = nil
	serveSkill(t, f, skillDigestB)
	if got := baselineOf(t, f); got != skillDigestB {
		t.Fatalf("baseline = %q after the retry delivered, want the new digest", got)
	}
}

// TestSupervisorSkillWithoutDeliverySeamAdvancesSilently: a nil seam records
// the change and says nothing.
func TestSupervisorSkillWithoutDeliverySeamAdvancesSilently(t *testing.T) {
	f := newServeFixture(t)
	serveSkill(t, f, skillDigestA)
	serveSkill(t, f, skillDigestB)

	if got := baselineOf(t, f); got != skillDigestB {
		t.Fatalf("baseline = %q, want the new digest", got)
	}
	if len(f.rec.notes) != 0 {
		t.Fatalf("notes = %q, want none", f.rec.notes)
	}
}

// TestSupervisorSkillEmptyDigestTouchesNothing: no supervisor skill files means
// nothing to baseline against, and no brief.
func TestSupervisorSkillEmptyDigestTouchesNothing(t *testing.T) {
	f := newServeFixture(t)
	d := &fakeSkillDelivery{}
	f.c.Seams.NotifySupervisorSkill = d.notify

	serveSkill(t, f, "")

	if _, err := os.Stat(filepath.Join(f.c.StateDir, SupervisorSkillBaselineFile)); !os.IsNotExist(err) {
		t.Fatalf("baseline stat err = %v, want not-exist", err)
	}
	if len(d.digests) != 0 {
		t.Fatalf("briefed %v, want nobody", d.digests)
	}
}
