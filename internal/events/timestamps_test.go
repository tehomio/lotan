package events

import (
	"testing"
	"time"
)

func TestFormatTS(t *testing.T) {
	tests := []struct {
		name string
		in   time.Time
		want string
	}{
		{
			name: "microsecond fraction preserved",
			in:   mustParseRFC3339Nano(t, "2026-08-11T12:34:56.789012Z"),
			want: "2026-08-11T12:34:56.789012+00:00",
		},
		{
			name: "zero fraction is omitted entirely",
			in:   mustParseRFC3339Nano(t, "2026-08-11T12:34:56.000000Z"),
			want: "2026-08-11T12:34:56+00:00",
		},
		{
			name: "sub-second one-microsecond fraction",
			in:   mustParseRFC3339Nano(t, "2026-08-11T12:34:56.000001Z"),
			want: "2026-08-11T12:34:56.000001+00:00",
		},
		{
			name: "non-UTC instant renders in UTC with +00:00",
			in:   mustParseRFC3339Nano(t, "2026-08-11T17:34:56.500000+05:00"),
			want: "2026-08-11T12:34:56.500000+00:00",
		},
		{
			name: "sub-microsecond nanoseconds are truncated, not rounded",
			in:   mustParseRFC3339Nano(t, "2026-08-11T12:34:56.7890129Z"),
			want: "2026-08-11T12:34:56.789012+00:00",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := FormatTS(tt.in); got != tt.want {
				t.Errorf("FormatTS(%v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func mustParseRFC3339Nano(t *testing.T, s string) time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("parsing fixture time %q: %v", s, err)
	}
	return tm
}

func TestParseTS_RoundTripsFormatTS(t *testing.T) {
	instants := []time.Time{
		mustParseRFC3339Nano(t, "2026-08-11T12:34:56.789012Z"),
		mustParseRFC3339Nano(t, "2026-08-11T12:34:56Z"), // zero-microsecond instant
		mustParseRFC3339Nano(t, "2026-08-11T17:34:56.500000+05:00"),
	}
	for _, want := range instants {
		want = want.UTC().Truncate(time.Microsecond)
		formatted := FormatTS(want)
		got, ok := ParseTS(formatted)
		if !ok {
			t.Fatalf("ParseTS(%q) reported unreadable, want a readable time", formatted)
		}
		if !got.Equal(want) {
			t.Errorf("ParseTS(FormatTS(%v)) = %v, want %v", want, got, want)
		}
	}
}

func TestParseTS_Accepts(t *testing.T) {
	tests := []struct {
		name       string
		in         string
		wantUnixNS int64 // instant to compare against, via a reference parse
		ref        string
	}{
		{"trailing Z, no fraction", "2026-08-11T12:34:56Z", 0, "2026-08-11T12:34:56Z"},
		{"trailing Z with fraction", "2026-08-11T12:34:56.789012Z", 0, "2026-08-11T12:34:56.789012Z"},
		{"explicit +00:00 (FormatTS shape, no fraction)", "2026-08-11T12:34:56+00:00", 0, "2026-08-11T12:34:56Z"},
		{"explicit fraction + offset (FormatTS shape)", "2026-08-11T12:34:56.789012+00:00", 0, "2026-08-11T12:34:56.789012Z"},
		{"non-UTC offset keeps the right instant", "2026-08-11T12:34:56+05:00", 0, "2026-08-11T07:34:56Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseTS(tt.in)
			if !ok {
				t.Fatalf("ParseTS(%q) reported unreadable, want readable", tt.in)
			}
			want := mustParseRFC3339Nano(t, tt.ref)
			if !got.Equal(want) {
				t.Errorf("ParseTS(%q) = %v, want %v", tt.in, got, want)
			}
			if got.Location() != time.UTC {
				t.Errorf("ParseTS(%q) location = %v, want UTC", tt.in, got.Location())
			}
		})
	}
}

func TestParseTS_Rejects(t *testing.T) {
	for _, in := range []string{
		"", "not a time", "2026-13-45T99:99:99", "1754900000",
		"2026-08-11T12:34:56",  // naive
		"2026-08-11",           // date only
		"2026-08-11T12:34:56z", // lowercase z
		"2026-08-11t12:34:56Z", // lowercase t
		"2026-08-11T12:34:05.123456z",
	} {
		t.Run(in, func(t *testing.T) {
			got, ok := ParseTS(in)
			if ok {
				t.Errorf("ParseTS(%q) = (%v, true), want ok=false", in, got)
			}
		})
	}
}
