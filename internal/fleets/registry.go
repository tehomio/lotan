// The fleet registry: the registration a conductor serves, and who (if
// anyone) is watching it. A repository has one fleet, so one registration is
// the norm; Scan still reads every file in the directory, because state written
// by an earlier binary may hold others and the conductor reaps them.
//
// fleets.go carries the two checks (NormalizeDomain, RequireTabBase); this
// file holds Registration, Scan, Register, RegisterSelf, ClearPane, and the
// atomic-write primitive underneath all of them.
// The three paragraphs below are the design rationale.
//
// WHY A REGISTRY OF FILES, AND NOT A SOCKET. The scheduler's durable state
// is already files a reader replays: append-only JSONL journals, nothing
// cached in memory between ticks, so a crashed scheduler restarted knows
// exactly what its predecessor knew (see internal/journal, internal/store).
// This registry follows that shape instead of inventing a new one. A
// registration file survives a conductor crash — a socket dies with the
// process that held it. A file is inspectable with `cat` — a socket needs a
// client. There is deliberately no file watcher either: reconciliation
// ticks are 30-second-scale, so a directory rescan per rotation costs
// nothing measurable, and a watcher would buy speed nothing here needs at
// the price of a dependency and a new failure mode.
//
// WHY NO LOCKING. Writes are atomic — atomicWrite renames a same-directory
// temp file into place, so a reader never observes a half-written file —
// but there is no flock around the read-modify-write inside RegisterSelf or
// ClearPane, unlike internal/journal's Append. In practice each registration
// file has exactly one writer at a time — the loop, serve or attach
// invocation that owns the fleet — and a last-writer-wins race on a
// supervisor stamp is an acceptable outcome (the next rotation's Scan simply
// sees whichever pane won), not a correctness problem the way an interleaved journal write
// would be. Every write still goes through atomicWrite, so "no locking"
// never means "a reader can see a torn file" — only that two concurrent
// writers can each fully win, one after the other, rather than being
// serialized.
//
// THIS REGISTRY IS NOT A TRUST BOUNDARY. Anything that can write this
// directory can declare a domain the conductor will then serve and stamp an
// arbitrary pane as that domain's supervisor — and because TabBase reaches a
// terminal (see RequireTabBase's own doc comment in fleets.go), a writer of
// this directory can put a line of its choosing on a supervising agent's
// stdin. That is accepted, not overlooked: the conductor, every worker
// wrapper, every agent pane, and every writer of this directory run as one
// user with no privilege boundary between them, so such a writer already
// holds the fleet's full authority and gains nothing by going through these
// files. What IS enforced here is narrower, and worth not mistaking for
// hardening: NormalizeDomain guarantees a domain can only ever name a file
// inside RegistryDir, and RequireTabBase refuses shapes that would break a
// consumer outright. Neither claims the CONTENT is trustworthy.
//
// The blank line below keeps this header out of package-doc position:
// fleets.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package fleets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/strictjson"
)

// RegistryDirname is the fixed name of the directory every registration
// file lives under, relative to a scheduler's state directory
const RegistryDirname = "fleets"

// The four sources a Registration may be stamped with — which invocation
// shape first brought a domain into the registry. SourceConfig is still read
// and accepted, so a registration written by an earlier binary stays
// readable, but nothing in this package writes it any more.
const (
	// SourceConfig is the source of a fleet declared in configuration.
	//
	// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
	// (config's legacy state reader still names it).
	SourceConfig = "config"
	SourceLoop   = "loop"
	SourceServe  = "serve"
	SourceAttach = "attach"
)

// validSources is the membership set of the four sources above.
var validSources = map[string]bool{
	SourceConfig: true,
	SourceLoop:   true,
	SourceServe:  true,
	SourceAttach: true,
}

// ErrUnregisteredFleet marks a restamp (ClearPane, and the RegisterSelf paths
// that rewrite an existing record) called for a domain with no registration
// — see restamp. They only ever rewrite an EXISTING record; there is nothing
// to rewrite until Register has created the file. Raising here beats silently inventing the
// rest of a Registration (a guessed TabBase, a guessed Source) from
// nothing.
//
// Same construction as ErrInvalidDomain/ErrInvalidRegistration in
// fleets.go: it wraps errs.ErrScheduler, so errors.Is(err, errs.ErrScheduler)
// holds for this refusal too. Unlike its two siblings it is not a
// parse-time failure that the forgiving read callers (Scan, readOne,
// readExisting) absorb as an unreadable record: it is only returned by
// restamp, an already-successful read that simply found no record to update.
var ErrUnregisteredFleet = fmt.Errorf("%w: no fleet registration for that domain", errs.ErrScheduler)

func unregisteredFleetf(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrUnregisteredFleet, fmt.Sprintf(format, a...))
}

