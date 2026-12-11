package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"regexp"
	"strconv"
	"time"
)

// Status is how one member's observation may be read.
type Status string

const (
	// StatusFresh is a reading taken within the snapshot's bound.
	StatusFresh Status = "fresh"
	// StatusStale is a last valid reading carried past its bound, original
	// timestamps untouched: a lower bound on usage, never headroom.
	StatusStale Status = "stale"
	// StatusUnavailable is a member with no valid reading.
	StatusUnavailable Status = "unavailable"
)

// Observation is one member's reading. Sample is nil exactly when Status is
// unavailable.
type Observation struct {
	Member MemberID
	Status Status
	Sample *Sample
}

// RotationObservation is one family's observations in rotation order.
type RotationObservation struct {
	Provider Provider
	Members  []Observation
}

// Snapshot is the v1 interchange: the ordered rotations (at least one, each a
// distinct provider label) with a reading per member. There is no active account in it; a consumer matches its
// live provider selection against the members' PiProvider.
type Snapshot struct {
	PublishedAt time.Time
	// FreshFor is the age past which a fresh reading is read as stale. The
	// wire carries it as whole milliseconds.
	FreshFor    time.Duration
	Rotations   []RotationObservation
	Antigravity *AgySample
}

// Sentinel classes of the snapshot codec and file. Every error leaving the
// codec or the file API is one of these exactly (errors.Is), never a raw
// parser, filesystem or path-bearing error.
var (
	// ErrSnapshotMissing reports no published snapshot.
	ErrSnapshotMissing = errors.New("usage: snapshot missing")
	// ErrSnapshotUnsafe reports a snapshot directory or file that is not a
	// private, same-user, unlinked object.
	ErrSnapshotUnsafe = errors.New("usage: snapshot location unsafe")
	// ErrSnapshotInvalid reports bytes or values that break the v1 contract.
	ErrSnapshotInvalid = errors.New("usage: snapshot invalid")
	// ErrSnapshotVersion reports a well-formed document of another version.
	ErrSnapshotVersion = errors.New("usage: snapshot version unsupported")
	// ErrSnapshotIO reports a read or write failure.
	ErrSnapshotIO = errors.New("usage: snapshot io failure")
	// ErrRotationMismatch reports a snapshot whose rotations are not the
	// expected ones, in provider order, member order and exact pairs.
	ErrRotationMismatch = errors.New("usage: snapshot rotation mismatch")
)

const (
	// SnapshotVersion is the only wire version.
	SnapshotVersion = 1
	// MaxSnapshotBytes bounds the whole file and the codec input.
	MaxSnapshotBytes = 64 << 10
	// MaxFreshFor is the upper bound of FreshFor, from the stale_after_seconds
	// bound.
	MaxFreshFor = 24 * time.Hour
	// maxSafeMillis is the largest integer a JavaScript number holds exactly.
	maxSafeMillis = 1<<53 - 1
	maxJSONDepth  = 8
)

func windowSpan(five bool) time.Duration {
	if five {
		return FiveHour
	}
	return SevenDay
}

