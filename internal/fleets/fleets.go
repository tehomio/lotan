// Package fleets owns fleet identity and the fleet registry. This file holds
// the validation half: the checks that keep a fleet domain safe to turn into
// a filename, and a fleet's tab_base safe to type into a terminal and pass to
// `zellij action new-tab`. The registry itself (Registration, Scan, Register,
// RegisterSelf, ClearPane and the atomic-write primitive) lives in
// registry.go. Only NormalizeDomain, RequireTabBase, and the two
// error sentinels belong in this file.
package fleets

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/errs"
)

// ErrInvalidDomain marks a domain that could escape registry_dir — see
// NormalizeDomain. It wraps errs.ErrScheduler (via fmt.Errorf's %w) so a
// caller checking only for errs.ErrScheduler need not know this package
// exists, while a caller that wants specifically this failure can test with
// errors.Is(err, fleets.ErrInvalidDomain) instead of string-matching a
// message.
//
// The registry read path (parseRegistration / readOne / Scan) treats a parse
// failure as "this record is unreadable", so a domain field failing this
// check inside a stored payload must be swallowed the same way a JSON parse
// failure is, not surfaced as a distinct error class callers have to
// special-case.
var ErrInvalidDomain = fmt.Errorf("%w: invalid fleet domain", errs.ErrScheduler)

// ErrInvalidRegistration marks a Registration not shaped well enough to
// write — see RequireTabBase. Same construction, and the same "also
// absorbed as an unreadable record" reasoning, as ErrInvalidDomain; see its
// doc comment.
var ErrInvalidRegistration = fmt.Errorf("%w: invalid fleet registration", errs.ErrScheduler)

// invalidDomainf and invalidRegistrationf are the one consistent
// construction used throughout this file: every refusal wraps its
// sentinel (which itself wraps errs.ErrScheduler), so
// errors.Is(err, ErrInvalidDomain) and errors.Is(err, errs.ErrScheduler)
// both hold for every NormalizeDomain failure, and the equivalent pair
// holds for every RequireTabBase failure via ErrInvalidRegistration.

func invalidDomainf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidDomain, fmt.Sprintf(format, a...))
}

func invalidRegistrationf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRegistration, fmt.Sprintf(format, a...))
}

// nameMax is the POSIX filename-length limit: ext4, xfs, btrfs, and every
// other filesystem this scheduler is expected to run on.
const nameMax = 255

// tempRandomChars is the length of the random infix in the registry's temp
// file names (see randomTempInfix).
const tempRandomChars = 8

// tempFileOverhead is the non-domain overhead of the temp file the
// registry's atomicWrite creates beside the real <domain>.json before
// atomically renaming it into place. The temp filename is
// "." + domain + ".json" + "." + <8 random chars> + ".tmp", so the
// non-domain overhead is: a leading "." (1) + the ".json" suffix (5) +
// a "." separating the prefix from the random infix (1) + the random
// infix itself (tempRandomChars) + ".tmp" (4). Deriving MaxDomainLength from
// these pieces, instead of writing a bare number, means it stays correct if
// the temp-file naming scheme this constant protects ever changes shape —
// only this block would need to move with it. NormalizeDomain's cap
// protects that TEMP file, not the final <domain>.json — the temp name is
// longer, and it is the one that actually has to fit.
const tempFileOverhead = 1 + 5 + 1 + tempRandomChars + 4

// MaxDomainLength is the longest a normalized domain may be, in UTF-8
// bytes: nameMax minus tempFileOverhead, i.e. 236.
const MaxDomainLength = nameMax - tempFileOverhead

// MaxTabBaseLength mirrors the default of the zellij title_max_length config
// key. It is duplicated here — rather than imported from internal/config —
// because internal/config imports this package and a Go import cycle is a
// compile error.
// internal/config carries a test asserting the two agree. A value a config
// raised above this is still capped here, deliberately: this cap bounds
// what reaches an argv and a terminal, not a rendering width.
const MaxTabBaseLength = 72

// isControlRune reports C0 controls, DEL and the C1 block.
func isControlRune(r rune) bool { return r < ' ' || (r >= '\x7f' && r <= '\x9f') }

// isBidiControl reports the Unicode bidi controls (unicode.Bidi_Control:
// U+061C, U+200E, U+200F, the embeddings/overrides U+202A-U+202E and the
// isolates U+2066-U+2069). They reorder how the rest of a line renders, in a
// terminal and in a tab bar, without changing what is there. Every one of
// them is a format (Cf) character term.EscapeJSONControls escapes, and the set is
// exactly the set term.ScrubName strips, so a domain or tab base this
// package accepts carries none of them (tevel-m9zu6.164).
func isBidiControl(r rune) bool { return unicode.Is(unicode.Bidi_Control, r) }