// Registration is one domain's registration: that it exists, and who (if
// anyone) watches it. It is a value type: every write builds a
// new one.
//
// HomePaneID and HomePaneSession are the live part — nil HomePaneID means no
// terminal pane currently supervises this domain; a conductor can serve it
// fully headlessly. HomePaneSession (the multiplexer session the pane lives
// in) and MaxPriority are optional fields. Every
// other field is set once a fleet is known, and only TabBase ever changes
// after that — apart from
// `attach`, which may also set or clear MaxPriority (and restamps the pane).
type Registration struct {
	Domain     string
	TabBase    string
	HomePaneID *string
	// HomePaneSession is the zellij session HomePaneID was stamped in, written
	// together with HomePaneID by attach and an attached loop on zellij. zellij
	// pane ids repeat across sessions, so a conductor bound to another session
	// must not act on that pane. nil is "unknown": herdr, a paneless record, or a
	// record written before this field existed.
	HomePaneSession *string
	Source          string
	RegisteredAt    string
	UpdatedAt       string
	// MaxPriority is the fleet's own priority cutoff, stated by
	// `attach --max-priority`. nil means [selection] max_priority applies.
	MaxPriority *int
	// LoopPID is the pid of the `loop` process that registered this domain, written only
	// by a loop's own self-registration (Source == SourceLoop) and cleared by every durable
	// declarer (serve, attach). nil is "unknown": a record written before
	// this field existed, by another source, or rewritten by an older binary. It bounds the
	// registration's useful life — see StaleLoop — and is NEVER read back for anything else.
	LoopPID *int
	// TabExplicit marks TabBase as stated by the operator (for a loop: read from
	// the home terminal's own label) rather than defaulted. It is an in-memory
	// hint for RegisterSelf only and is never stored: a loop's self-registration
	// with a pane adopts an explicit TabBase over a stale stored one, while a
	// defaulted TabBase never replaces an existing record's.
	TabExplicit bool
}

// The inclusive bounds of a fleet's priority cutoff: beads carry priorities
// p0 (most urgent) through p4.
const (
	MinPriorityLevel = 0
	MaxPriorityLevel = 4
)

// RequireMaxPriority refuses a cutoff level outside
// [MinPriorityLevel, MaxPriorityLevel] with an ErrInvalidRegistration error.
func RequireMaxPriority(level int) error {
	if level < MinPriorityLevel || level > MaxPriorityLevel {
		return invalidRegistrationf("max_priority must be an integer %d-%d, got %d",
			MinPriorityLevel, MaxPriorityLevel, level)
	}
	return nil
}

// ToJSONDict is the payload every write path
// hands to atomicWrite. Key order here is irrelevant — encodeRegistration
// sorts map keys unconditionally — so this
// only has to hold the right keys, not hold them in any particular order.
//
// The six keys domain, tab_base, home_pane_id, source, registered_at and
// updated_at are always present; max_priority is present only when
// MaxPriority is set, home_pane_session only when HomePaneSession is set, and
// loop_pid only when LoopPID is set, so a registration without them encodes byte-identically to before.
//
// r.HomePaneID goes into the map AS A POINTER, not dereferenced: a nil
// *string marshals as JSON null (encoding/json's own behaviour for a nil
// pointer inside an `any`), which is exactly the explicit
// `"home_pane_id": null` for an unsupervised fleet — no branch
// needed at this call site to get that for free.
func (r Registration) ToJSONDict() map[string]any {
	m := map[string]any{
		"domain":        r.Domain,
		"tab_base":      r.TabBase,
		"home_pane_id":  r.HomePaneID,
		"source":        r.Source,
		"registered_at": r.RegisteredAt,
		"updated_at":    r.UpdatedAt,
	}
	if r.MaxPriority != nil {
		m["max_priority"] = *r.MaxPriority
	}
	if r.HomePaneSession != nil {
		m["home_pane_session"] = *r.HomePaneSession
	}
	if r.LoopPID != nil {
		m["loop_pid"] = *r.LoopPID
	}
	return m
}

// RegistryDir is the one directory this registry lives in, whether or not
// it exists yet. Everything per-fleet hangs off
// it: each domain's registration file (RegistrationPath, "<domain>.json")
// and, for a later package, each domain's report stream in a subdirectory
// of the same name. A file and a directory cannot share a name, so
// "<domain>.json" and "<domain>/" never collide.
func RegistryDir(stateDir string) string {
	return filepath.Join(stateDir, RegistryDirname)
}

// RegistrationPath is the file one domain's registration lives at,
// regardless of whether it exists yet.
//
// It normalizes domain itself and propagates NormalizeDomain's error rather
// than documenting that callers should normalize first — see
// NormalizeDomain's own doc comment in fleets.go for why the check has to
// live INSIDE the path builder rather than at each of this package's call
// sites. Every function below that turns a domain into a path goes through
// this one, so every one of them inherits the refusal for free.
func RegistrationPath(stateDir, domain string) (string, error) {
	normalized, err := NormalizeDomain(domain)
	if err != nil {
		return "", err
	}
	return filepath.Join(RegistryDir(stateDir), normalized+".json"), nil
}

// requireDomainValue is the read path's guard in front of NormalizeDomain.
//
// NormalizeDomain takes a Go string, so it needs no type check for a
// write-path caller: Registration.Domain is a typed string field. The read
// path is different: raw, here, is whatever strictjson.Decode decoded from a
// stored JSON file, which can be a number, an object, an array, or null
// just as easily as a string. The type check lives here instead of inside
// NormalizeDomain.
func requireDomainValue(raw any) (string, error) {
	domain, ok := raw.(string)
	if !ok {
		return "", invalidDomainf("domain must be a string, got %T", raw)
	}
	return NormalizeDomain(domain)
}

// requireTabBaseValue is requireDomainValue's twin for TabBase, guarding
// RequireTabBase (fleets.go) the same way for the same reason. It does NOT
// duplicate RequireTabBase's own empty-string check — a non-empty-but-wrong
// value (e.g. a too-long string) still reaches RequireTabBase and gets
// every one of its checks; only "is this even a string" is decided here.
func requireTabBaseValue(raw any) (string, error) {
	tabBase, ok := raw.(string)
	if !ok {
		return "", invalidRegistrationf("tab_base must be a non-empty string, got %#v", raw)
	}
	return RequireTabBase(tabBase)
}

