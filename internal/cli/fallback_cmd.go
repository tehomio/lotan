// The `fallback` subcommand: inspect and toggle the google-ai-ultra -> agy
// fallback latch, and the status-side rendering of that latch.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/term"
	usagepkg "github.com/tehomio/lotan/internal/usage"
)

const (
	fallbackSubcommand = "fallback"

	fallbackVerbStatus = "status"
	fallbackVerbOn     = "on"
	fallbackVerbOff    = "off"
	fallbackVerbClear  = "clear"
)

// fallbackNow is the wall-clock test seam. The agy-on-PATH probe (agyOnPath)
// is shared with the conductor wiring in conduct.go.
var fallbackNow = time.Now

// agyFallbackPayload is the latch as `fallback --json` and `status --json`
// report it. Active is the latch itself; Effective is whether the fallback
// would engage on a conductor rotation (see agyFallbackEffective).
type agyFallbackPayload struct {
	Active       bool   `json:"active"`
	Effective    bool   `json:"effective"`
	Mode         string `json:"mode"`
	Forced       bool   `json:"forced"`
	AgyAvailable bool   `json:"agy_available"`
	Source       string `json:"source"`
	Reason       string `json:"reason"`
	LatchedAt    string `json:"latched_at"`
	ExpiresAt    string `json:"expires_at"`
	Recent429    int    `json:"recent_429"`
	Note         string `json:"note"`
	// EffectiveReason names why an active or forced fallback is not effective
	// (see agyFallbackEffectiveReason); empty when effective or inactive.
	EffectiveReason string `json:"effective_reason,omitempty"`
}

// agyFallbackConfigured reports whether the usage section can engage the
// fallback at all: subscription billing, google-ai-ultra among the auth keys,
// and a policy other than "off".
func agyFallbackConfigured(u config.Usage) bool {
	return !u.APIMode() && slices.Contains(u.AuthKeys, events.ProviderGoogleAIUltra) && u.AgyFallback != config.UsageAgyFallbackOff
}

// agyFallbackMode is the configured policy, "auto" when the section is zero.
func agyFallbackMode(u config.Usage) string {
	if u.AgyFallback == "" {
		return config.UsageAgyFallbackAuto
	}
	return u.AgyFallback
}

// agyFallbackEffectiveReason is the deterministic token and human explanation
// for an active or forced fallback that would not engage, checked in priority
// order: API billing, policy off, provider unconfigured (outside a repo the
// explanation names --repo), agy missing.
func agyFallbackEffectiveReason(u config.Usage, outsideRepo, agyAvailable bool) string {
	switch {
	case u.APIMode():
		return "api-billing-mode"
	case u.AgyFallback == config.UsageAgyFallbackOff:
		return "policy-off"
	case !slices.Contains(u.AuthKeys, events.ProviderGoogleAIUltra) && outsideRepo:
		return "outside-repo-unconfigured"
	case !slices.Contains(u.AuthKeys, events.ProviderGoogleAIUltra):
		return "provider-unconfigured"
	case !agyAvailable:
		return "agy-unavailable"
	}
	return ""
}

// agyFallbackReasonText is the human explanation for an EffectiveReason token.
func agyFallbackReasonText(token string) string {
	switch token {
	case "api-billing-mode":
		return "API billing mode"
	case "policy-off":
		return `[usage] agy_fallback = "off"`
	case "outside-repo-unconfigured":
		return "google-ai-ultra not in [usage] auth_keys for this directory; pass --repo <target>"
	case "provider-unconfigured":
		return "google-ai-ultra not in [usage] auth_keys"
	case "agy-unavailable":
		return "agy binary not on PATH"
	}
	return token
}

// newAgyFallbackPayload folds the latch at now and the usage section into the
// reported document. A latch that failed to read is inactive (fail closed).
// outsideRepo is true when the directory is not inside a Git repository.
func newAgyFallbackPayload(u config.Usage, state usagepkg.AgyFallbackState, now time.Time, agyAvailable, outsideRepo bool) agyFallbackPayload {
	mode := agyFallbackMode(u)
	p := agyFallbackPayload{
		Active: state.IsActive(now), Mode: mode, Forced: mode == config.UsageAgyFallbackForce,
		AgyAvailable: agyAvailable, Recent429: len(state.Recent429Ms), Note: state.Note,
	}
	if p.Active {
		p.Source, p.Reason = state.Source, state.Reason
	}
	if state.LatchedAtMs > 0 {
		p.LatchedAt = time.UnixMilli(state.LatchedAtMs).UTC().Format(time.RFC3339)
	}
	if state.ExpiresAtMs > 0 {
		p.ExpiresAt = time.UnixMilli(state.ExpiresAtMs).UTC().Format(time.RFC3339)
	}
	p.Effective = agyFallbackConfigured(u) && agyAvailable && (p.Forced || p.Active)
	if (p.Active || p.Forced) && !p.Effective {
		p.EffectiveReason = agyFallbackEffectiveReason(u, outsideRepo, agyAvailable)
	}
	return p
}

