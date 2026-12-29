package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

type vectorRotation struct {
	Provider Provider `json:"provider"`
	Members  []struct {
		AccountID  string `json:"accountId"`
		PiProvider string `json:"piProvider"`
	} `json:"members"`
}

type vectorSelection struct {
	Name      string   `json:"name"`
	Selector  string   `json:"selector"`
	Want      string   `json:"want"`
	Provider  Provider `json:"provider"`
	AccountID string   `json:"accountId"`
}

type snapshotVectors struct {
	Canonical struct {
		File  string `json:"file"`
		NowMs int64  `json:"nowMs"`
	} `json:"canonical"`
	Freshness []struct {
		Name         string              `json:"name"`
		NowMs        int64               `json:"nowMs"`
		StaleAfterMs int64               `json:"staleAfterMs"`
		Statuses     map[string][]Status `json:"statuses"`
	} `json:"freshness"`
	Matches []struct {
		Name     string           `json:"name"`
		Expected []vectorRotation `json:"expected"`
		Match    bool             `json:"match"`
	} `json:"matches"`
	Selections []vectorSelection `json:"selections"`
	Documents  []struct {
		Name       string            `json:"name"`
		NowMs      int64             `json:"nowMs"`
		Raw        string            `json:"raw"`
		Accept     bool              `json:"accept"`
		Class      string            `json:"class"`
		Selections []vectorSelection `json:"selections"`
	} `json:"documents"`
}

func loadVectors(t *testing.T) snapshotVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/snapshot-v1-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v snapshotVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func loadCanonical(t *testing.T) (Snapshot, []byte, time.Time) {
	t.Helper()
	v := loadVectors(t)
	raw, err := os.ReadFile("testdata/" + v.Canonical.File)
	if err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(v.Canonical.NowMs)
	snap, err := DecodeSnapshot(raw, now)
	if err != nil {
		t.Fatalf("canonical fixture does not decode: %v", err)
	}
	return snap, raw, now
}

func (r vectorRotation) rotation() Rotation {
	out := Rotation{Provider: r.Provider, Members: []MemberID{}}
	for _, m := range r.Members {
		out.Members = append(out.Members, MemberID{AccountID: m.AccountID, PiProvider: m.PiProvider})
	}
	return out
}

// selectUnique is the reader's rule the vectors exercise: exactly one member
// across both rotations whose PiProvider equals the live selector.
func selectUnique(s Snapshot, selector string) (state string, p Provider, account string) {
	for _, rot := range s.Rotations {
		for _, o := range rot.Members {
			if o.Member.PiProvider == selector {
				if state != "" {
					return "ambiguous", "", ""
				}
				state, p, account = "unique", rot.Provider, o.Member.AccountID
			}
		}
	}
	if state == "" {
		return "inactive", "", ""
	}
	return state, p, account
}