// requireSourceValue is shared, verbatim, by the read path (parseRegistration)
// and every write path (Register and, through it,
// RegisterSelf) as one function, so the two paths never disagree about what
// a writable Source looks like.
//
// Passing a Registration's own Source field here (a typed Go string) always
// succeeds the type assertion — Go boxes a string into `any` for free — so
// this one function serves the write path's "no type to check" case and the
// read path's "could be anything" case without a second copy. An unhashable
// raw value (a decoded JSON array or object) simply fails the type
// assertion and reads as `!ok`, so the map lookup never sees an
// unhashable key.
func requireSourceValue(raw any) (string, error) {
	source, ok := raw.(string)
	if !ok || !validSources[source] {
		return "", invalidRegistrationf("invalid source %#v", raw)
	}
	return source, nil
}

// requireHomePaneIDValue guards HomePaneID, but ONLY for the read
// path (parseRegistration). The write path never calls it: Registration's
// HomePaneID field is already a Go *string, which is precisely the
// "nil-or-string" contract this function checks — Go's type system makes a
// non-string, non-nil HomePaneID unrepresentable at a Register call site.
// Calling this function from the write path would be a no-op that
// can never observe a failure, so it is not called there.
//
// raw is a decoded JSON value here: nil for a JSON null OR a genuinely
// absent key (strictjson decodes both the same way), a string for a pane
// id, or anything else for a malformed record.
func requireHomePaneIDValue(raw any) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	s, ok := raw.(string)
	if !ok {
		return nil, invalidRegistrationf("home_pane_id must be a string or null, got %#v", raw)
	}
	return &s, nil
}

// requireMaxPriorityValue is the read path's guard for MaxPriority. raw is a
// decoded JSON value: nil for an absent key or a JSON null (strictjson decodes
// both alike), a json.Number for a number (strictjson decodes with UseNumber), or
// anything else for a malformed record. Only an integer within
// [MinPriorityLevel, MaxPriorityLevel] is accepted.
func requireMaxPriorityValue(raw any) (*int, error) {
	if raw == nil {
		return nil, nil
	}
	if n, ok := raw.(json.Number); ok {
		if v, err := n.Int64(); err == nil && v >= MinPriorityLevel && v <= MaxPriorityLevel {
			level := int(v)
			return &level, nil
		}
	}
	return nil, invalidRegistrationf("max_priority must be an integer 0-4 or null, got %#v", raw)
}

// requireLoopPIDValue is the read path's guard for LoopPID: nil for an absent
// key or JSON null, a pointer for an integer in [1, math.MaxInt32] (kill(2)
// takes a 32-bit pid_t, so a wider value would be truncated), and an
// ErrInvalidRegistration error for anything else.
func requireLoopPIDValue(raw any) (*int, error) {
	if raw == nil {
		return nil, nil
	}
	if n, ok := raw.(json.Number); ok {
		if v, err := n.Int64(); err == nil && v >= 1 && v <= math.MaxInt32 {
			pid := int(v)
			return &pid, nil
		}
	}
	return nil, invalidRegistrationf("loop_pid must be a positive integer or null, got %#v", raw)
}

// requireHomePaneSessionValue is the read path's guard for HomePaneSession:
// nil for an absent key or JSON null, a pointer for a non-empty string, and an
// ErrInvalidRegistration error for anything else (an empty string included, so
// "unknown" has one spelling).
func requireHomePaneSessionValue(raw any) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	if str, ok := raw.(string); ok && str != "" {
		return &str, nil
	}
	return nil, invalidRegistrationf(homePaneSessionFmt, raw)
}

// requireTimestampValue is _require_timestamp, shared by the read path and
// every write path exactly as requireSourceValue is, and for the same
// reason: field is only for the error message, so one helper serves
// RegisteredAt and UpdatedAt alike instead of two near-duplicates.
func requireTimestampValue(raw any, field string) (string, error) {
	s, ok := raw.(string)
	if !ok || s == "" {
		return "", invalidRegistrationf("%s must be a non-empty string, got %#v", field, raw)
	}
	return s, nil
}

// parseRegistration is a strict parse of one decoded
// JSON object, refusing any wrong shape. Every field routes through the
// same require*Value helper the write path uses, so there is nothing
// field-specific left here — this is just "call every validator, build a
// Registration."
//
// Callers decide what a returned error means: Scan turns it into one
// scan-error entry rather than dying, readOne treats it the same as a
// missing file, readExisting keeps it apart from "no file". None of them
// ever let a bad record become a Registration with guessed fields.
func parseRegistration(raw map[string]any) (Registration, error) {
	domain, err := requireDomainValue(raw["domain"])
	if err != nil {
		return Registration{}, err
	}
	tabBase, err := requireTabBaseValue(raw["tab_base"])
	if err != nil {
		return Registration{}, err
	}
	homePaneID, err := requireHomePaneIDValue(raw["home_pane_id"])
	if err != nil {
		return Registration{}, err
	}
	source, err := requireSourceValue(raw["source"])
	if err != nil {
		return Registration{}, err
	}
	registeredAt, err := requireTimestampValue(raw["registered_at"], "registered_at")
	if err != nil {
		return Registration{}, err
	}
	updatedAt, err := requireTimestampValue(raw["updated_at"], "updated_at")
	if err != nil {
		return Registration{}, err
	}
	maxPriority, err := requireMaxPriorityValue(raw["max_priority"])
	if err != nil {
		return Registration{}, err
	}
	homePaneSession, err := requireHomePaneSessionValue(raw["home_pane_session"])
	if err != nil {
		return Registration{}, err
	}
	loopPID, err := requireLoopPIDValue(raw["loop_pid"])
	if err != nil {
		return Registration{}, err
	}
	return Registration{
		Domain:          domain,
		TabBase:         tabBase,
		HomePaneID:      homePaneID,
		HomePaneSession: homePaneSession,
		Source:          source,
		RegisteredAt:    registeredAt,
		UpdatedAt:       updatedAt,
		MaxPriority:     maxPriority,
		LoopPID:         loopPID,
	}, nil
}

