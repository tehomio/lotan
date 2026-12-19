// Package config holds shachar's configuration: its
// validators, its config types and its TOML/env decode layering.
//
// THIS FILE (validate.go) owns exactly: MaxSleepSeconds, RequireSleepSeconds,
// RequireComparableSeconds, RequireSessionName, RequireSliceName,
// RequireMemorySize, IsZeroSize, RequireUsablePatterns, isFinite, and the
// unexported memorySizePattern / sliceNamePattern / sessionNamePattern. The
// config TYPES and the TOML/env/CLI layering machinery live in types.go,
// decode.go and load.go, and are NOT declared here. Keep the split: nothing
// else belongs in this file, and nothing in this file's outputs should be
// redeclared elsewhere.
//
// The doc comments below explain WHY each refusal exists, not just what the
// checks do.
package config

import (
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
)

// MaxSleepSeconds is the upper bound past which a "finite, non-negative"
// value is still not a sane sleep interval. A sleep takes its argument as
// nanoseconds in a 64-bit integer, so anything at or above 2**63-1 ns
// (~9_223_372_036.85s, ~292 years) overflows — but every finite value below
// that actually SLEEPS, for however many real years it names. That gap is
// worse than a value that fails loudly: the pane never comes back,
// and it never says why — the exact "still looks alive" failure the stall
// check exists to catch, self-inflicted by the loop's own poll rather than
// a frozen agent. A poll or stall interval has no legitimate use past
// minutes, so one day is two-plus orders of magnitude of headroom and sits
// nowhere near either failure threshold: a fat-fingered extra zero or two
// is refused here long before it could overflow or hang.
const MaxSleepSeconds = 86_400.0 // one day

// RequireSleepSeconds refuses a value that is not a sane sleep interval:
// non-finite (NaN or +/-Inf), negative, or over MaxSleepSeconds. On success
// it returns value unchanged.
//
// Public — unlike a check folded into a private loader function — because
// `--interval` never passes through the config layers at all: a later PR's
// CLI calls this directly with its own label, so a check that lived only
// inside the loader would leave that entry point wide open.
//
// Finiteness, not just a sign test: NaN and +/-Inf are all valid TOML float
// literals (and all parse fine as CLI floats), and all slip past a `< 0`
// comparison — every comparison with NaN is false, and +Inf really is
// positive — yet a sleep primitive refuses them just as loudly as a
// negative. isFinite (below) is this package's one spelling of that guard.
//
// Finiteness and sign are not enough on their own, though: a huge-but-finite
// value (a stray digit on a typo'd poll_interval_seconds) is not caught by
// either test, and does not fail — it sleeps for real, for however long
// the number says. See MaxSleepSeconds for why the upper bound sits where
// it does.
//
// RequireSleepSeconds and RequireComparableSeconds are separate functions ON
// PURPOSE, applied to DIFFERENT KEYS — see RequireComparableSeconds's doc
// comment for the mapping and the reason for the split.
func RequireSleepSeconds(value float64, label string) (float64, error) {
	if !isFinite(value) || value < 0 {
		return 0, errs.Configf("%s must be a finite, non-negative number of seconds", label)
	}
	if value > MaxSleepSeconds {
		return 0, errs.Configf("%s must be at most %g seconds, not %v", label, MaxSleepSeconds, value)
	}
	return value, nil
}

// RequireComparableSeconds refuses a grace value that cannot be compared
// against a measured duration: non-finite (NaN or +/-Inf). Sign is
// deliberately NOT checked — see below.
//
// This is the sibling of RequireSleepSeconds, and the two are applied to
// DIFFERENT KEYS on purpose — list the mapping so a reader can check it:
//
//	RequireSleepSeconds:      poll_interval_seconds, stall.settle_seconds,
//	                          compact.settle_poll_seconds,
//	                          compact.settle_timeout_seconds,
//	                          usage.poll_seconds
//	RequireComparableSeconds: stall.grace_seconds,
//	                          stall.first_report_grace_seconds,
//	                          guardrails.dead_worker_grace_seconds,
//	                          compact.cooldown_seconds,
//	                          refresh.interval_seconds,
//	                          refresh.main_sync_timeout_seconds,
//	                          tracker.commit_interval_seconds,
//	                          usage.stale_after_seconds,
//	                          usage.handoff_grace_seconds
//
// The comparable keys are only ever COMPARED, never slept on, so they
// cannot crash a tick — they do something quieter and worse. `quiet < nan`
// is false for every run, so a NaN grace stops holding anything back and
// turns an act meant for a quiet run loose on the whole fleet; +Inf errs the
// other way and never elapses.
//
// Sign is deliberately NOT checked: on every key above except the two
// usage.* ones, 0 is a documented off switch and a negative reads as the
// same thing. The usage.* keys are not off switches, but a negative still
// reads as 0 there: usage.stale_after_seconds = 0 keeps no sample past a
// failed poll, and usage.handoff_grace_seconds = 0 forces a pane on the tick
// after it was asked. (usage.poll_seconds additionally refuses 0 in validateUsage, since a zero
// interval would spin.)
func RequireComparableSeconds(value float64, label string) (float64, error) {
	if !isFinite(value) {
		return 0, errs.Configf("%s must be a finite number of seconds", label)
	}
	return value, nil
}