// readAgyFallbackPayload reads the latch under layout-resolved path; an
// unreadable or invalid file reads as inactive.
func readAgyFallbackPayload(u config.Usage, path string, outsideRepo bool) agyFallbackPayload {
	state, _ := usagepkg.ReadAgyFallback(path)
	return newAgyFallbackPayload(u, state, fallbackNow(), agyOnPath(), outsideRepo)
}

// statusAgyFallback is the `agy_fallback` section of status: non-nil only in
// subscription mode with google-ai-ultra configured and the fallback active or
// forced, so every other status document is unchanged.
func statusAgyFallback(cfg config.Config) *agyFallbackPayload {
	if !agyFallbackConfigured(cfg.Usage) {
		return nil
	}
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		return nil
	}
	p := readAgyFallbackPayload(cfg.Usage, layout.AgyFallbackPath, layout.GitCommonDir == "")
	if !p.Active && !p.Forced {
		return nil
	}
	return &p
}

// agyFallbackLine is status's one-line statement of an active or forced fallback.
func agyFallbackLine(p agyFallbackPayload) string {
	var line string
	switch {
	case p.Forced:
		line = "agy fallback: forced"
	case p.Source == usagepkg.AgyFallbackSourceManual:
		line = "agy fallback: active (manual)"
	default:
		detail := p.Source + ", " + p.Reason
		if p.ExpiresAt != "" {
			detail += ", resets " + p.ExpiresAt
		}
		line = "agy fallback: active (" + detail + ")"
	}
	if !p.AgyAvailable {
		line += " [agy not on PATH]"
	}
	return line
}

func runFallbackSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	note := ""
	fs := newSubcommandFlags(fallbackSubcommand)
	fs.BoolVar(&asJSON, "json", opts.json, "print the JSON document")
	fs.StringVar(&note, "note", "", "why (with on)")
	if code, ok := parseSubcommand(fs, argv, fallbackUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(fs, 1, fallbackUsage, stderr); !ok {
		return code
	}
	verb := fallbackVerbStatus
	if len(fs.Args()) == 1 {
		verb = fs.Args()[0]
	}
	switch verb {
	case fallbackVerbStatus, fallbackVerbOn, fallbackVerbOff, fallbackVerbClear:
	default:
		scrubbedPrintf(stderr, "%s: unknown fallback verb %q (want status, on, off or clear)\n", config.Program, verb)
		fallbackUsage(stderr)
		return exitUsage
	}
	if fs.Changed("note") && verb != fallbackVerbOn {
		scrubbedPrintf(stderr, "%s: --note applies to `fallback on` only\n", config.Program)
		fallbackUsage(stderr)
		return exitUsage
	}
	cfg, layout, err := resolveConfigWithLayout(opts, config.LoadOptions{})
	if err != nil {
		return admissionError(stderr, err)
	}
	path := layout.AgyFallbackPath
	switch verb {
	case fallbackVerbOn:
		if _, err := usagepkg.SetAgyFallbackManual(path, fallbackNow(), note); err != nil {
			return admissionError(stderr, err)
		}
	case fallbackVerbOff, fallbackVerbClear:
		if err := usagepkg.ClearAgyFallback(path); err != nil {
			return admissionError(stderr, err)
		}
	}
	payload := readAgyFallbackPayload(cfg.Usage, path, layout.GitCommonDir == "")
	emitTo(stdout, stderr, payload, term.ScrubTerminalText(renderAgyFallback(payload)), asJSON)
	return exitOK
}

// renderAgyFallback is the `fallback` command's plain-text report.
func renderAgyFallback(p agyFallbackPayload) string {
	state := "inactive"
	switch {
	case p.Active && p.Source == usagepkg.AgyFallbackSourceManual:
		state = "active (manual)"
	case p.Active:
		state = "active (" + p.Source + ", " + p.Reason + ")"
	}
	effective := strconv.FormatBool(p.Effective)
	if p.EffectiveReason != "" {
		effective += " (" + agyFallbackReasonText(p.EffectiveReason) + ")"
	}
	lines := []string{
		"agy fallback: " + state,
		"  effective: " + effective,
		"  mode: " + p.Mode,
		"  agy available: " + strconv.FormatBool(p.AgyAvailable),
	}
	if p.LatchedAt != "" {
		lines = append(lines, "  latched: "+p.LatchedAt)
	}
	if p.ExpiresAt != "" {
		lines = append(lines, "  resets: "+p.ExpiresAt)
	}
	lines = append(lines, fmt.Sprintf("  recent 429s: %d", p.Recent429))
	if p.Note != "" {
		lines = append(lines, "  note: "+strings.TrimSpace(p.Note))
	}
	return strings.Join(lines, "\n")
}

func fallbackUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` [options] fallback [status|on|off|clear] [--note TEXT] [--json]

Inspect or toggle the google-ai-ultra -> Claude + agy fallback latch kept in
~/.lotan/agy-fallback.json.

  status  report the effective state, config mode and latch (default; read-only)
  on      latch the fallback on by hand; it lasts until cleared
  off     clear any auto or manual latch (alias: clear)
  clear   same as off

options:
  --note TEXT  why the latch was set (with on)
  --json       print the JSON document
`); err != nil {
		return
	}
}
