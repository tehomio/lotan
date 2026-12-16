package budget

import (
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ScreenLimit is what a stalled worker pane's screen says about its
// provider's HTTP 429 standing.
type ScreenLimit int

// The screen limits.
const (
	// ScreenOK is a screen that shows no HTTP 429 error.
	ScreenOK ScreenLimit = iota
	// ScreenRateLimited is a screen that shows an HTTP 429 the harness gave
	// up retrying: a short hold.
	ScreenRateLimited
	// ScreenAllowanceExhausted is a screen that shows a 429 for a spent
	// periodic (monthly) allowance, such as Google AI Ultra's third-party
	// app allowance. No reset time is published, so the hold is long.
	ScreenAllowanceExhausted
)

// The provider-hold ledgers, beside the API backoff ledger in
// <stateDir>/budget/. Unlike that one they are kept in every billing mode.
const (
	AllowanceHoldFileName = "provider-allowance-hold.json"
	RateLimitHoldFileName = "provider-429-hold.json"
)

// The provider-hold windows. An exhausted allowance publishes no reset time,
// so its hold starts at hours and doubles on each re-detection (one probing
// pane per expired window); a plain 429 that stalled a pane holds minutes.
const (
	AllowanceHoldBase = 6 * time.Hour
	AllowanceHoldMax  = 48 * time.Hour
	RateLimitHoldBase = 5 * time.Minute
	RateLimitHoldMax  = time.Hour
)

var (
	// screenError429 is a harness error line for HTTP 429 ("Error: 429 ...",
	// "error 429"), matched on the screen with every whitespace removed so a
	// line the pane wrapped still matches.
	screenError429 = regexp.MustCompile(`error:?429`)
	// screenAllowance is the spent-allowance wording after it.
	screenAllowance = regexp.MustCompile(`error:?429.{0,200}?(monthly|allowance)`)
	whitespace      = regexp.MustCompile(`\s+`)
)

// ClassifyScreen reads a worker pane's screen for a harness HTTP 429 error.
// Matching ignores case and whitespace (a long error line wraps at the pane
// width).
func ClassifyScreen(screen string) ScreenLimit {
	compact := whitespace.ReplaceAllString(strings.ToLower(screen), "")
	switch {
	case screenAllowance.MatchString(compact):
		return ScreenAllowanceExhausted
	case screenError429.MatchString(compact):
		return ScreenRateLimited
	}
	return ScreenOK
}

// NewAllowanceHold is stateDir's ledger of providers whose periodic
// allowance a worker pane reported spent.
func NewAllowanceHold(stateDir string) *Backoff {
	return &Backoff{Path: filepath.Join(stateDir, "budget", AllowanceHoldFileName), Base: AllowanceHoldBase, Max: AllowanceHoldMax}
}

// NewRateLimitHold is stateDir's ledger of providers whose HTTP 429 stalled
// a worker pane.
func NewRateLimitHold(stateDir string) *Backoff {
	return &Backoff{Path: filepath.Join(stateDir, "budget", RateLimitHoldFileName), Base: RateLimitHoldBase, Max: RateLimitHoldMax}
}