func TestCanonicalSnapshotRoundTripsThroughTheRealCodec(t *testing.T) {
	snap, raw, now := loadCanonical(t)
	again, err := EncodeSnapshot(snap, now)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again, raw) {
		t.Fatalf("re-encoding the canonical fixture changed it:\n%s\n%s", raw, again)
	}
	if snap.Rotations[0].Provider != Anthropic || snap.Rotations[1].Provider != Codex {
		t.Fatalf("rotation order = %v, %v", snap.Rotations[0].Provider, snap.Rotations[1].Provider)
	}
	var order []string
	for _, o := range snap.Rotations[0].Members {
		order = append(order, o.Member.AccountID)
	}
	if !reflect.DeepEqual(order, []string{"anthropic", "anthropic-2", "anthropic-3"}) {
		t.Fatalf("member order = %v", order)
	}
	stale := snap.Rotations[0].Members[1]
	if stale.Status != StatusStale || stale.Sample.FiveHour.Present || !stale.Sample.SevenDay.Present || !stale.Sample.SevenDay.NominalReset {
		t.Fatalf("7d-only stale member = %+v", stale)
	}
	if got := snap.Rotations[0].Members[2]; got.Status != StatusUnavailable || got.Sample != nil {
		t.Fatalf("unavailable member = %+v", got)
	}
	pastReset := snap.Rotations[1].Members[1].Sample
	if !pastReset.FiveHour.ResetsAt.Before(snap.PublishedAt) {
		t.Fatalf("the fixture's past reset was not kept: %+v", pastReset.FiveHour)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Each polled account is in exactly one state each poll
func TestSnapshotFreshnessVectors(t *testing.T) {
	snap, _, _ := loadCanonical(t)
	before, _ := EncodeSnapshot(snap, time.UnixMilli(loadVectors(t).Canonical.NowMs))
	for _, v := range loadVectors(t).Freshness {
		t.Run(v.Name, func(t *testing.T) {
			aged := snap.At(time.UnixMilli(v.NowMs), time.Duration(v.StaleAfterMs)*time.Millisecond)
			for i, p := range []Provider{Anthropic, Codex} {
				want := v.Statuses[string(p)]
				var got []Status
				for j, o := range aged.Rotations[i].Members {
					got = append(got, o.Status)
					orig := snap.Rotations[i].Members[j]
					if !reflect.DeepEqual(o.Sample, orig.Sample) {
						t.Errorf("%s/%s: At changed a sample or its timestamps", p, o.Member.AccountID)
					}
					if o.Member != orig.Member {
						t.Errorf("At reordered or renamed members")
					}
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s statuses = %v, want %v", p, got, want)
				}
			}
			if aged.PublishedAt != snap.PublishedAt || aged.FreshFor != snap.FreshFor {
				t.Errorf("At changed the header")
			}
		})
	}
	after, _ := EncodeSnapshot(snap, time.UnixMilli(loadVectors(t).Canonical.NowMs))
	if !bytes.Equal(before, after) {
		t.Fatal("At mutated the snapshot it was called on")
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Each polled account is in exactly one state each poll
func TestAtNeverPromotesAndCopiesSamples(t *testing.T) {
	snap, _, _ := loadCanonical(t)
	aged := snap.At(time.UnixMilli(1760000000000-1000), 24*time.Hour)
	if aged.Rotations[0].Members[1].Status != StatusStale || aged.Rotations[0].Members[2].Status != StatusUnavailable {
		t.Fatal("At promoted a stale or unavailable reading")
	}
	aged.Rotations[0].Members[0].Sample.FiveHour.Utilization = 1
	aged.Rotations[0].Members[0].Status = StatusUnavailable
	if snap.Rotations[0].Members[0].Sample.FiveHour.Utilization != 42.5 || snap.Rotations[0].Members[0].Status != StatusFresh {
		t.Fatal("the copy shares state with the original")
	}
	if got := snap.At(time.UnixMilli(1760000000000), -time.Hour).Rotations[0].Members[0].Status; got != StatusStale {
		t.Fatalf("a negative local bound counts as zero: %v", got)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#An unusable or unmatched snapshot yields no fresh readings
func TestSnapshotMatchVectors(t *testing.T) {
	snap, _, _ := loadCanonical(t)
	for _, v := range loadVectors(t).Matches {
		t.Run(v.Name, func(t *testing.T) {
			var expected Rotations
			for _, r := range v.Expected {
				expected = append(expected, r.rotation())
			}
			err := snap.Match(expected)
			if v.Match && err != nil {
				t.Fatalf("Match = %v", err)
			}
			if !v.Match && err != ErrRotationMismatch {
				t.Fatalf("Match = %v, want exactly ErrRotationMismatch", err)
			}
		})
	}
}

func TestSnapshotSelectionVectors(t *testing.T) {
	snap, _, _ := loadCanonical(t)
	for _, v := range loadVectors(t).Selections {
		t.Run(v.Name, func(t *testing.T) {
			state, p, account := selectUnique(snap, v.Selector)
			if state != v.Want || p != v.Provider || account != v.AccountID {
				t.Fatalf("selector %q = %s %s %s, want %s %s %s", v.Selector, state, p, account, v.Want, v.Provider, v.AccountID)
			}
		})
	}
}

func TestSnapshotDocumentVectors(t *testing.T) {
	for _, d := range loadVectors(t).Documents {
		t.Run(d.Name, func(t *testing.T) {
			now := time.UnixMilli(d.NowMs)
			snap, err := DecodeSnapshot([]byte(d.Raw), now)
			if d.Accept {
				if err != nil {
					t.Fatalf("DecodeSnapshot = %v, want accepted", err)
				}
				again, err := EncodeSnapshot(snap, now)
				if err != nil || string(again) != d.Raw {
					t.Fatalf("accepted document does not re-encode identically (%v):\n%s\n%s", err, d.Raw, again)
				}
				for _, sel := range d.Selections {
					if state, _, _ := selectUnique(snap, sel.Selector); state != sel.Want {
						t.Errorf("selector %q = %s, want %s", sel.Selector, state, sel.Want)
					}
				}
				return
			}
			want := map[string]error{"invalid": ErrSnapshotInvalid, "version": ErrSnapshotVersion}[d.Class]
			if err != want {
				t.Fatalf("DecodeSnapshot = %v, want exactly %v", err, want)
			}
			if !reflect.DeepEqual(snap, Snapshot{}) {
				t.Fatalf("a rejected document returned data: %+v", snap)
			}
		})
	}
}

func TestSnapshotDocumentVectorsCoverTheRejectionKinds(t *testing.T) {
	// The vectors are shared with the TypeScript reader; the kinds named by the
	// contract must be present as raw text, duplicates included.
	have := map[string]bool{}
	for _, d := range loadVectors(t).Documents {
		have[d.Name] = true
	}
	for _, name := range []string{
		"duplicate-top-level-key", "duplicate-key-in-member", "duplicate-key-in-window", "unknown-top-level-field",
		"unknown-member-field", "percent-over-100", "published-in-the-future", "sample-after-publication",
		"reset-later-than-window-allows", "unavailable-with-sample-time", "version-two", "trailing-json-value",
	} {
		if !have[name] {
			t.Errorf("vector %q is missing", name)
		}
	}
}

func TestEncodeSnapshotRefusesWhatTheDecoderRefuses(t *testing.T) {
	good, _, now := loadCanonical(t)
	mutate := func(f func(s *Snapshot)) Snapshot {
		s := good.At(now, time.Hour) // a deep copy
		f(&s)
		return s
	}
	member := func(s *Snapshot) *Observation { return &s.Rotations[0].Members[0] }
	cases := map[string]Snapshot{
		"zero":                 mutate(func(s *Snapshot) { *s = Snapshot{} }),
		"published in future":  mutate(func(s *Snapshot) { s.PublishedAt = now.Add(time.Second) }),
		"negative fresh-for":   mutate(func(s *Snapshot) { s.FreshFor = -1 }),
		"fresh-for too large":  mutate(func(s *Snapshot) { s.FreshFor = MaxFreshFor + time.Millisecond }),
		"duplicate provider":   mutate(func(s *Snapshot) { s.Rotations[1].Provider = s.Rotations[0].Provider }),
		"no rotations":         mutate(func(s *Snapshot) { s.Rotations = nil }),
		"bad provider label":   mutate(func(s *Snapshot) { s.Rotations[1].Provider = "not a label" }),
		"nil members":          mutate(func(s *Snapshot) { s.Rotations[0].Members = nil }),
		"NaN percent":          mutate(func(s *Snapshot) { member(s).Sample.FiveHour.Utilization = math.NaN() }),
		"Inf percent":          mutate(func(s *Snapshot) { member(s).Sample.FiveHour.Utilization = math.Inf(1) }),
		"percent not clamped":  mutate(func(s *Snapshot) { member(s).Sample.FiveHour.Utilization = 100.0001 }),
		"unavailable sampled":  mutate(func(s *Snapshot) { s.Rotations[0].Members[2].Sample = member(s).Sample }),
		"fresh no sample":      mutate(func(s *Snapshot) { member(s).Sample = nil }),
		"fresh too old":        mutate(func(s *Snapshot) { member(s).Sample.ObservedAt = s.PublishedAt.Add(-s.FreshFor - time.Millisecond) }),
		"sample after publish": mutate(func(s *Snapshot) { member(s).Sample.ObservedAt = s.PublishedAt.Add(time.Millisecond) }),
		"no window":            mutate(func(s *Snapshot) { member(s).Sample.FiveHour, member(s).Sample.SevenDay = Window{}, Window{} }),
		"reset too late": mutate(func(s *Snapshot) {
			member(s).Sample.FiveHour.ResetsAt = member(s).Sample.ObservedAt.Add(FiveHour + time.Millisecond)
		}),
		"zero reset":      mutate(func(s *Snapshot) { member(s).Sample.FiveHour.ResetsAt = time.Time{} }),
		"inexact nominal": mutate(func(s *Snapshot) { member(s).Sample.FiveHour.NominalReset = true }),
		"unknown status":  mutate(func(s *Snapshot) { member(s).Status = "active" }),
		"too many members": mutate(func(s *Snapshot) {
			for i := range 15 {
				s.Rotations[1].Members = append(s.Rotations[1].Members, Observation{Member: MemberID{AccountID: "x" + string(rune('a'+i)), PiProvider: "x" + string(rune('a'+i))}, Status: StatusUnavailable})
			}
		}),
		"repeated selector": mutate(func(s *Snapshot) { s.Rotations[0].Members[1].Member.PiProvider = member(s).Member.PiProvider }),
		"bad label":         mutate(func(s *Snapshot) { member(s).Member.AccountID = "a b" }),
	}
	for name, s := range cases {
		t.Run(name, func(t *testing.T) {
			raw, err := EncodeSnapshot(s, now)
			if err != ErrSnapshotInvalid || raw != nil {
				t.Fatalf("EncodeSnapshot = %q, %v", raw, err)
			}
		})
	}
	if _, err := EncodeSnapshot(good, now); err != nil {
		t.Fatalf("the unmutated snapshot must encode: %v", err)
	}
}

func TestEncodeSnapshotFloorsFreshForToWholeMilliseconds(t *testing.T) {
	good, _, now := loadCanonical(t)
	good.FreshFor = 900_000*time.Millisecond + 999*time.Microsecond
	raw, err := EncodeSnapshot(good, now)
	if err != nil || !strings.Contains(string(raw), `"freshForMs":900000,`) {
		t.Fatalf("%v %s", err, raw)
	}
}

func TestDecodeSnapshotSizeBounds(t *testing.T) {
	_, raw, now := loadCanonical(t)
	pad := append(bytes.Clone(raw), bytes.Repeat([]byte(" "), MaxSnapshotBytes-len(raw))...)
	if len(pad) != MaxSnapshotBytes {
		t.Fatalf("setup: %d", len(pad))
	}
	if _, err := DecodeSnapshot(pad, now); err != nil {
		t.Fatalf("a document of exactly the limit decodes: %v", err)
	}
	if _, err := DecodeSnapshot(append(pad, ' '), now); err != ErrSnapshotInvalid {
		t.Fatalf("one byte over the limit: %v", err)
	}
	deep := bytes.Repeat([]byte("["), 200)
	if _, err := DecodeSnapshot(deep, now); err != ErrSnapshotInvalid {
		t.Fatalf("deep nesting: %v", err)
	}
}

func TestSixteenMemberRotationsFitTheFileBound(t *testing.T) {
	_, _, now := loadCanonical(t)
	var s Snapshot
	s.PublishedAt, s.FreshFor = now, time.Hour
	for i, p := range []Provider{Anthropic, Codex} {
		s.Rotations = append(s.Rotations, RotationObservation{Provider: p, Members: []Observation{}})
		for j := range MaxRotationMembers {
			label := strings.Repeat("m", 120) + string(rune('a'+j))
			s.Rotations[i].Members = append(s.Rotations[i].Members, Observation{Member: MemberID{label, label}, Status: StatusUnavailable})
		}
	}
	raw, err := EncodeSnapshot(s, now)
	if err != nil || len(raw) > MaxSnapshotBytes {
		t.Fatalf("len=%d err=%v", len(raw), err)
	}
	got, err := DecodeSnapshot(raw, now)
	if err != nil || len(got.Rotations[1].Members) != MaxRotationMembers {
		t.Fatalf("decode: %v", err)
	}
	for i := range got.Rotations[0].Members {
		if got.Rotations[0].Members[i].Member != s.Rotations[0].Members[i].Member {
			t.Fatalf("member %d reordered", i)
		}
	}
}

func TestDecodeSnapshotReturnsOnlyTheSentinels(t *testing.T) {
	_, _, now := loadCanonical(t)
	for _, raw := range []string{"", "{", "\x00", `{"version":1,}`, `{"version":1e999}`} {
		_, err := DecodeSnapshot([]byte(raw), now)
		if !errors.Is(err, ErrSnapshotInvalid) || err.Error() != ErrSnapshotInvalid.Error() {
			t.Errorf("%q: err = %v", raw, err)
		}
	}
}

func TestParseStrictBoundsNesting(t *testing.T) {
	nest := func(n int) []byte {
		return []byte(strings.Repeat("[", n) + strings.Repeat("]", n))
	}
	if _, err := parseStrict(nest(maxJSONDepth + 1)); err != nil {
		t.Fatalf("depth %d: %v", maxJSONDepth+1, err)
	}
	if _, err := parseStrict(nest(maxJSONDepth + 2)); err == nil {
		t.Fatalf("depth %d must be refused", maxJSONDepth+2)
	}
}