// memorySizePattern is what systemd-run's MemoryHigh=/MemoryMax=/
// MemorySwapMax= accept: a bare byte count, an optional K/M/G/T suffix, or
// the literal "max"/"infinity".
//
// The explicit ^...$ anchors here are required: Go's regexp.MatchString is a
// SEARCH, not a full match — without ^...$ this would accept "junk8Gjunk" as
// a valid size. Losing an anchor is exactly the kind of slip that silently
// widens a validator, so it is called out here rather than left implicit.
//
// [0-9], not \d: in some regexp engines \d is Unicode-aware and also matches
// non-ASCII decimal digits (fullwidth "１G", Arabic-Indic "٨G", and friends);
// those would match and then reach systemd-run, which rejects the property
// while the spawn itself still succeeds — a pane running with no memory
// limit and no error. Go's \d is ASCII-only by default, so that class would
// be refused either way here; [0-9] is kept anyway because it states the
// intent at the point of decision and does not depend on a regexp flag
// nobody will re-check. The fullwidth and Arabic-Indic cases are tested
// regardless — the property must hold, not just the spelling.
var memorySizePattern = regexp.MustCompile(`^(?:max|infinity|[0-9]+(?:\.[0-9]+)?[KMGTkmgt]?)$`)

// RequireMemorySize refuses a non-empty value memorySizePattern does not
// accept. Empty is always allowed ("not requested").
//
// consequence is appended to the refusal so the message names what actually
// happens downstream. Two call sites in the sibling load.go pass
// different text — worker limits vs. the fleet slice — which is exactly why
// it is a parameter here rather than baked into this one message: it is
// what lets one validator serve both without losing either message.
//
// This does NOT check for zero — see IsZeroSize. The per-key zero policy
// (refused on worker.limits.memory_high/memory_max and fleet.memory_high,
// accepted on both memory_swap_max keys) is applied by the callers in
// load.go, not here.
func RequireMemorySize(value, label, consequence string) error {
	if value == "" {
		return nil
	}
	if !memorySizePattern.MatchString(value) {
		return errs.Configf(
			"%s must be a systemd size ('8G', '512M', '0', 'max') or empty, not %q — %s",
			label, value, consequence,
		)
	}
	return nil
}

// IsZeroSize reports whether value — assumed to already match
// memorySizePattern — denotes zero bytes.
//
// NOT value == "0": the pattern also accepts "0.0", "0G" and "00", which
// systemd reads as the same zero. Checking the NUMBER rather than the
// SPELLING means the refusal cannot be stepped around by adding a suffix.
func IsZeroSize(value string) bool {
	number := strings.TrimRight(value, "KMGTkmgt")
	parsed, err := strconv.ParseFloat(number, 64)
	if err != nil {
		return false
	}
	return parsed == 0.0
}

// sliceNamePattern is what a systemd unit name component accepts, per
// systemd.unit(5), MINUS a leading '-' or '.'. This is the sharpest refusal in this
// file, so the reasoning is given in full:
//
// systemd.unit(5)'s own character set admits a leading '-', but the name is
// rendered as a SEPARATE argv word (`systemctl --user set-property
// --runtime <name>.slice ...`), so slice = "-Hevil.example.com" is parsed by
// systemctl as --host, and the whole command is aimed over SSH at a host a
// config file named. Anchoring the first character closes that and costs
// nothing real: a slice whose name starts with '-' or '.' was never usable.
var sliceNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// sessionNamePattern is the same shape, for the same reason, as
// sliceNamePattern: a zellij session name is also rendered as its own argv
// word (`zellij --session <name> action ...`), so a leading '-' would
// re-flag every zellij call this process makes.
var sessionNamePattern = sliceNamePattern