// Scan returns every readable registration under stateDir's registry
// directory, sorted by domain, plus a list of anomalies.
//
// Mirrors internal/journal's forgiving-reader stance: a file torn by a
// killed writer, or one whose domain field disagrees with its own filename,
// costs one registration, not the scan. A caller surfaces the returned
// errors (e.g. on a status view) rather than dying on a torn file.
//
// A missing registry directory is an empty result, not an error —
// fspath.Glob already returns ([]string{}, nil) for a root that does not
// exist or is not a directory, so that case falls out of Glob's own
// contract rather than needing a separate stat here.
//
// Deep JSON nesting: encoding/json caps nesting depth (decodeState caps
// at 10000 levels) and returns an ordinary error rather than recursing the
// Go call stack, so strictjson.Decode already degrades gracefully — the failure
// folds into the SAME "invalid JSON" arm below as any other parse error,
// costing one file, not the whole scan (see
// TestRegistryScanReportsADeeplyNestedFileAsOneErrorNotACrash).
func Scan(stateDir string) ([]Registration, []string) {
	dir := RegistryDir(stateDir)
	// fspath.Glob only errors for an absolute, empty or malformed pattern —
	// none possible for the fixed literal "*.json" below, so the error is
	// deliberately ignored rather than threaded through Scan's own
	// error-free signature.
	entries, _ := fspath.Glob(dir, "*.json")

	var regs []Registration
	var scanErrors []string
	for _, entryPath := range entries {
		name := filepath.Base(entryPath)
		raw, err := os.ReadFile(entryPath)
		if err != nil {
			scanErrors = append(scanErrors, fmt.Sprintf("%s: unreadable: %v", name, err))
			continue
		}
		parsed, err := strictjson.Decode(string(raw))
		if err != nil {
			scanErrors = append(scanErrors, fmt.Sprintf("%s: invalid JSON: %v", name, err))
			continue
		}
		obj, ok := parsed.(map[string]any)
		if !ok {
			scanErrors = append(scanErrors, fmt.Sprintf("%s: not a JSON object", name))
			continue
		}
		reg, err := parseRegistration(obj)
		if err != nil {
			scanErrors = append(scanErrors, fmt.Sprintf("%s: %s", name, err.Error()))
			continue
		}
		expectedDomain := strings.TrimSuffix(name, ".json")
		if reg.Domain != expectedDomain {
			scanErrors = append(scanErrors, fmt.Sprintf(
				"%s: domain %q disagrees with filename %q", name, reg.Domain, expectedDomain,
			))
			continue
		}
		regs = append(regs, reg)
	}
	sort.Slice(regs, func(i, j int) bool { return regs[i].Domain < regs[j].Domain })
	return regs, scanErrors
}

// readOne is a best-effort read of a single
// registration file. It returns (nil, nil) for "missing or unreadable" —
// ClearPane (via restamp) just needs "is there already a usable
// record here", and a torn or invalid file answers that the same way a
// missing one does: no. A non-nil error means fspath.IsRegularFile itself could
// not answer (e.g. EACCES on a parent directory) — see its doc comment
// for the ignored/raised split — and this function propagates it rather
// than swallowing it.
func readOne(path string) (*Registration, error) {
	isFile, err := fspath.IsRegularFile(path)
	if err != nil {
		return nil, err
	}
	if !isFile {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	parsed, err := strictjson.Decode(string(raw))
	if err != nil {
		return nil, nil
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil, nil
	}
	reg, err := parseRegistration(obj)
	if err != nil {
		return nil, nil
	}
	return &reg, nil
}

// ReadRegistration is a best-effort read of domain's registration: nil (and no
// error) when the file is missing, unreadable, or invalid — readOne's "is there
// a usable record here" answer. err is non-nil for an invalid domain or when
// fspath.IsRegularFile itself could not answer.
func ReadRegistration(stateDir, domain string) (*Registration, error) {
	normalized, err := NormalizeDomain(domain)
	if err != nil {
		return nil, err
	}
	path, err := RegistrationPath(stateDir, normalized)
	if err != nil {
		return nil, err
	}
	return readOne(path)
}

// readExisting is like readOne, but keeps "no
// file" and "file, but unreadable" apart. RegisterSelf
// needs that distinction where ClearPane does not: a
// domain nobody has ever registered is fine to create fresh, but a domain
// whose file exists and simply failed to parse is not — overwriting it
// would silently discard whatever HomePaneID it might hold, the non-clobber
// rule this module exists to protect, extended to the unreadable case.
//
// Returns (registration, "", nil) on success, (nil, "", nil) when there is
// simply no file yet, (nil, errString, nil) when a file exists but could
// not be read (in Scan's own error-string format, so a caller reports it
// the same way), or (nil, "", err) when fspath.IsRegularFile itself could not
// answer — see readOne's doc comment for that last case.
func readExisting(path string) (*Registration, string, error) {
	isFile, err := fspath.IsRegularFile(path)
	if err != nil {
		return nil, "", err
	}
	if !isFile {
		return nil, "", nil
	}
	name := filepath.Base(path)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Sprintf("%s: unreadable: %v", name, err), nil
	}
	parsed, err := strictjson.Decode(string(raw))
	if err != nil {
		return nil, fmt.Sprintf("%s: invalid JSON: %v", name, err), nil
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil, fmt.Sprintf("%s: not a JSON object", name), nil
	}
	reg, err := parseRegistration(obj)
	if err != nil {
		return nil, fmt.Sprintf("%s: %s", name, err.Error()), nil
	}
	return &reg, "", nil
}

