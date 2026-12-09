package usage

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os/exec"
	"time"
)

// AgyBucket identifies one of the four stock quota windows. The order is
// stable for cache validation, admission and telemetry.
type AgyBucket int

const (
	AgyGeminiFiveHour AgyBucket = iota
	AgyGeminiWeekly
	AgyClaudeFiveHour
	AgyClaudeWeekly
	AgyBucketCount
)

var agyIDs = [AgyBucketCount]string{"gemini-5h", "gemini-weekly", "3p-5h", "3p-weekly"}

func (b AgyBucket) ID() string { return agyIDs[b] }

func (b AgyBucket) Family() string {
	if b < AgyClaudeFiveHour {
		return "gemini"
	}
	return "claude"
}

func (b AgyBucket) Provider() string { return "agy-" + b.Family() }

// AgyReading has a zero ResetAtMs only for a full bucket with no scheduled
// reset. An absent bucket is represented by a missing map entry, not 0% used.
type AgyReading struct {
	Remaining float64 `json:"remainingFraction"`
	ResetAtMs int64   `json:"resetAtMs"`
}

func (r AgyReading) valid() bool {
	return !math.IsNaN(r.Remaining) && r.Remaining >= 0 && r.Remaining <= 1 &&
		r.ResetAtMs >= 0 && r.ResetAtMs <= maxSafeMillis && (r.ResetAtMs != 0 || r.Remaining == 1)
}

// AgySample is independent of the Pi rotation and its publication timestamp.
// Only recognized quota data crosses the subprocess boundary.
type AgySample struct {
	SampledAtMs int64                 `json:"sampledAtMs"`
	Buckets     map[string]AgyReading `json:"buckets"`
}

func (s AgySample) valid(now time.Time) bool {
	if s.SampledAtMs <= 0 || s.SampledAtMs > now.UnixMilli() || len(s.Buckets) == 0 || len(s.Buckets) > int(AgyBucketCount) {
		return false
	}
	count := 0
	for _, id := range agyIDs {
		if r, ok := s.Buckets[id]; ok && r.valid() {
			count++
		}
	}
	return count == len(s.Buckets)
}

var errAgyProbe = errors.New("usage: agy quota probe failed")

// ProbeAgy invokes the stock CLI under the scheduler user's normal login.
// Never return stdout, stderr or subprocess errors to a caller that can log them.
func ProbeAgy(ctx context.Context, executable string) (AgySample, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "usage", "--json")
	cmd.WaitDelay = time.Second
	raw, err := cmd.Output()
	if err != nil {
		return AgySample{}, errAgyProbe
	}
	return parseAgy(raw, time.Now())
}

func parseAgy(raw []byte, now time.Time) (AgySample, error) {
	var envelope struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Groups []struct {
					Buckets []struct {
						ID        string          `json:"id"`
						Remaining json.RawMessage `json:"remaining_fraction"`
						Reset     json.RawMessage `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Status != "SUCCESS" || envelope.Command.Name != "usage" {
		return AgySample{}, errAgyProbe
	}
	s := AgySample{SampledAtMs: now.UnixMilli(), Buckets: make(map[string]AgyReading)}
	seen := make(map[string]bool)
	for _, group := range envelope.Command.Data.Groups {
		for _, bucket := range group.Buckets {
			for _, id := range agyIDs {
				if bucket.ID != id {
					continue
				}
				if seen[id] {
					delete(s.Buckets, id)
					break
				}
				seen[id] = true
				if r, ok := parseAgyReading(bucket.Remaining, bucket.Reset); ok {
					s.Buckets[id] = r
				}
				break
			}
		}
	}
	if len(s.Buckets) == 0 {
		return AgySample{}, errAgyProbe
	}
	return s, nil
}

func parseAgyReading(fraction, resetTime json.RawMessage) (AgyReading, bool) {
	var remaining *float64
	var reset time.Time
	if json.Unmarshal(fraction, &remaining) != nil || remaining == nil || json.Unmarshal(resetTime, &reset) != nil || reset.IsZero() {
		return AgyReading{}, false
	}
	r := AgyReading{Remaining: *remaining, ResetAtMs: reset.UnixMilli()}
	return r, r.valid()
}

func agySampleFromTree(v any) (*AgySample, error) {
	obj, ok := closedObject(v, []string{"sampledAtMs", "buckets"})
	at, atOK := intField(obj, "sampledAtMs")
	buckets, bucketsOK := obj["buckets"].(map[string]any)
	if !ok || !atOK || !bucketsOK {
		return nil, ErrSnapshotInvalid
	}
	sample := &AgySample{SampledAtMs: at, Buckets: make(map[string]AgyReading, len(buckets))}
	for id, v := range buckets {
		row, ok := closedObject(v, []string{"remainingFraction", "resetAtMs"})
		fraction, fractionOK := row["remainingFraction"].(json.Number)
		remaining, err := fraction.Float64()
		reset, resetOK := intField(row, "resetAtMs")
		if !ok || !fractionOK || err != nil || !resetOK {
			return nil, ErrSnapshotInvalid
		}
		sample.Buckets[id] = AgyReading{Remaining: remaining, ResetAtMs: reset}
	}
	return sample, nil
}