// DefaultTabBase is the tab base a fleet gets when none is configured: the
// domain with its first rune upper-cased and the rest lower-cased. "" stays "".
func DefaultTabBase(domain string) string {
	if domain == "" {
		return ""
	}
	r, size := utf8.DecodeRuneInString(domain)
	return string(unicode.ToUpper(r)) + strings.ToLower(domain[size:])
}

// RepoTabBase is the tab base a single fleet gets when none is stated: the
// basename of repoRoot when RequireTabBase accepts it, else DefaultTabBase(domain).
// Two repositories on one host therefore get distinct tab bases by default.
func RepoTabBase(repoRoot, domain string) string {
	if repoRoot != "" {
		base := strings.TrimSpace(filepath.Base(filepath.Clean(repoRoot)))
		if base != "." && base != string(filepath.Separator) {
			if valid, err := RequireTabBase(base); err == nil {
				return valid
			}
		}
	}
	return DefaultTabBase(domain)
}

// NormalizeDomain lowercases and trims domain, refusing anything that could
// escape registry_dir.
//
// This is the only CHECKED spelling of "normalize a domain": a caller that
// writes its own strings.ToLower/TrimSpace gets the lowercasing and none of
// the refusals. Reaching for a path-building helper
// purely to make it error is also validating through a side door — invisible
// at the call site, and silently lost the first time that helper is
// refactored.
//
// RegistrationPath calls NormalizeDomain ITSELF and propagates its error
// (defence in depth): enforcement lives
// inside the path builder, so every call site is safe whether or not its
// author thought about it. Enforcement is by REJECTING, never by rewriting a
// dangerous domain into something adjacent: rewriting would silently hand an
// operator's request for one domain to a different file.
//
// The checks below run IN ORDER, and the order is part of the contract —
// later checks assume earlier ones passed:
//
//   - empty after normalizing
//   - contains a NUL byte
//   - contains a control character (C0, DEL or C1). strings.TrimSpace does
//     not trim U+001C-U+001F, so without this refusal "infra\x1c" would be a
//     distinct registry filename that renders identically to "infra" — the
//     silent split-identity this function exists to refuse. Refusing keeps
//     the "refuse, never rewrite" contract and matches RequireTabBase.
//   - contains a bidi control (isBidiControl). The domain is written raw
//     into the registration file and forms its filename, so a bidi override
//     would make a registry entry render as a different name than it is.
//     Matches RequireTabBase.
//   - contains a path separator ('/' or '\')
//   - is exactly "." or ".." (a path-traversal component)
//   - exceeds MaxDomainLength IN BYTES — the limit is a byte limit, not a
//     character count: a 255-character string can be well over 255 bytes
//     once multi-byte characters are involved.
//
// One check runs OUT of that textual order on purpose: UTF-8 validity is
// checked on the trimmed input BEFORE case-folding, not on the normalized
// result after it. strings.ToLower decodes runes while iterating, and given a
// byte sequence that is not valid UTF-8 it SILENTLY REPLACES each invalid byte
// with the U+FFFD replacement character while folding case — so a validity
// check performed after folding would never observe the original invalid bytes
// at all, and this refusal would never fire. Checking on the pre-fold, trimmed
// value catches exactly what this check exists to catch, and does not change
// the order in which any OTHER refusal above can fire, since none of them
// depend on case-folding: NUL/separator/"."/".." are case-invariant ASCII, and
// strings.TrimSpace only slices — it never rewrites bytes.
//
// A Go string is just a byte sequence, so the hazard is invalid UTF-8
// arriving from a non-TOML caller — a TOML decoder cannot produce one, so
// this guards the direct-construction path the registry adds (a domain built
// by code, not decoded from TOML).
func NormalizeDomain(domain string) (string, error) {
	trimmed := strings.TrimSpace(domain)
	if !utf8.ValidString(trimmed) {
		return "", invalidDomainf("domain %q is not valid UTF-8", domain)
	}
	normalized := strings.ToLower(trimmed)
	if normalized == "" {
		return "", invalidDomainf("domain %q is empty after normalizing", domain)
	}
	if strings.Contains(normalized, "\x00") {
		return "", invalidDomainf("domain %q contains a NUL byte", domain)
	}
	if strings.IndexFunc(normalized, isControlRune) >= 0 {
		return "", invalidDomainf("domain %q contains a control character", domain)
	}
	if strings.IndexFunc(normalized, isBidiControl) >= 0 {
		return "", invalidDomainf("domain %q contains a bidi control character", domain)
	}
	if strings.ContainsAny(normalized, "/\\") {
		return "", invalidDomainf("domain %q contains a path separator", domain)
	}
	if normalized == "." || normalized == ".." {
		return "", invalidDomainf("domain %q is a path-traversal component", domain)
	}
	if len(normalized) > MaxDomainLength {
		return "", invalidDomainf(
			"domain %q is %d bytes, over the %d-byte cap that keeps the registry's "+
				"atomic-write temp file under the filesystem's NAME_MAX",
			domain, len(normalized), MaxDomainLength,
		)
	}
	return normalized, nil
}