// --- atomic write -----------------------------------------------------

// tempNameCharset and randomTempInfix generate a FIXED-width infix:
// 8 characters (tempRandomChars, in fleets.go) drawn from lowercase letters,
// digits, and underscore.
//
// This is NOT cosmetic: it is why atomicWrite below rolls
// its own temp-file creation instead of calling os.CreateTemp directly with
// a "*"-pattern. os.CreateTemp's own random infix (go1.26's
// os/tempfile.go, nextRandom) formats a random uint32 as decimal with NO
// padding — 1 to 10 digits, and MEASURED: at MaxDomainLength (236 bytes,
// the boundary tempFileOverhead's derivation is built to make exact),
// os.CreateTemp with the pattern this file needs failed with
// ENAMETOOLONG 485 times out of 500 attempts, because a 10-digit draw
// (which a uint32 lands on roughly 77% of the time) makes the temp
// filename 2 bytes longer than tempFileOverhead's tempRandomChars=8
// assumes, pushing a boundary-length domain's temp name from exactly 255
// bytes (NAME_MAX) to 257. MaxDomainLength stays where it is (it has its own
// drift test, TestLengthConstantsAreLiterals) rather than silently changing
// a public, already-tested constant. Rolling
// a fixed-width 8-character generator — instead of leaning on
// os.CreateTemp's own — is what makes tempFileOverhead's derivation true by
// CONSTRUCTION, for every domain up to and including MaxDomainLength, not
// true only most of the time.
const tempNameCharset = "abcdefghijklmnopqrstuvwxyz0123456789_"

func randomTempInfix() string {
	b := make([]byte, tempRandomChars)
	for i := range b {
		b[i] = tempNameCharset[rand.IntN(len(tempNameCharset))]
	}
	return string(b)
}

