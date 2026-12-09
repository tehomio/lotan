package limits

import (
	"math/big"
	"regexp"
	"strings"
	"unicode/utf8"
)

// sizeMultipliers are systemd size-string suffixes, BINARY multiples
// (1K == 1024), matching systemd's own parse_size — never the decimal
// (1000-based) SI reading.
var sizeMultipliers = map[string]int64{
	"":  1,
	"K": 1024,
	"M": 1024 * 1024,
	"G": 1024 * 1024 * 1024,
	"T": 1024 * 1024 * 1024 * 1024,
}

// sizeRE accepts ASCII digits only: an integer part, optionally a "." and a
// fractional part, then an optional K/M/G/T suffix. Non-ASCII decimal digits
// (Arabic-Indic, fullwidth, …) are refused — a systemd size string is ASCII.
var sizeRE = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)([KMGTkmgt]?)$`)

// ParseSize is a systemd size string (`MemoryHigh=`, `MemorySwapMax=`, …) as
// bytes.
//
// Bare numbers and `K`/`M`/`G`/`T`-suffixed ones (case-insensitive, binary
// multiples — `1K == 1024`, matching systemd's own grammar rather than the
// decimal, 1000-based SI reading) parse, including a decimal fraction
// (`"1.5G"`). `"max"`/`"infinity"` (any case) mean unlimited and return
// ok=false rather than a sentinel int, so a caller can never mistake "no
// limit" for a limit of zero. Anything else unparseable also returns
// ok=false — pure, no I/O, so a garbled config value degrades to "can't
// derive a ceiling from this" rather than raising out of a config load.
//
// big.Rat, not float64: a decimal fraction is not, in general, exactly
// representable in binary floating point (`"0.1"` is the classic case), so
// a plain float multiply can round to the wrong byte count for a fraction
// whose denominator is not a power of two — nothing in ParseSize's contract
// should depend on a caller happening to pick a fraction that is "nice" in
// binary. This value goes on to gate DerivedCeiling's division, so a
// rounding bug here would size the fleet wrong in a way nothing alerts on.
// big.Float is NOT a substitute: it is binary and reintroduces the exact
// problem being avoided. big.Rat is exact end to end, so the product below is
// never rounded.
//
// Three bounds follow from that choice:
//
//  1. A size string whose byte count does not fit in an int64 reports
//     ok=false: an unbounded integer would be meaningless to every caller.
//
//  2. The byte count is the exact product truncated toward zero, so
//     "0.9999999999999999999999999999G" (28 nines) is 1073741823, one byte
//     short of 1 GiB; no intermediate rounding can carry it up to 1073741824.
//     Where the exact product truncates to 0 the result is not a smaller
//     number but a REFUSAL: DerivedCeiling rejects a zero side. The values are
//     pinned in size_test.go.
//
//  3. A magnitude carrying more than maxMagnitudeDigits digit runes is
//     refused. See maxMagnitudeDigits for why the work is superlinear in the
//     literal's length, and why no magnitude a caller could mean comes
//     anywhere near the bound.
func ParseSize(value string) (int64, bool) {
	stripped := strings.TrimSpace(value)
	if unlimitedValues[strings.ToLower(stripped)] {
		return 0, false
	}
	match := sizeRE.FindStringSubmatch(stripped)
	if match == nil {
		return 0, false
	}
	number, suffix := match[1], match[2]

	magnitude, ok := parseDecimalMagnitude(number)
	if !ok {
		return 0, false
	}
	mult := sizeMultipliers[strings.ToUpper(suffix)]

	product := new(big.Rat).Mul(magnitude, new(big.Rat).SetInt64(mult))
	// Truncate toward zero: big.Int.Quo does that (unlike Div, which is
	// Euclidean), and the regex above already rejects a leading sign so the
	// value is never negative here.
	total := new(big.Int).Quo(product.Num(), product.Denom())
	if !total.IsInt64() {
		return 0, false
	}
	return total.Int64(), true
}

// maxMagnitudeDigits is the most digit runes a magnitude may carry before
// ParseSize refuses it. The refusal is the ordinary (0, false) — a caller
// cannot tell it from any other unparseable value, and must not try.
//
// WHY A BOUND AT ALL. digitsToBigInt accumulates one big.Int multiply and one
// add per digit rune, and each of those costs grows with the accumulator it
// is applied to, so an n-digit magnitude costs O(n^2) and allocates likewise;
// parseDecimalMagnitude then raises 10 to the fraction's length on top of
// that. Nothing upstream bounds n: sizeRE (above) has no length anchor, and
// neither does internal/config's memorySizePattern, which is what admits
// fleet.memory_high and worker.limits.memory_high from operator TOML. So
// without this, the length of a committed config literal decides how long a
// tick spends parsing it, and a refusal costs the same as an answer since the
// overflow is only discovered after the whole magnitude is built.
//
// WHY 40 COSTS NO MEANING. A byte count that fits an int64 is 19 decimal
// digits at most, and a magnitude's two halves split those between them: an
// integer part longer than that overflows int64 and is refused anyway, and
// the whole of a fraction past the twelfth place is together worth about one
// byte at the largest multiplier (T is 2^40, so 10^-12 of it is a hair over
// 1) and less at every smaller one. So no magnitude worth writing carries
// much more than 19 digits either way. 40 is over twice that, and it also
// leaves the longest value this package documents — the 29-rune 0.<28 nines>
// of bound 2 — and every literal size_test.go pins comfortably inside.
const maxMagnitudeDigits = 40

// parseDecimalMagnitude turns the digits sizeRE captured (group 1: an
// integer part, optionally a "." and a fractional part, all ASCII digits) into
// an exact big.Rat.
//
// This is also where maxMagnitudeDigits is enforced, because this is the
// choke point every superlinear step is reached through — both digitsToBigInt
// calls and the power of ten below. The budget is counted in runes;
// sizeRE admits ASCII digits only, so that equals the byte count.
func parseDecimalMagnitude(number string) (*big.Rat, bool) {
	integerPart := number
	fractionPart := ""
	if i := strings.IndexByte(number, '.'); i >= 0 {
		integerPart = number[:i]
		fractionPart = number[i+1:]
	}
	if utf8.RuneCountInString(integerPart)+utf8.RuneCountInString(fractionPart) > maxMagnitudeDigits {
		return nil, false
	}

	integerValue, ok := digitsToBigInt(integerPart)
	if !ok {
		return nil, false
	}
	if fractionPart == "" {
		return new(big.Rat).SetInt(integerValue), true
	}

	fractionValue, ok := digitsToBigInt(fractionPart)
	if !ok {
		return nil, false
	}
	denominator := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimalPlaces(fractionPart))), nil)
	numerator := new(big.Int).Mul(integerValue, denominator)
	numerator.Add(numerator, fractionValue)
	return new(big.Rat).SetFrac(numerator, denominator), true
}

// digitsToBigInt reads a run of ASCII digits (base 10, most significant
// first) into a big.Int; any other rune is refused.
func digitsToBigInt(digits string) (*big.Int, bool) {
	acc := new(big.Int)
	ten := big.NewInt(10)
	for _, r := range digits {
		v := int(r - '0')
		if v < 0 || v > 9 {
			return nil, false
		}
		acc.Mul(acc, ten)
		acc.Add(acc, big.NewInt(int64(v)))
	}
	return acc, true
}

// decimalPlaces counts the RUNES (not bytes) in a digit run — sizeRE
// guarantees every byte-run here is ASCII digits, so rune count equals byte
// count; the fractional denominator (a power of 10) is sized by it.
func decimalPlaces(s string) int {
	return utf8.RuneCountInString(s)
}

// DerivedCeiling is how many panes the fleet slice's ceiling actually admits
// at `worker_high` each.
//
// `floor(slice_bytes / worker_bytes)`, clamped to at least 1 so a slice
// ceiling that is merely tight — rather than absent — never derives a pool
// of zero panes. Neither number is kernel-enforced (`MemoryHigh` is a soft
// reclaim threshold, not a cap the kernel refuses to exceed); this is what
// lets the fleet's admission ceiling be read off the same two numbers the
// caller is reclaiming against, instead of a third, hand-maintained one that
// can silently drift from both.
//
// Either side missing, unlimited (ParseSize returning ok=false), or zero
// returns ok=false — there is no ceiling to derive one from, and the caller
// must not mistake that absence for "unlimited panes".
func DerivedCeiling(sliceHigh, workerHigh string) (int, bool) {
	sliceBytes, ok := ParseSize(sliceHigh)
	if !ok || sliceBytes == 0 {
		return 0, false
	}
	workerBytes, ok := ParseSize(workerHigh)
	if !ok || workerBytes == 0 {
		return 0, false
	}
	ceiling := sliceBytes / workerBytes
	if ceiling < 1 {
		ceiling = 1
	}
	return int(ceiling), true
}