// EncodeSnapshot validates s against now and returns its canonical v1 bytes.
// It refuses, with ErrSnapshotInvalid, anything the decoder would refuse.
func EncodeSnapshot(s Snapshot, now time.Time) ([]byte, error) {
	if err := validateSnapshot(s, now); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteString(`{"version":1,"publishedAtMs":`)
	b.WriteString(strconv.FormatInt(s.PublishedAt.UnixMilli(), 10))
	b.WriteString(`,"freshForMs":`)
	b.WriteString(strconv.FormatInt(s.FreshFor.Milliseconds(), 10))
	b.WriteString(`,"rotations":[`)
	for i, rot := range s.Rotations {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"provider":`)
		writeString(&b, string(rot.Provider))
		b.WriteString(`,"members":[`)
		for j, o := range rot.Members {
			if j > 0 {
				b.WriteByte(',')
			}
			encodeObservation(&b, o)
		}
		b.WriteString(`]}`)
	}
	b.WriteByte(']')
	if s.Antigravity != nil {
		raw, err := json.Marshal(s.Antigravity)
		if err != nil {
			return nil, ErrSnapshotInvalid
		}
		b.WriteString(`,"antigravity":`)
		b.Write(raw)
	}
	b.WriteByte('}')
	if b.Len() > MaxSnapshotBytes {
		return nil, ErrSnapshotInvalid
	}
	return b.Bytes(), nil
}

func writeString(b *bytes.Buffer, s string) {
	enc, _ := json.Marshal(s)
	b.Write(enc)
}

func encodeObservation(b *bytes.Buffer, o Observation) {
	b.WriteString(`{"accountId":`)
	writeString(b, o.Member.AccountID)
	b.WriteString(`,"piProvider":`)
	writeString(b, o.Member.PiProvider)
	b.WriteString(`,"status":`)
	writeString(b, string(o.Status))
	if o.Sample == nil {
		b.WriteString(`,"sampledAtMs":null}`)
		return
	}
	b.WriteString(`,"sampledAtMs":`)
	b.WriteString(strconv.FormatInt(o.Sample.ObservedAt.UnixMilli(), 10))
	if o.Sample.FiveHour.Present {
		b.WriteString(`,"fiveHour":`)
		encodeWindow(b, o.Sample.FiveHour)
	}
	if o.Sample.SevenDay.Present {
		b.WriteString(`,"sevenDay":`)
		encodeWindow(b, o.Sample.SevenDay)
	}
	b.WriteByte('}')
}

func encodeWindow(b *bytes.Buffer, w Window) {
	b.WriteString(`{"usedPercent":`)
	b.WriteString(strconv.FormatFloat(w.Utilization, 'f', -1, 64))
	b.WriteString(`,"resetsAtMs":`)
	b.WriteString(strconv.FormatInt(w.ResetsAt.UnixMilli(), 10))
	b.WriteString(`,"nominalReset":`)
	b.WriteString(strconv.FormatBool(w.NominalReset))
	b.WriteByte('}')
}

// validateSnapshot enforces the v1 value rules shared by encoder and decoder.
func validateSnapshot(s Snapshot, now time.Time) error {
	pub := s.PublishedAt.UnixMilli()
	if s.Antigravity != nil && !s.Antigravity.valid(now) {
		return ErrSnapshotInvalid
	}
	if pub <= 0 || pub > maxSafeMillis || pub > now.UnixMilli() {
		return ErrSnapshotInvalid
	}
	fresh := s.FreshFor.Milliseconds()
	if s.FreshFor < 0 || s.FreshFor > MaxFreshFor {
		return ErrSnapshotInvalid
	}
	if len(s.Rotations) == 0 {
		return ErrSnapshotInvalid
	}
	providers := map[Provider]bool{}
	for _, rot := range s.Rotations {
		if providers[rot.Provider] {
			return ErrSnapshotInvalid
		}
		providers[rot.Provider] = true
		if err := validateRotationObservation(rot, pub, fresh); err != nil {
			return err
		}
	}
	return nil
}

// validateRotationObservation checks one family's rows: its provider label,
// bounds, unique labels and each observation.
func validateRotationObservation(rot RotationObservation, pub, fresh int64) error {
	if !validLabel(string(rot.Provider)) || rot.Members == nil || len(rot.Members) > MaxRotationMembers {
		return ErrSnapshotInvalid
	}
	accounts := map[string]bool{}
	selectors := map[string]bool{}
	for _, o := range rot.Members {
		m := o.Member
		if !validLabel(m.AccountID) || !validLabel(m.PiProvider) || accounts[m.AccountID] || selectors[m.PiProvider] {
			return ErrSnapshotInvalid
		}
		accounts[m.AccountID], selectors[m.PiProvider] = true, true
		if err := validateObservation(o, pub, fresh); err != nil {
			return err
		}
	}
	return nil
}

func validateObservation(o Observation, pub, freshMs int64) error {
	switch o.Status {
	case StatusUnavailable:
		if o.Sample != nil {
			return ErrSnapshotInvalid
		}
		return nil
	case StatusFresh, StatusStale:
		return validateSampled(o, pub, freshMs)
	default:
		return ErrSnapshotInvalid
	}
}

// validateSampled checks a fresh or stale row: its sample and windows.
func validateSampled(o Observation, pub, freshMs int64) error {
	if o.Sample == nil {
		return ErrSnapshotInvalid
	}
	sampled := o.Sample.ObservedAt.UnixMilli()
	if sampled <= 0 || sampled > pub {
		return ErrSnapshotInvalid
	}
	if o.Status == StatusFresh && pub-sampled > freshMs {
		return ErrSnapshotInvalid
	}
	if !o.Sample.FiveHour.Present && !o.Sample.SevenDay.Present {
		return ErrSnapshotInvalid
	}
	return validateWindows(o.Sample, sampled)
}

func validateWindows(sample *Sample, sampled int64) error {
	for _, w := range []struct {
		w    Window
		five bool
	}{{sample.FiveHour, true}, {sample.SevenDay, false}} {
		if !w.w.Present {
			continue
		}
		if err := validateWindow(w.w, sampled, windowSpan(w.five).Milliseconds()); err != nil {
			return err
		}
	}
	return nil
}

func validateWindow(w Window, sampled, spanMs int64) error {
	if math.IsNaN(w.Utilization) || math.IsInf(w.Utilization, 0) || w.Utilization < 0 || w.Utilization > 100 {
		return ErrSnapshotInvalid
	}
	reset := w.ResetsAt.UnixMilli()
	if reset <= 0 || reset > maxSafeMillis || reset > sampled+spanMs {
		return ErrSnapshotInvalid
	}
	if w.NominalReset && reset != sampled+spanMs {
		return ErrSnapshotInvalid
	}
	return nil
}

// DecodeSnapshot parses a v1 document. The input is a closed object: exactly
// the version, publishedAtMs, freshForMs and rotations keys, with an optional
// antigravity section. It accepts no unknown,
// missing or duplicate key anywhere, no null except an unavailable member's
// sampledAtMs, and no trailing value. Values are checked against now; the
// returned Snapshot is zero on every error.
func DecodeSnapshot(raw []byte, now time.Time) (Snapshot, error) {
	if len(raw) > MaxSnapshotBytes {
		return Snapshot{}, ErrSnapshotInvalid
	}
	tree, err := parseStrict(raw)
	if err != nil {
		return Snapshot{}, ErrSnapshotInvalid
	}
	top, ok := tree.(map[string]any)
	if !ok {
		return Snapshot{}, ErrSnapshotInvalid
	}
	if v, ok := top["version"].(json.Number); ok {
		if n, isInt := exactInt(v); isInt && n != SnapshotVersion {
			return Snapshot{}, ErrSnapshotVersion
		}
	}
	snap, err := snapshotFromTree(top)
	if err != nil {
		return Snapshot{}, ErrSnapshotInvalid
	}
	if err := validateSnapshot(snap, now); err != nil {
		return Snapshot{}, err
	}
	return snap, nil
}

// parseStrict decodes one JSON value into maps, slices, json.Number, string,
// bool and nil, refusing duplicate object keys, nesting past maxJSONDepth and
// anything after the value.
func parseStrict(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := parseValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrSnapshotInvalid
	}
	return v, nil
}

func parseValue(dec *json.Decoder, depth int) (any, error) {
	if depth > maxJSONDepth {
		return nil, ErrSnapshotInvalid
	}
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil
	}
	if d == '[' {
		return parseArray(dec, depth)
	}
	return parseObject(dec, depth)
}

// parseArray reads the elements and closing bracket of an array whose opening
// bracket was consumed.
func parseArray(dec *json.Decoder, depth int) (any, error) {
	arr := []any{}
	for dec.More() {
		v, err := parseValue(dec, depth+1)
		if err != nil {
			return nil, err
		}
		arr = append(arr, v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return arr, nil
}

// parseObject reads the members and closing brace of an object whose opening
// brace was consumed, refusing a repeated key.
func parseObject(dec *json.Decoder, depth int) (any, error) {
	obj := map[string]any{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := kt.(string)
		if !ok {
			return nil, ErrSnapshotInvalid
		}
		if _, dup := obj[key]; dup {
			return nil, ErrSnapshotInvalid
		}
		v, err := parseValue(dec, depth+1)
		if err != nil {
			return nil, err
		}
		obj[key] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return obj, nil
}

var wholeNumber = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

// exactInt reads n as a non-negative integer written without sign, fraction
// or exponent that a JavaScript number holds exactly.
func exactInt(n json.Number) (int64, bool) {
	if !wholeNumber.MatchString(n.String()) {
		return 0, false
	}
	v, err := strconv.ParseInt(n.String(), 10, 64)
	if err != nil || v > maxSafeMillis {
		return 0, false
	}
	return v, true
}

// closedObject returns obj when its keys are exactly required plus any subset
// of optional.
func closedObject(v any, required []string, optional ...string) (map[string]any, bool) {
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	allowed := map[string]bool{}
	for _, k := range required {
		if _, ok := obj[k]; !ok {
			return nil, false
		}
		allowed[k] = true
	}
	for _, k := range optional {
		allowed[k] = true
	}
	for k := range obj {
		if !allowed[k] {
			return nil, false
		}
	}
	return obj, true
}

func intField(obj map[string]any, key string) (int64, bool) {
	n, ok := obj[key].(json.Number)
	if !ok {
		return 0, false
	}
	return exactInt(n)
}

func snapshotFromTree(top map[string]any) (Snapshot, error) {
	obj, ok := closedObject(top, []string{"version", "publishedAtMs", "freshForMs", "rotations"}, "antigravity")
	if !ok {
		return Snapshot{}, ErrSnapshotInvalid
	}
	snap, rots, err := snapshotHeaderFromTree(obj)
	if err != nil {
		return Snapshot{}, err
	}
	snap.Rotations = make([]RotationObservation, 0, len(rots))
	for _, rv := range rots {
		rot, err := rotationObservationFromTree(rv)
		if err != nil {
			return Snapshot{}, err
		}
		snap.Rotations = append(snap.Rotations, rot)
	}
	if raw, ok := obj["antigravity"]; ok {
		snap.Antigravity, err = agySampleFromTree(raw)
		if err != nil {
			return Snapshot{}, err
		}
	}
	return snap, nil
}

// snapshotHeaderFromTree reads the version and timestamps of a closed
// top-level object and returns its non-empty rotations list.
func snapshotHeaderFromTree(obj map[string]any) (Snapshot, []any, error) {
	if v, ok := intField(obj, "version"); !ok || v != SnapshotVersion {
		return Snapshot{}, nil, ErrSnapshotInvalid
	}
	pub, ok := intField(obj, "publishedAtMs")
	fresh, ok2 := intField(obj, "freshForMs")
	rots, ok3 := obj["rotations"].([]any)
	if !ok || !ok2 || !ok3 || len(rots) == 0 || pub == 0 || fresh > MaxFreshFor.Milliseconds() {
		return Snapshot{}, nil, ErrSnapshotInvalid
	}
	return Snapshot{PublishedAt: time.UnixMilli(pub).UTC(), FreshFor: time.Duration(fresh) * time.Millisecond}, rots, nil
}

func rotationObservationFromTree(v any) (RotationObservation, error) {
	ro, ok := closedObject(v, []string{"provider", "members"})
	if !ok {
		return RotationObservation{}, ErrSnapshotInvalid
	}
	name, _ := ro["provider"].(string)
	want := Provider(name)
	if !validLabel(name) {
		return RotationObservation{}, ErrSnapshotInvalid
	}
	members, ok := ro["members"].([]any)
	if !ok {
		return RotationObservation{}, ErrSnapshotInvalid
	}
	rot := RotationObservation{Provider: want, Members: make([]Observation, 0, len(members))}
	for _, mv := range members {
		o, err := observationFromTree(mv)
		if err != nil {
			return RotationObservation{}, err
		}
		rot.Members = append(rot.Members, o)
	}
	return rot, nil
}

func observationFromTree(v any) (Observation, error) {
	m, ok := closedObject(v, []string{"accountId", "piProvider", "status", "sampledAtMs"}, "fiveHour", "sevenDay")
	if !ok {
		return Observation{}, ErrSnapshotInvalid
	}
	account, ok1 := m["accountId"].(string)
	selector, ok2 := m["piProvider"].(string)
	status, ok3 := m["status"].(string)
	if !ok1 || !ok2 || !ok3 {
		return Observation{}, ErrSnapshotInvalid
	}
	o := Observation{Member: MemberID{AccountID: account, PiProvider: selector}, Status: Status(status)}
	if m["sampledAtMs"] == nil {
		return unavailableFromTree(o, m)
	}
	sampled, ok := intField(m, "sampledAtMs")
	if !ok || sampled == 0 {
		return Observation{}, ErrSnapshotInvalid
	}
	sample, err := sampleFromTree(m, sampled)
	if err != nil {
		return Observation{}, err
	}
	o.Sample = sample
	return o, nil
}

// unavailableFromTree accepts a null sampledAtMs, which is the unavailable
// row's value only; validateSnapshot pairs it with the status and with the
// absence of windows.
func unavailableFromTree(o Observation, m map[string]any) (Observation, error) {
	_, hasFive := m["fiveHour"]
	_, hasSeven := m["sevenDay"]
	if o.Status != StatusUnavailable || hasFive || hasSeven {
		return Observation{}, ErrSnapshotInvalid
	}
	return o, nil
}

// sampleFromTree reads a row's sample: its sampledAtMs and the windows present.
func sampleFromTree(m map[string]any, sampledMs int64) (*Sample, error) {
	sample := &Sample{ObservedAt: time.UnixMilli(sampledMs).UTC()}
	for _, k := range []struct {
		key string
		dst *Window
	}{{"fiveHour", &sample.FiveHour}, {"sevenDay", &sample.SevenDay}} {
		wv, present := m[k.key]
		if !present {
			continue
		}
		w, err := windowFromTree(wv)
		if err != nil {
			return nil, err
		}
		*k.dst = w
	}
	return sample, nil
}

func windowFromTree(v any) (Window, error) {
	m, ok := closedObject(v, []string{"usedPercent", "resetsAtMs", "nominalReset"})
	if !ok {
		return Window{}, ErrSnapshotInvalid
	}
	pct, ok := m["usedPercent"].(json.Number)
	nominal, ok2 := m["nominalReset"].(bool)
	reset, ok3 := intField(m, "resetsAtMs")
	if !ok || !ok2 || !ok3 || reset == 0 {
		return Window{}, ErrSnapshotInvalid
	}
	f, err := strconv.ParseFloat(pct.String(), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return Window{}, ErrSnapshotInvalid
	}
	return Window{Utilization: f, ResetsAt: time.UnixMilli(reset).UTC(), Present: true, NominalReset: nominal}, nil
}

// Match reports whether the snapshot's rotations are exactly expected: the same
// providers in order and, for each, the same members in the same order with
// the same (AccountID, PiProvider) pairs. It returns nil or ErrRotationMismatch.
func (s Snapshot) Match(expected Rotations) error {
	if len(s.Rotations) != len(expected) {
		return ErrRotationMismatch
	}
	for i, rot := range s.Rotations {
		want := expected[i]
		if rot.Provider != want.Provider || len(rot.Members) != len(want.Members) {
			return ErrRotationMismatch
		}
		for j, o := range rot.Members {
			if o.Member != want.Members[j] {
				return ErrRotationMismatch
			}
		}
	}
	return nil
}

// At returns a copy of s read at now. A fresh reading becomes stale once its
// age exceeds the smaller of the snapshot's encoded bound and staleAfter (a
// negative staleAfter counts as zero). Stale and unavailable readings are
// never promoted, and no value or timestamp of a reading is changed.
func (s Snapshot) At(now time.Time, staleAfter time.Duration) Snapshot {
	bound := min(s.FreshFor, max(staleAfter, 0))
	out := s
	if s.Antigravity != nil {
		copy := *s.Antigravity
		copy.Buckets = maps.Clone(copy.Buckets)
		out.Antigravity = &copy
	}
	if s.Rotations != nil {
		out.Rotations = make([]RotationObservation, len(s.Rotations))
	}
	for i, rot := range s.Rotations {
		out.Rotations[i] = RotationObservation{Provider: rot.Provider, Members: make([]Observation, len(rot.Members))}
		if rot.Members == nil {
			out.Rotations[i].Members = nil
		}
		for j, o := range rot.Members {
			c := o
			if o.Sample != nil {
				sample := *o.Sample
				c.Sample = &sample
			}
			if c.Status == StatusFresh && c.Sample != nil && now.Sub(c.Sample.ObservedAt) > bound {
				c.Status = StatusStale
			}
			out.Rotations[i].Members[j] = c
		}
	}
	return out
}