// createTempFile creates, exclusively, a temp file beside path named
// ".<name>.<8 random chars>.tmp" and returns the open file plus the path it was
// created at.
//
// It does not call os.CreateTemp; see randomTempInfix's doc comment for why.
// The retry loop mirrors CreateTemp's own (up to 10000 attempts, retried only
// on a name collision): a bounded retry that gives up loudly is safer than one
// that could spin forever, and 10000 collisions of an 8-character, 38-symbol
// alphabet is not a scenario this package needs to plan for.
func createTempFile(dir, name string) (*os.File, string, error) {
	const maxAttempts = 10000
	for attempt := 0; attempt < maxAttempts; attempt++ {
		tmpPath := filepath.Join(dir, "."+name+"."+randomTempInfix()+".tmp")
		f, err := os.OpenFile(tmpPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, tmpPath, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf(
		"could not create a temp registration file for %q after %d attempts: "+
			"every randomly-drawn name already existed", name, maxAttempts,
	)
}

// encodeRegistration renders payload as indent-2, key-sorted JSON with one
// trailing newline — the same encoder recipe internal/archive's encodeSummary
// uses (escaping off, indent=2, map-sorted keys), so ordered JSON writing
// routes through one mechanism.
//
// Three properties, each load-bearing: HTML escaping is off (Go escapes
// <, >, & by default), the indent and
// trailing newline both come from the Encoder (SetIndent("", "  ") is
// indent=2, and Encode appends exactly one '\n'), and sorted keys come from
// encoding a map rather than a struct (encoding/json sorts map keys at
// every depth; Registration has no struct-field order to get wrong because
// ToJSONDict already returns a map).
//
// Non-ASCII characters are written as literal UTF-8, not escaped to \uXXXX,
// for the same reason encodeSummary's own doc comment gives. strictjson.Decode
// accepts both spellings and produces the identical parsed value, so the
// registry tests assert bytes for an ASCII Registration and
// TestRegistryWritesNonASCIIAsLiteralUTF8 pins the non-ASCII spelling,
// mirroring archive's TestWriteSummaryPinsTheBytes /
// TestWriteSummaryWritesNonASCIIAsLiteralUTF8.
//
// This writer deliberately does NOT apply term.EscapeJSONControls, unlike
// encodeSummary, journal.encodeLine and election.encodeReportLine: ToJSONDict's
// fields are operator configuration (domain, tab_base), a zellij pane id, a
// source value, scheduler timestamps, max_priority (an integer, never
// worker-controlled), loop_pid (likewise an integer) and home_pane_session (a
// zellij session name, operator/env-sourced: validated by
// config.RequireSessionName at the CLI boundary or taken from
// $ZELLIJ_SESSION_NAME; no new escaping, the same stance as home_pane_id), so
// no worker-controlled text reaches the file (tevel-m9zu6.163). The two text
// fields an operator types are refused at input for the code points a terminal
// acts on or that reorder a line: RequireTabBase and NormalizeDomain both
// refuse C0, DEL, C1 and the Unicode bidi controls (tevel-m9zu6.164), and every
// registry write path calls them. So that guarantee holds at input, not in the
// writer. The invisible format characters EscapeJSONControls also rewrites
// (zero-width, BOM, soft hyphen, tag characters; tevel-n9umc) are not refused
// there and reach this file raw, which is acceptable only because these fields
// are operator-typed, never worker-controlled. Leaving the writer raw means a
// Registration built directly, bypassing both validators, would carry a DEL
// byte raw into the file. If a worker-controlled field is ever added, apply
// EscapeJSONControls here too.
func encodeRegistration(payload map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// atomicWrite writes payload so a reader never
// observes a partial file.
//
// A temp file in the SAME directory (same filesystem, so the following
// rename is a single atomic syscall rather than a copy) is written and
// fsync'd, then renamed into place — replacing any existing target in one
// step with nothing observable in between. The temp name never matches
// "*.json" (it ends ".tmp"), so a Scan racing this write does not even see
// it as a candidate; a crash between createTempFile and the rename leaves
// an orphaned ".tmp" file that Scan silently ignores (it is not a
// "*.json" match either), not a corrupt registration. On any failure past
// creation, the temp file is removed rather than left behind.
//
// The directory is created with MkdirAll(dir, 0o755) if missing — 0o755
// like internal/archive's own MkdirAll calls (see archive.go), the mode used
// everywhere a directory is created. The directory is not fsync'd after the
// rename: the rename is the durability boundary this function promises, not
// the directory entry pointing at it.
func atomicWrite(path string, payload map[string]any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, tmpPath, err := createTempFile(dir, filepath.Base(path))
	if err != nil {
		return err
	}
	if err := writeTempAndCommit(f, tmpPath, path, payload); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// writeTempAndCommit is atomicWrite's inner try block: encode, write,
// fsync, close, rename — in that order.
// f is always closed by the time this returns, on every path, so a caller
// never has to remember to close it — only to remove tmpPath on error,
// which atomicWrite itself does.
func writeTempAndCommit(f *os.File, tmpPath, path string, payload map[string]any) error {
	body, err := encodeRegistration(payload)
	if err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// --- write paths --------------------------------------------------------

// Register persists reg (domain lowercased; HomePaneSession dropped when
// there is no HomePaneID, since a session without a pane means nothing), overwriting any prior
// record, and returns the normalized Registration that was written
//
// The low-level primitive: it writes exactly what the caller built. Prefer
// RegisterSelf for an invocation's own fleet, since that is the path that
// never clobbers a live HomePaneID.
//
// Validates every field parseRegistration (the read path) would itself
// refuse, before writing anything — Domain (via NormalizeDomain), TabBase,
// Source, RegisteredAt, UpdatedAt, MaxPriority when set
// (RequireMaxPriority), and HomePaneSession (non-empty when set). There is no HomePaneID check: see
// requireHomePaneIDValue's doc comment for why that check is a no-op here,
// enforced instead by Go's type system.
// Domain is validated (and normalized) first, ahead of the rest — it is
// what decides which FILE is even being written, so a request that fails on
// both domain and content fails for "invalid domain", not for whichever
// unrelated field happened to be checked first.
func Register(stateDir string, reg Registration) (Registration, error) {
	normalizedDomain, err := NormalizeDomain(reg.Domain)
	if err != nil {
		return Registration{}, err
	}
	if _, err := RequireTabBase(reg.TabBase); err != nil {
		return Registration{}, err
	}
	if _, err := requireSourceValue(reg.Source); err != nil {
		return Registration{}, err
	}
	if _, err := requireTimestampValue(reg.RegisteredAt, "registered_at"); err != nil {
		return Registration{}, err
	}
	if _, err := requireTimestampValue(reg.UpdatedAt, "updated_at"); err != nil {
		return Registration{}, err
	}
	if err := requireOptionalMaxPriority(reg.MaxPriority); err != nil {
		return Registration{}, err
	}
	if err := requireSessionNotEmpty(reg.HomePaneSession); err != nil {
		return Registration{}, err
	}
	if err := requireLoopPID(reg.LoopPID); err != nil {
		return Registration{}, err
	}
	normalized := reg
	normalized.Domain = normalizedDomain
	normalized.HomePaneSession = pairedSession(normalized.HomePaneID, normalized.HomePaneSession)
	path, err := RegistrationPath(stateDir, normalized.Domain)
	if err != nil {
		// Unreachable: normalizedDomain already passed NormalizeDomain
		// above, so RegistrationPath's own call to it cannot fail here.
		// Propagated rather than ignored so a future change to either
		// function cannot silently swallow a real error.
		return Registration{}, err
	}
	if err := atomicWrite(path, normalized.ToJSONDict()); err != nil {
		return Registration{}, err
	}
	return normalized, nil
}

// noFleetRegistrationFmt is the unregistered-fleet message: domain, then path.
const noFleetRegistrationFmt = "no fleet registration for domain %q at %s (call Register first)"

const homePaneSessionFmt = "home_pane_session must be a non-empty string or null, got %#v"

// requireOptionalMaxPriority is RequireMaxPriority for an optional value: nil passes.
func requireOptionalMaxPriority(maxPriority *int) error {
	if maxPriority == nil {
		return nil
	}
	return RequireMaxPriority(*maxPriority)
}

// requireLoopPID refuses a non-nil LoopPID outside [1, math.MaxInt32].
func requireLoopPID(loopPID *int) error {
	if loopPID != nil && (*loopPID < 1 || *loopPID > math.MaxInt32) {
		return invalidRegistrationf("loop_pid must be a positive integer or null, got %d", *loopPID)
	}
	return nil
}

// requireSessionNotEmpty refuses a non-nil empty session on the write path.
func requireSessionNotEmpty(session *string) error {
	if session != nil && *session == "" {
		return invalidRegistrationf(homePaneSessionFmt, "")
	}
	return nil
}

// pairedSession is the session to store beside paneID: a session without a
// pane means nothing, so it is nil whenever paneID is.
func pairedSession(paneID, session *string) *string {
	if paneID == nil {
		return nil
	}
	return session
}

// RegisterSelf adds ONE invocation's own fleet, under the same non-clobber
// rule the registry exists to protect: never detach a live pane.
//
// It writes the single registration a loop/serve/attach invocation brings
// with it, and it lives here rather
// than in a future caller for one reason: it needs readExisting's
// "missing" versus "present but unreadable" distinction, which is this
// file's own and cannot be reconstructed from outside without inferring it
// from Scan's error-string format.
//
// Only an attach states MaxPriority: any other source's reg.MaxPriority is
// discarded up front, so the rule holds on every path below rather than
// only on the existing-file one.
//
// Three cases:
//
//   - No file yet — created outright via Register (so a HomePaneSession
//     without a HomePaneID is dropped, and an empty one refused), except
//     for the MaxPriority rule above.
//   - A readable file — an attach (reg.Source == SourceAttach) states the
//     fleet's whole attach-time identity: HomePaneID AND MaxPriority are
//     replaced (as is HomePaneSession), a nil MaxPriority clearing a stored one.
//     Any other source restamps only HomePaneID and HomePaneSession, and only when this invocation brought a pane
//     (reg.HomePaneID != nil), preserving the stored MaxPriority. It also
//     replaces the stored TabBase when reg.TabExplicit says the tab was stated
//     (a loop's home terminal label); a defaulted TabBase never does. A paneless
//     self-registration leaves an existing record exactly as found: a
//     serve for a fleet somebody is watching from a tab must not detach
//     that tab. The one exception is LoopPID: a serve (a durable declarer)
//     over a record carrying one rewrites it with LoopPID cleared and
//     UpdatedAt bumped; an attach clears it too, and a loop's own
//     self-registration with a pane REPLACES it (nil clears).
//   - A file that exists but cannot be read — nothing is written and the
//     file is left byte-for-byte as found, as every
//     registry writer refuses to touch one. "Cannot be read" includes a record whose
//     stored domain disagrees with its own filename — Scan's rule, and it
//     has to be repeated here because readExisting has no filename to
//     check against: without it, a "<domain>.json" claiming to be a
//     different fleet would be restamped in place and go on lying.
//
// Returns (registration, "", nil) on success — the record now stored, which
// for the paneless-over-existing case is the one that was already there
// (except a paneless serve over a record carrying a LoopPID, which returns the
// rewritten record with LoopPID cleared) —
// or (nil, error, nil) for the unreadable case, with error in Scan's own
// format. Returns (nil, "", err) for a malformed reg (an invalid Domain or
// TabBase) or an atomicWrite failure: whether an unwritable registry is
// fatal is left to the caller.
func RegisterSelf(stateDir string, reg Registration) (*Registration, string, error) {
	reg = normalizeSelfSource(reg)
	domain, err := NormalizeDomain(reg.Domain)
	if err != nil {
		return nil, "", err
	}
	path, err := RegistrationPath(stateDir, domain)
	if err != nil {
		return nil, "", err // unreachable: domain already normalized above
	}
	existing, errString, err := readExisting(path)
	if err != nil {
		return nil, "", err
	}
	if errString != "" {
		return nil, errString, nil
	}
	if existing == nil {
		registered, err := Register(stateDir, reg)
		if err != nil {
			return nil, "", err
		}
		return &registered, "", nil
	}
	if existing.Domain != domain {
		return nil, fmt.Sprintf(
			"%s: domain %q disagrees with filename %q", filepath.Base(path), existing.Domain, domain,
		), nil
	}
	updated, err := restampSelf(stateDir, domain, existing, reg)
	if err != nil {
		return nil, "", err
	}
	return updated, "", nil
}

// normalizeSelfSource drops the fields reg's source may not carry: only an
// attach states MaxPriority, and only a loop's own registration carries its pid.
func normalizeSelfSource(reg Registration) Registration {
	if reg.Source != SourceAttach {
		reg.MaxPriority = nil
	}
	if reg.Source != SourceLoop {
		reg.LoopPID = nil
	}
	return reg
}

// restampSelf is RegisterSelf's readable-existing-file case: an attach
// replaces HomePaneID, HomePaneSession and MaxPriority (and clears LoopPID), a
// loop restamps the pane it brought and replaces LoopPID, a pane-bringing
// serve restamps the pane and clears LoopPID, and a paneless non-attach returns existing
// untouched — except a serve over a record with LoopPID, which clears it.
func restampSelf(stateDir, domain string, existing *Registration, reg Registration) (*Registration, error) {
	if reg.Source == SourceAttach {
		attached, err := restampAttach(stateDir, domain, reg.HomePaneID, reg.HomePaneSession, reg.MaxPriority)
		if err != nil {
			return nil, err
		}
		return &attached, nil
	}
	if reg.HomePaneID == nil {
		if reg.Source == SourceServe && existing.LoopPID != nil {
			path, err := RegistrationPath(stateDir, domain)
			if err != nil {
				return nil, err
			}
			cleared := *existing
			cleared.LoopPID = nil
			cleared.UpdatedAt = events.FormatTS(events.Utcnow())
			if err := atomicWrite(path, cleared.ToJSONDict()); err != nil {
				return nil, err
			}
			return &cleared, nil
		}
		return existing, nil
	}
	// Every non-attach source with a pane goes through restampLoop: reg.LoopPID
	// was already nil'd above for any source but a loop, so serve/config clear.
	tabBase := ""
	if reg.TabExplicit {
		tabBase = reg.TabBase
	}
	restamped, err := restampLoop(stateDir, domain, reg.HomePaneID, reg.HomePaneSession, reg.LoopPID, tabBase)
	if err != nil {
		return nil, err
	}
	return &restamped, nil
}

// ClearPane records that domain is no longer supervised by any pane
func ClearPane(stateDir, domain string) (Registration, error) {
	return restamp(stateDir, domain, nil, nil)
}

// restamp is called by ClearPane
// (restampSelf's pane-bringing non-attach case goes through restampLoop).
//
// domain decides which FILE is even in play, so RegistrationPath (which
// normalizes and can refuse) runs first — the same ordering Register uses,
// for the same reason. paneID needs no type check, for the same
// reason requireHomePaneIDValue's own doc comment gives for Register: it
// already IS a *string, Go's own nil-or-string contract for HomePaneID.
// A non-nil empty session is refused after RegistrationPath and before any
// read.
func restamp(stateDir, domain string, paneID, session *string) (Registration, error) {
	path, err := RegistrationPath(stateDir, domain)
	if err != nil {
		return Registration{}, err
	}
	if err := requireSessionNotEmpty(session); err != nil {
		return Registration{}, err
	}
	existing, err := readOne(path)
	if err != nil {
		return Registration{}, err
	}
	if existing == nil {
		return Registration{}, unregisteredFleetf(
			noFleetRegistrationFmt,
			domain, path,
		)
	}
	updated := *existing
	updated.HomePaneID = paneID
	updated.HomePaneSession = pairedSession(paneID, session)
	updated.UpdatedAt = events.FormatTS(events.Utcnow())
	if err := atomicWrite(path, updated.ToJSONDict()); err != nil {
		return Registration{}, err
	}
	return updated, nil
}

// restampLoop is restamp's loop-self-registration sibling: identical, but it
// also replaces LoopPID (nil clears). ClearPane keeps using
// restamp, which preserves a stored LoopPID. A non-empty tabBase (an explicitly
// stated one, validated here before anything is read) replaces the stored
// TabBase; "" keeps it.
func restampLoop(stateDir, domain string, paneID, session *string, loopPID *int, tabBase string) (Registration, error) {
	if err := requireLoopPID(loopPID); err != nil {
		return Registration{}, err
	}
	if tabBase != "" {
		if _, err := RequireTabBase(tabBase); err != nil {
			return Registration{}, err
		}
	}
	path, err := RegistrationPath(stateDir, domain)
	if err != nil {
		return Registration{}, err
	}
	if err := requireSessionNotEmpty(session); err != nil {
		return Registration{}, err
	}
	existing, err := readOne(path)
	if err != nil {
		return Registration{}, err
	}
	if existing == nil {
		return Registration{}, unregisteredFleetf(
			noFleetRegistrationFmt,
			domain, path,
		)
	}
	updated := *existing
	updated.HomePaneID = paneID
	updated.HomePaneSession = pairedSession(paneID, session)
	updated.LoopPID = loopPID
	if tabBase != "" {
		updated.TabBase = tabBase
	}
	updated.UpdatedAt = events.FormatTS(events.Utcnow())
	if err := atomicWrite(path, updated.ToJSONDict()); err != nil {
		return Registration{}, err
	}
	return updated, nil
}

// restampAttach is restamp's attach-time sibling: it replaces HomePaneID
// (with its HomePaneSession) and MaxPriority (nil clears either) on an existing record, and clears LoopPID.
// maxPriority is validated before anything is read or written.
func restampAttach(stateDir, domain string, paneID, session *string, maxPriority *int) (Registration, error) {
	if err := requireSessionNotEmpty(session); err != nil {
		return Registration{}, err
	}
	if err := requireOptionalMaxPriority(maxPriority); err != nil {
		return Registration{}, err
	}
	path, err := RegistrationPath(stateDir, domain)
	if err != nil {
		return Registration{}, err
	}
	existing, err := readOne(path)
	if err != nil {
		return Registration{}, err
	}
	if existing == nil {
		return Registration{}, unregisteredFleetf(
			noFleetRegistrationFmt,
			domain, path,
		)
	}
	updated := *existing
	updated.HomePaneID = paneID
	updated.HomePaneSession = pairedSession(paneID, session)
	updated.MaxPriority = maxPriority
	updated.LoopPID = nil // an attach is a durable declarer
	updated.UpdatedAt = events.FormatTS(events.Utcnow())
	if err := atomicWrite(path, updated.ToJSONDict()); err != nil {
		return Registration{}, err
	}
	return updated, nil
}