// RequireTabBase refuses the tab_base shapes a downstream consumer cannot
// take, plus one an operator is simply better off not having written.
//
// tab_base does not stay in a registration file: it becomes the `--name`
// argument to `zellij action new-tab`, and it is interpolated into the line
// `zellij action write-chars` types into the supervisor pane before pressing
// Enter. The checks beyond "non-empty string" are listed below. Each names
// the consumer it protects except the leading-'-' one, which says why at its
// bullet:
//
//   - UTF-8 validity — checked BEFORE the control-character loop below, and
//     for the same reason NormalizeDomain checks it before folding: ranging
//     over a string (`for _, r := range tabBase`) decodes an invalid byte as
//     utf8.RuneError (U+FFFD), which is nowhere near the C0/C1 control range
//     the next check guards, so a raw invalid byte would silently clear that
//     check and reach `new-tab --name` as whatever bytes it originally was.
//     This is the same gap NormalizeDomain closes — see its doc comment for
//     the general reasoning.
//   - Control characters (C0, plus DEL and the C1 block) — `write_chars`
//     collapses whitespace but passes \x1b straight through, so an escape
//     sequence typed into a terminal is EXECUTED by it rather than read by
//     the agent. Refused rather than stripped, for the same reason
//     NormalizeDomain refuses rather than rewrites. Checked by iterating
//     RUNES (not bytes): a raw byte in the C1 range is not on its own a
//     valid rune, but tab_base arrives here as a decoded Go string (from
//     TOML), so the shape being
//     guarded against is a genuine C1 code point, not a stray byte — the
//     UTF-8 check above is what makes that assumption safe to rely on.
//   - Bidi controls (isBidiControl) — they reorder how the tab bar and the
//     typed supervisor line render, so the name an operator reads is not
//     the name that is there. Refused for the same reason as the control
//     characters above, and checked in the same rune loop, after them.
//   - A leading '-' — a tab base is an operator-editable configured value
//     that becomes an argv word downstream, and a name that reads as a flag
//     anywhere it is passed is a mistake the operator can simply fix.
//     Refused here for that reason, not on behalf of any one call site:
//     internal/zellij places its name-shaped argv elements out of flag
//     position, so this refusal does not depend on how that package spells
//     its commands, and does not relax when it changes.
//   - Length, in RUNES — utf8.RuneCountInString, not len(): len() counts
//     bytes, and a byte cap would refuse a legitimate multi-byte tab name
//     that is well within the character cap. A tab name
//     is bounded by what a tab bar can show; an unbounded one is an
//     unbounded argv.
//
// The registry is not a trust boundary — anything that can write it
// already holds the fleet's full authority. These refuse only the shapes
// that break a consumer outright; they do not claim the content is
// trustworthy.
func RequireTabBase(tabBase string) (string, error) {
	if tabBase == "" {
		return "", invalidRegistrationf("tab_base must be a non-empty string, got %q", tabBase)
	}
	if !utf8.ValidString(tabBase) {
		return "", invalidRegistrationf("tab_base %q is not valid UTF-8", tabBase)
	}
	for _, r := range tabBase {
		if isControlRune(r) {
			return "", invalidRegistrationf(
				"tab_base %q contains a control character — it is typed into a terminal "+
					"and passed to `zellij action new-tab`",
				tabBase,
			)
		}
		if isBidiControl(r) {
			return "", invalidRegistrationf(
				"tab_base %q contains a bidi control character — it reorders how the "+
					"tab name and the line typed into the supervisor pane render",
				tabBase,
			)
		}
	}
	if strings.HasPrefix(tabBase, "-") {
		return "", invalidRegistrationf(
			"tab_base %q starts with '-'; a leading '-' is refused so a configured "+
				"name can never be mistaken for a flag by anything it is passed to "+
				"— pick a base that starts with something else",
			tabBase,
		)
	}
	if count := utf8.RuneCountInString(tabBase); count > MaxTabBaseLength {
		return "", invalidRegistrationf(
			"tab_base %q is %d characters, over the %d-character cap",
			tabBase, count, MaxTabBaseLength,
		)
	}
	return tabBase, nil
}
