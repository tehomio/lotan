package budget

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// BackoffFileName is the backoff ledger's name inside <stateDir>/budget/. The
// ledger deliberately lives outside <stateDir>/usage/, which API billing mode
// never creates.
const BackoffFileName = "api-backoff.json"

// RateLimitedReason is the reason a worker.finished or worker.failed carries
// (data "reason", or data "rate_limited": true) when the agent exited on an
// HTTP 429.
const RateLimitedReason = "rate_limited"

// seenCap bounds the exits remembered as already counted.
const seenCap = 512

// jitterFraction is the share of a window jitter may shave off, so a window
// never exceeds its ceiling.
const jitterFraction = 0.2

// Exit is how one worker exit bears on a provider's backoff.
type Exit int

// The exits.
const (
	// ExitOther is any exit that neither counts nor clears the backoff.
	ExitOther Exit = iota
	// ExitRateLimited is an exit on HTTP 429.
	ExitRateLimited
	// ExitClean is a completed exit (code 0, not rate limited).
	ExitClean
)

// Classify reads a worker.finished or worker.failed record. Other events are
// ExitOther.
func Classify(r events.Event) Exit {
	if r.Event != events.WorkerFinished && r.Event != events.WorkerFailed {
		return ExitOther
	}
	if reason, _ := r.Data["reason"].(string); reason == RateLimitedReason {
		return ExitRateLimited
	}
	if limited, _ := r.Data["rate_limited"].(bool); limited {
		return ExitRateLimited
	}
	if code, ok := events.IntValue(r.Data["exit_code"]); ok && code == 0 && r.Event == events.WorkerFinished {
		return ExitClean
	}
	return ExitOther
}

// ProviderBackoff is one provider's standing.
type ProviderBackoff struct {
	// Consecutive is the rate-limited exits since the last clean one.
	Consecutive int `json:"consecutive"`
	// Until is when the provider is open to new spawns again.
	Until time.Time `json:"until"`
}

type ledger struct {
	Providers map[string]ProviderBackoff `json:"providers"`
	// Seen holds the exits already counted ("<run>/<spawn>"), oldest first.
	Seen []string `json:"seen"`
}

// Backoff is the per-provider HTTP 429 backoff ledger at Path. Windows grow
// as min(Base * 2^(n-1), Max) for the n-th consecutive rate-limited exit, less
// up to 20% jitter, and clear on a clean exit.
type Backoff struct {
	Path string
	Base time.Duration
	Max  time.Duration
	// Jitter returns a value in [0, 1); nil uses math/rand.
	Jitter func() float64
}

// NewBackoff is the ledger for stateDir with the window bounds in seconds.
func NewBackoff(stateDir string, baseSeconds, maxSeconds float64) *Backoff {
	return &Backoff{
		Path: filepath.Join(stateDir, "budget", BackoffFileName),
		Base: time.Duration(baseSeconds * float64(time.Second)),
		Max:  time.Duration(maxSeconds * float64(time.Second)),
	}
}

func (b *Backoff) load() (ledger, error) {
	var l ledger
	body, err := os.ReadFile(b.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return ledger{Providers: map[string]ProviderBackoff{}}, nil
	}
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(body, &l); err != nil {
		// A corrupt ledger forgets its history rather than wedging the fleet.
		return ledger{Providers: map[string]ProviderBackoff{}}, nil
	}
	if l.Providers == nil {
		l.Providers = map[string]ProviderBackoff{}
	}
	return l, nil
}

func (b *Backoff) save(l ledger) error {
	if len(l.Seen) > seenCap {
		l.Seen = l.Seen[len(l.Seen)-seenCap:]
	}
	if err := os.MkdirAll(filepath.Dir(b.Path), 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(b.Path), "."+BackoffFileName+"-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(append(body, '\n'))
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr, os.Chmod(name, 0o600)); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, b.Path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// Outcome is what Observe did with one exit.
type Outcome struct {
	// Counted is true when the exit was new to the ledger.
	Counted bool
	// RateLimited is true when it extended the provider's backoff; the rest
	// describes the new standing.
	RateLimited bool
	Consecutive int
	Window      time.Duration
	Until       time.Time
}

// Observe folds one worker exit of provider, identified by key (a run and
// spawn pair) and stamped at, into the ledger. An exit seen before is ignored,
// so a journal can be rescanned every tick. A rate-limited exit extends the
// provider's backoff; a clean one clears it; any other changes nothing. A
// previous backoff that expired more than Max ago is stale and counts from
// zero.
func (b *Backoff) Observe(provider, key string, exit Exit, at time.Time) (Outcome, error) {
	l, err := b.load()
	if err != nil {
		return Outcome{}, err
	}
	for _, seen := range l.Seen {
		if seen == key {
			return Outcome{}, nil
		}
	}
	l.Seen = append(l.Seen, key)
	out := Outcome{Counted: true}
	switch exit {
	case ExitClean:
		delete(l.Providers, provider)
	case ExitRateLimited:
		st := l.Providers[provider]
		if !st.Until.IsZero() && at.Sub(st.Until) > b.Max {
			st = ProviderBackoff{}
		}
		st.Consecutive++
		window := b.window(st.Consecutive)
		if until := at.Add(window); until.After(st.Until) {
			st.Until = until
		}
		l.Providers[provider] = st
		out = Outcome{Counted: true, RateLimited: true, Consecutive: st.Consecutive, Window: window, Until: st.Until}
	}
	return out, b.save(l)
}

// window is min(Base * 2^(n-1), Max) less jitter.
func (b *Backoff) window(consecutive int) time.Duration {
	exp := math.Min(float64(consecutive-1), 62)
	w := math.Min(float64(b.Base)*math.Pow(2, exp), float64(b.Max))
	jitter := rand.Float64
	if b.Jitter != nil {
		jitter = b.Jitter
	}
	return time.Duration(w * (1 - jitterFraction*jitter()))
}

// Held reports whether provider is still inside a backoff window at now, and
// when it ends.
func (b *Backoff) Held(provider string, now time.Time) (time.Time, bool, error) {
	l, err := b.load()
	if err != nil {
		return time.Time{}, false, err
	}
	st, ok := l.Providers[provider]
	if !ok || !now.Before(st.Until) {
		return time.Time{}, false, nil
	}
	return st.Until, true, nil
}

// String names the standing for a report line.
func (o Outcome) String() string {
	return fmt.Sprintf("%d consecutive rate-limited exit(s); held %s until %s",
		o.Consecutive, o.Window.Round(time.Second), o.Until.UTC().Format(time.RFC3339))
}