// RequireSliceName refuses a value that does not match sliceNamePattern —
// the PATTERN CHECK ONLY. Unlike RequireSessionName, empty is refused here:
// fleet.slice is checked with the bare pattern, and "" does not
// match it. The separate ".slice"-suffix refusal (fleet.slice must not
// already carry the suffix consumers append) is specific to that one key
// and stays with its builder in load.go.
func RequireSliceName(value, label string) error {
	if sliceNamePattern.MatchString(value) {
		return nil
	}
	return errs.Configf(
		"%s must match %q, not %q — it is a systemd unit name component, "+
			"rendered as its own argv word by `systemctl --user set-property "+
			"--runtime <name>.slice ...`, so a name starting with '-' would be "+
			"read as a flag instead of a name",
		label, sliceNamePattern.String(), value,
	)
}

// RequireSessionName refuses a multiplexer session name that would not survive
// being an argv word. source names where the value came from (a flag, a config
// key or an environment variable) so the refusal points at the thing an
// operator can edit.
// An empty session is always fine — it means "whatever session the
// environment already puts this process in" (the single-fleet shape), and
// reaches no argv at all; this is the one place empty differs from
// RequireSliceName.
func RequireSessionName(session, source string) (string, error) {
	if session == "" || sessionNamePattern.MatchString(session) {
		return session, nil
	}
	return "", errs.Configf(
		"%s must match %q, not %q — it is passed to the multiplexer's `--session` as "+
			"its own argument, so anything else (a leading '-' above all) is read "+
			"as a flag rather than as a session name",
		source, sessionNamePattern.String(), session,
	)
}

// RequireUsablePatterns refuses any entry the glob expander could not use,
// at load rather than mid-tick. These patterns are expanded inside EVERY tick, so
// a typo that got this far would raise in the middle of a reconcile and keep
// doing it once per interval, with the fleet reconciling nothing in between;
// reload's preflight calls the loader precisely so a broken config cannot be
// re-exec'd into.
//
// Beyond the "**" check, each pattern is validated with
// fspath.ValidatePattern, which runs filepath.Match, so a malformed glob
// bracket (an unterminated '[', a trailing '\') is refused at load as
// filepath.ErrBadPattern rather than reaching the expander. Taking those as
// literal characters would be laxer, but such a pattern could never match as
// the operator wrote it.
//
// Rules:
//   - an entry empty after trimming with strings.TrimSpace. U+001C-U+001F
//     are not whitespace to it, so "\x1c.agents/**\x1c" keeps its separators,
//     the trailing component "**\x1c" contains "**" without being exactly
//     "**", and the pattern is refused.
//   - an entry that is an absolute path (filepath.IsAbs): skipped — exempt
//     because it is matched directly rather than globbed.
//   - otherwise validated STATICALLY (via fspath.ValidatePattern): split on
//     "/"; any component that CONTAINS "**" but is not exactly "**" is
//     refused, and a malformed bracket or a stray '\' (filepath.Match's
//     ErrBadPattern) is refused too.
//   - the filesystem is never touched, so an unreadable directory under the
//     pattern cannot make this function fail. "." and "./" are ordinary
//     relative paths with no "**" in them, and are accepted.
//   - a pattern matching NOTHING is fine: a deleted instruction file is a
//     change to notice, not a configuration error.
//
// repoRoot is accepted so every validator shares one signature, and
// for a future filesystem-touching check; the check performed here is
// currently static and does not use it. Go does not flag an unused function
// parameter, so no workaround is needed for that.
func RequireUsablePatterns(patterns []string, repoRoot string, label string) error {
	for _, pattern := range patterns {
		text := strings.TrimSpace(pattern)
		if text == "" || filepath.IsAbs(text) {
			continue
		}
		if err := fspath.ValidatePattern(text); err != nil {
			return errs.Configf("%s: %q is not a usable path or glob: %v", label, pattern, err)
		}
	}
	return nil
}

// isFinite reports whether f is neither NaN nor infinite, and it is the
// spelling this PACKAGE uses — RequireSleepSeconds, RequireComparableSeconds
// and validateGuardrails call it rather than repeating
// `math.IsNaN(v) || math.IsInf(v, 0)` inline.
func isFinite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}
