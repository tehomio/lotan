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

// screenTailLines is how many non-empty lines at the bottom of a screen are
// read for the pane's own harness error. A harness that gives up on a 429
// prints the error and waits at its prompt, so its error sits just above the
// prompt box and footer; a 429 higher up is earlier output (a tool result, a
// subagent's report, a quoted doc), not this pane's provider failing.
const screenTailLines = 10

// screenErrorText is how much compacted text after the last 429 error is
// read as that error's message: enough for the wrapped allowance message,
// short of most of the prompt box and footer below it.
const screenErrorText = 200

var (
	// screenError429 is a harness error line for HTTP 429 ("Error: 429 ...",
	// "error 429"), matched on the screen tail with every whitespace removed
	// so a line the pane wrapped still matches.
	screenError429 = regexp.MustCompile(`error:?429`)
	// screenAllowance is the spent-allowance wording in that error's text.
	screenAllowance = regexp.MustCompile(`monthly|allowance`)
	whitespace      = regexp.MustCompile(`\s+`)
)

// The provider families an allowance 429's text can name, and the words
// naming each. A provider key belongs to the family whose words it contains
// ("agy-" keys are Antigravity, billed by Google AI Ultra).
var vendorFamilies = []struct {
	family   string
	message  []string
	provider []string
}{
	{"google", []string{"google", "gemini", "antigravity"}, []string{"google", "gemini", "agy"}},
	{"openai", []string{"openai", "chatgpt", "codex"}, []string{"openai", "codex"}},
	{"anthropic", []string{"anthropic", "claude"}, []string{"anthropic", "claude"}},
}

// providerFamily is provider's vendor family, or "" when unknown.
func providerFamily(provider string) string {
	p := strings.ToLower(provider)
	for _, v := range vendorFamilies {
		for _, w := range v.provider {
			if strings.Contains(p, w) {
				return v.family
			}
		}
	}
	return ""
}

// namedVendor is the family of the vendor text names first, or "" when it
// names none. The first one is the error's own; later ones may be the prompt
// footer's model name.
func namedVendor(text string) string {
	first, family := len(text), ""
	for _, v := range vendorFamilies {
		for _, w := range v.message {
			if i := strings.Index(text, w); i >= 0 && i < first {
				first, family = i, v.family
			}
		}
	}
	return family
}

// ClassifyScreen reads a worker pane's screen for its own harness's HTTP 429
// error on provider. Only the last 429 error in the last few non-empty lines
// counts (screenTailLines): earlier output is not the pane's own failure.
// An allowance 429 is the pane's own only when the vendor its text names
// first is provider's family (or it names none, or provider's family is
// unknown); one naming another vendor is a cross-family subagent's and
// counts as ScreenOK, so it never holds the pane's provider. Matching ignores
// case and whitespace (a long error line wraps at the pane width).
func ClassifyScreen(screen, provider string) ScreenLimit {
	tail := compactTail(screen)
	all := screenError429.FindAllStringIndex(tail, -1)
	if all == nil {
		return ScreenOK
	}
	text := tail[all[len(all)-1][1]:]
	if len(text) > screenErrorText {
		text = text[:screenErrorText]
	}
	if !screenAllowance.MatchString(text) {
		return ScreenRateLimited
	}
	if named, family := namedVendor(text), providerFamily(provider); named != "" && family != "" && named != family {
		return ScreenOK
	}
	return ScreenAllowanceExhausted
}

// compactTail is screen's last screenTailLines non-empty lines, lower-cased
// and with every whitespace removed.
func compactTail(screen string) string {
	lines := strings.Split(screen, "\n")
	var tail []string
	for i := len(lines) - 1; i >= 0 && len(tail) < screenTailLines; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			tail = append(tail, lines[i])
		}
	}
	var b strings.Builder
	for i := len(tail) - 1; i >= 0; i-- {
		b.WriteString(tail[i])
	}
	return whitespace.ReplaceAllString(strings.ToLower(b.String()), "")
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
