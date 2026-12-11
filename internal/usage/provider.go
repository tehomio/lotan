package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/netutil"
)

const (
	passTimeout      = 15 * time.Second
	attemptTimeout   = 4 * time.Second
	maxResponseBytes = 64 << 10
	backoffBase      = 30 * time.Second
	backoffCap       = 15 * time.Minute
	// tokenSkew mirrors the stock extension's AUTH_REFRESH_SKEW_MS: a token
	// with less validity than this is read as expired.
	tokenSkew = time.Minute
	// maxTokenBytes bounds one access token or account header value.
	maxTokenBytes = 8 << 10
	// saturatedFailures is a failure count whose backoffDelay is already the
	// cap, however many further failures follow.
	saturatedFailures = 64
)

// ErrPollInvalid reports Poll arguments that cannot be published: a rotation
// that is not a valid Rotations or a staleAfter outside 0..MaxFreshFor.
var ErrPollInvalid = errors.New("usage: invalid poll arguments")

var (
	errInvalidResponse = errors.New("usage: invalid usage response")
	errAuthUnreadable  = errors.New("usage: auth store unreadable")
)

// Health is a family's state after the last pass, as a short sanitized class
// that never carries a header, body, path or credential.
type Health struct {
	Provider Provider
	// Class is "ok" after a pass whose requests all succeeded or needed none,
	// else what stopped the family.
	Class string
	// Until is when the family may next be asked, zero when it is not cooling.
	Until time.Time
}

// credential is the OAuth material of one selected member; access is a bearer
// token and never leaves the request header.
type credential struct {
	access, accountID string
}

// adapter is one family's typed request and response mapping.
type adapter interface {
	provider() Provider
	request(ctx context.Context, c credential) (*http.Request, error)
	parse(body []byte, observed time.Time) (Sample, error)
}

type familyState struct {
	failures int
	until    time.Time
	class    string
	// pending is the unattempted tail of the last interrupted pass, in order.
	pending []MemberID
}

// Sampler is the producer of v1 snapshots for the writer that holds the
// user-wide usage lease. It is serialized by its caller: one Poll at a time,
// and only the holder of the usage lease constructs or uses one. Followers use
// ResolveRotations and ReadSnapshot.
//
// A Sampler keeps each family's cooldown and member cursor between passes, so a
// configuration reload that keeps the same Sampler keeps both.
type Sampler struct {
	authFile string

	// Test seams.
	clock     func() time.Time
	readAuth  func(path string, keys []string, now time.Time) (map[string]credential, error)
	transport http.RoundTripper
	pass      time.Duration
	attempt   time.Duration

	// mu guards the state map and order; each familyState is written only by
	// its own family's goroutine during a pass.
	mu    sync.Mutex
	state map[Provider]*familyState
	order []Provider
}

// NewSampler returns a Sampler over the harness auth store at authFile using
// the production transport: HTTPS to the two fixed usage origins, no redirects,
// the proxy and extra certificate authorities the environment names (see
// netutil), and a failed CA bundle failing every request rather than weakening
// trust.
func NewSampler(authFile string) *Sampler {
	return &Sampler{
		authFile:  authFile,
		clock:     time.Now,
		readAuth:  readAuthCredentials,
		transport: productionTransport(),
		pass:      passTimeout,
		attempt:   attemptTimeout,
	}
}

// productionTransport is netutil's environment-aware transport with the usage
// poller's keep-alive and timeout settings.
func productionTransport() http.RoundTripper {
	tr, err := netutil.NewHTTPTransport()
	if err != nil {
		return netutil.FailClosed(err)
	}
	tr.DisableKeepAlives = true
	tr.TLSHandshakeTimeout = attemptTimeout
	tr.ResponseHeaderTimeout = attemptTimeout
	return tr
}

// Health returns the last pass's state per family, in the order of the last
// polled rotations. Before the first pass it answers Claude, then Codex.
func (s *Sampler) Health() []Health {
	s.mu.Lock()
	defer s.mu.Unlock()
	order := s.order
	if len(order) == 0 {
		order = []Provider{Anthropic, Codex}
	}
	out := make([]Health, 0, len(order))
	for _, p := range order {
		h := Health{Provider: p}
		if st := s.state[p]; st != nil {
			h.Class, h.Until = st.class, st.until
		}
		out = append(out, h)
	}
	return out
}

// adapterFor is the request and response mapping of a polled family, or nil
// when the Sampler has none for p.
func adapterFor(p Provider) adapter {
	switch p {
	case Anthropic:
		return claudeAdapter{}
	case Codex:
		return codexAdapter{}
	}
	return nil
}

// familyStates returns the persistent state of each rotation's family, in
// rotation order, creating it on first use, and records the order Health
// reports.
func (s *Sampler) familyStates(rotations Rotations) []*familyState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == nil {
		s.state = map[Provider]*familyState{}
	}
	s.order = s.order[:0]
	out := make([]*familyState, len(rotations))
	for i, rot := range rotations {
		if s.state[rot.Provider] == nil {
			s.state[rot.Provider] = &familyState{}
		}
		out[i] = s.state[rot.Provider]
		s.order = append(s.order, rot.Provider)
	}
	return out
}

type memberResult struct {
	sample *Sample
}

// Poll runs one bounded polling pass over rotations and returns the snapshot to
// publish. It reads the auth store once, read-only, for the selected members
// only; one request per member at most; at most one request in flight per
// family; and it ends within 15 s or the caller's earlier deadline. Members it
// could not read keep previous's reading for the exact same
// (provider, AccountID, PiProvider) as stale with its sample untouched, and are
// otherwise unavailable. A caller cancellation ends the pass with its error and
// no snapshot. staleAfter becomes the snapshot's FreshFor.
func (s *Sampler) Poll(ctx context.Context, rotations Rotations, previous *Snapshot, staleAfter time.Duration) (Snapshot, error) {
	if err := validateRotations(rotations); err != nil || staleAfter < 0 || staleAfter > MaxFreshFor {
		return Snapshot{}, ErrPollInvalid
	}
	adapters := make([]adapter, len(rotations))
	for i, rot := range rotations {
		if adapters[i] = adapterFor(rot.Provider); adapters[i] == nil {
			return Snapshot{}, ErrPollInvalid
		}
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	passCtx, cancel := context.WithTimeout(ctx, s.pass)
	defer cancel()

	// The store is read once for every selected member, whether or not its
	// family is cooling down; a store that cannot be read makes every member
	// unreadable.
	creds, err := s.readAuth(s.authFile, authKeys(rotations), s.clock())
	if err != nil {
		creds = nil
	}

	states := s.familyStates(rotations)
	client := &http.Client{Transport: s.transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	results := make([][]memberResult, len(rotations))
	var wg sync.WaitGroup
	for i := range rotations {
		results[i] = make([]memberResult, len(rotations[i].Members))
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runFamily(passCtx, states[i], familyPass{client: client, adapter: adapters[i], creds: creds, rot: rotations[i]}, results[i])
		}()
	}
	wg.Wait()
	if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return Snapshot{}, ctx.Err()
	}
	return s.assemble(rotations, results, previous, staleAfter)
}

// authKeys lists the auth store key of every selected member.
func authKeys(rotations Rotations) []string {
	keys := make([]string, 0, 2*MaxRotationMembers)
	for _, rot := range rotations {
		for _, m := range rot.Members {
			keys = append(keys, m.PiProvider)
		}
	}
	return keys
}

// familyPass is the per-pass input of one family's polling.
type familyPass struct {
	client  *http.Client
	adapter adapter
	creds   map[string]credential
	rot     Rotation
}

// queueStart is the index in members of the first still-pending member of the
// last interrupted pass, or 0 when none of them is a member any longer.
func queueStart(members []MemberID, pending []MemberID) int {
	for _, p := range pending {
		for i, m := range members {
			if m == p {
				return i
			}
		}
	}
	return 0
}

// runFamily polls one family's members in cursor order, stopping at the first
// provider-level failure or cooldown. results is aligned to fp.rot.Members.
func (s *Sampler) runFamily(ctx context.Context, st *familyState, fp familyPass, results []memberResult) {
	rot := fp.rot
	n := len(rot.Members)
	if n == 0 {
		st.pending, st.class = nil, "ok"
		return
	}
	if now := s.clock(); now.Before(st.until) {
		st.class = "cooldown"
		return
	}
	start := queueStart(rot.Members, st.pending)
	st.pending, st.class = nil, "ok"
	for k := 0; k < n; k++ {
		idx := (start + k) % n
		m := rot.Members[idx]
		if ctx.Err() != nil {
			st.pending, st.class = s.tail(rot, start, k), "deadline"
			return
		}
		cred, ok := fp.creds[m.PiProvider]
		if !ok {
			continue
		}
		sample, out := s.fetch(ctx, fp.client, fp.adapter, cred)
		switch out.kind {
		case outcomeOK:
			results[idx].sample = sample
			st.failures, st.until = 0, time.Time{}
		case outcomeMember:
			st.class = "rejected"
		case outcomeInterrupted:
			st.pending, st.class = s.tail(rot, start, k), "deadline"
			return
		default:
			s.cool(st, out)
			st.pending = s.tail(rot, start, k+1)
			return
		}
	}
}

// tail returns the members from queue position from onward, in queue order.
func (s *Sampler) tail(rot Rotation, start, from int) []MemberID {
	n := len(rot.Members)
	var out []MemberID
	for k := from; k < n; k++ {
		out = append(out, rot.Members[(start+k)%n])
	}
	return out
}

type outcomeKind int

const (
	outcomeOK outcomeKind = iota
	// outcomeMember is a credential the provider rejected: that member is
	// unreadable and the family goes on.
	outcomeMember
	// outcomeInterrupted is a request cut short by the pass deadline.
	outcomeInterrupted
	outcomeBackoff
	outcomeThrottle
	// outcomeSuppress is a throttle whose Retry-After cannot be represented.
	outcomeSuppress
)

type outcome struct {
	kind  outcomeKind
	until time.Time
	class string
}

// fetch makes one attempt for one member.
func (s *Sampler) fetch(ctx context.Context, client *http.Client, a adapter, c credential) (*Sample, outcome) {
	actx, cancel := context.WithTimeout(ctx, s.attempt)
	defer cancel()
	req, err := a.request(actx, c)
	if err != nil {
		return nil, outcome{kind: outcomeMember}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, failedTransfer(ctx)
	}
	defer func() { _ = resp.Body.Close() }()
	if o, refused := s.statusOutcome(resp); refused {
		return nil, o
	}
	body, o, ok := readBody(ctx, resp.Body)
	if !ok {
		return nil, o
	}
	observed := time.UnixMilli(s.clock().UnixMilli()).UTC()
	sample, err := a.parse(body, observed)
	if err != nil {
		return nil, outcome{kind: outcomeBackoff, class: "backoff"}
	}
	return &sample, outcome{kind: outcomeOK}
}

// failedTransfer is the outcome of a request or body read that failed: an
// interruption when the pass deadline cut it short, else a backoff.
func failedTransfer(ctx context.Context) outcome {
	if ctx.Err() != nil {
		return outcome{kind: outcomeInterrupted}
	}
	return outcome{kind: outcomeBackoff, class: "backoff"}
}

// statusOutcome maps a response status that cannot carry a usage body;
// refused is false for a 2xx.
func (s *Sampler) statusOutcome(resp *http.Response) (o outcome, refused bool) {
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		return s.throttle(resp.Header.Get("Retry-After")), true
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return outcome{kind: outcomeMember}, true
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return outcome{kind: outcomeBackoff, class: "backoff"}, true
	}
	return outcome{}, false
}

// readBody reads a response body of at most maxResponseBytes; ok is false with
// the outcome to apply when it cannot be read or is larger.
func readBody(ctx context.Context, r io.Reader) (body []byte, o outcome, ok bool) {
	body, err := io.ReadAll(io.LimitReader(r, maxResponseBytes+1))
	if err != nil {
		return nil, failedTransfer(ctx), false
	}
	if len(body) > maxResponseBytes {
		return nil, outcome{kind: outcomeBackoff, class: "backoff"}, false
	}
	return body, outcome{}, true
}

// throttle maps a 429 or 503 and its Retry-After to a cooldown. A valid header
// delays the family until that instant; a missing or malformed one falls back
// to failure backoff; a well-formed one that cannot be represented suppresses
// the family for the longest backoff rather than shorten the wait.
func (s *Sampler) throttle(header string) outcome {
	now := s.clock()
	until, state := parseRetryAfter(header, now)
	switch state {
	case retryValid:
		return outcome{kind: outcomeThrottle, until: until, class: "throttled"}
	case retryUnrepresentable:
		return outcome{kind: outcomeSuppress, class: "suppressed"}
	default:
		return outcome{kind: outcomeBackoff, class: "throttled"}
	}
}

// cool applies a provider-level outcome to the family's state.
func (s *Sampler) cool(st *familyState, o outcome) {
	now := s.clock()
	st.class = o.class
	switch o.kind {
	case outcomeThrottle:
		st.until = o.until
	case outcomeSuppress:
		st.failures = saturatedFailures
		st.until = now.Add(backoffCap)
	default:
		st.failures++
		st.until = now.Add(backoffDelay(st.failures))
	}
}

// backoffDelay is 30 s doubling per consecutive failure up to 15 min.
func backoffDelay(failures int) time.Duration {
	d := backoffBase
	for i := 1; i < failures && d < backoffCap; i++ {
		d *= 2
	}
	return min(d, backoffCap)
}

type retryState int

const (
	retryAbsent retryState = iota
	retryValid
	retryUnrepresentable
)

// parseRetryAfter reads integer seconds or an HTTP date. A date or delay is
// representable when it fits the interchange's millisecond range and a
// time.Duration.
func parseRetryAfter(v string, now time.Time) (time.Time, retryState) {
	if v == "" {
		return time.Time{}, retryAbsent
	}
	if digits(v) {
		secs, err := strconv.ParseInt(v, 10, 64)
		limit := min((maxSafeMillis-now.UnixMilli())/1000, int64(math.MaxInt64/time.Second))
		if err != nil || secs > limit {
			return time.Time{}, retryUnrepresentable
		}
		return now.Add(time.Duration(secs) * time.Second), retryValid
	}
	t, err := http.ParseTime(v)
	if err != nil {
		return time.Time{}, retryAbsent
	}
	if t.UnixMilli() > maxSafeMillis {
		return time.Time{}, retryUnrepresentable
	}
	return t, retryValid
}

func digits(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	return true
}

// assemble builds the snapshot: a fresh reading for each success, otherwise the
// exact same member's previous valid sample as stale, otherwise unavailable.
func (s *Sampler) assemble(rotations Rotations, results [][]memberResult, previous *Snapshot, staleAfter time.Duration) (Snapshot, error) {
	snap := Snapshot{PublishedAt: time.UnixMilli(s.publishedAt(results).UnixMilli()).UTC(), FreshFor: staleAfter.Truncate(time.Millisecond)}
	pubMs, freshMs := snap.PublishedAt.UnixMilli(), snap.FreshFor.Milliseconds()
	snap.Rotations = make([]RotationObservation, len(rotations))
	for i, rot := range rotations {
		ro := RotationObservation{Provider: rot.Provider, Members: make([]Observation, 0, len(rot.Members))}
		for j, m := range rot.Members {
			ro.Members = append(ro.Members, observe(results[i][j], previous, rot.Provider, m, pubMs, freshMs))
		}
		snap.Rotations[i] = ro
	}
	snap = snap.At(snap.PublishedAt, staleAfter)
	if err := validateSnapshot(snap, snap.PublishedAt); err != nil {
		return Snapshot{}, ErrSnapshotInvalid
	}
	return snap, nil
}

// publishedAt is the pass's clock, or the latest fresh reading when the clock
// is behind it.
func (s *Sampler) publishedAt(results [][]memberResult) time.Time {
	published := s.clock()
	for _, rs := range results {
		for _, r := range rs {
			if r.sample != nil && r.sample.ObservedAt.After(published) {
				published = r.sample.ObservedAt
			}
		}
	}
	return published
}

// observe is one member's row: fresh when r has a sample, else the same
// member's valid previous sample as stale, else unavailable.
func observe(r memberResult, previous *Snapshot, p Provider, m MemberID, pubMs, freshMs int64) Observation {
	if r.sample != nil {
		return Observation{Member: m, Status: StatusFresh, Sample: r.sample}
	}
	if prev := previousSample(previous, p, m); prev != nil {
		carried := Observation{Member: m, Status: StatusStale, Sample: prev}
		if validateObservation(carried, pubMs, freshMs) == nil {
			return carried
		}
	}
	return Observation{Member: m, Status: StatusUnavailable}
}

// previousSample copies the last reading of exactly (provider, m) in previous.
func previousSample(previous *Snapshot, p Provider, m MemberID) *Sample {
	if previous == nil {
		return nil
	}
	for _, rot := range previous.Rotations {
		if rot.Provider != p {
			continue
		}
		for _, o := range rot.Members {
			if o.Member == m && o.Sample != nil && (o.Status == StatusFresh || o.Status == StatusStale) {
				c := *o.Sample
				return &c
			}
		}
	}
	return nil
}

// readAuthCredentials reads the harness auth store read-only and returns the
// usable OAuth credential of each requested key. The store must be a regular
// file of the current user with no group or other access, in a directory the
// user owns that others cannot write, opened without following a final
// symlink, non-blocking, and at most 64 KiB. Only the requested keys' entries
// are decoded; an entry that is missing, repeated, not an OAuth login, expired
// or unreadable is simply absent from the result.
func readAuthCredentials(path string, keys []string, now time.Time) (map[string]credential, error) {
	if expanded, ok := fspath.ExpandUser(path); ok {
		path = expanded
	}
	raw, err := readAuthStoreBytes(path)
	if err != nil {
		return nil, errAuthUnreadable
	}
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	entries, repeated, err := scanAuthEntries(raw, want)
	if err != nil {
		return nil, err
	}
	out := map[string]credential{}
	for key, val := range entries {
		if repeated[key] {
			continue
		}
		if c, ok := decodeOAuth(val, now); ok {
			out[key] = c
		}
	}
	return out, nil
}

// scanAuthEntries reads the store's top-level object and returns the raw entry
// of each wanted key, and which of those keys appear more than once.
func scanAuthEntries(raw []byte, want map[string]bool) (map[string]json.RawMessage, map[string]bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, nil, errAuthUnreadable
	}
	entries := map[string]json.RawMessage{}
	repeated := map[string]bool{}
	for dec.More() {
		key, val, err := nextMember(dec)
		if err != nil {
			return nil, nil, err
		}
		if !want[key] {
			continue
		}
		if _, dup := entries[key]; dup {
			repeated[key] = true
		}
		entries[key] = val
	}
	if _, err := dec.Token(); err != nil {
		return nil, nil, errAuthUnreadable
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, nil, errAuthUnreadable
	}
	return entries, repeated, nil
}

// nextMember reads one object member's key and raw value.
func nextMember(dec *json.Decoder) (string, json.RawMessage, error) {
	kt, err := dec.Token()
	key, isString := kt.(string)
	if err != nil || !isString {
		return "", nil, errAuthUnreadable
	}
	var val json.RawMessage
	if err := dec.Decode(&val); err != nil {
		return "", nil, errAuthUnreadable
	}
	return key, val, nil
}

// decodeOAuth reads the fields a usage request needs from one entry. Whether
// the entry's account id is usable is the family adapter's to decide.
func decodeOAuth(raw json.RawMessage, now time.Time) (credential, bool) {
	var e struct {
		Type      string  `json:"type"`
		Access    string  `json:"access"`
		Expires   float64 `json:"expires"`
		AccountID string  `json:"accountId"`
	}
	if json.Unmarshal(raw, &e) != nil || e.Type != "oauth" || e.Expires <= 0 || e.Expires > maxSafeMillis {
		return credential{}, false
	}
	if time.UnixMilli(int64(e.Expires)).Before(now.Add(tokenSkew)) || !headerSafe(e.Access) {
		return credential{}, false
	}
	return credential{access: e.Access, accountID: e.AccountID}, true
}

func headerSafe(v string) bool {
	if v == "" || len(v) > maxTokenBytes {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] <= 0x20 || v[i] >= 0x7f {
			return false
		}
	}
	return true
}

func readAuthStoreBytes(path string) ([]byte, error) {
	dirFd, err := openAuthDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dirFd) }()
	fd, err := unix.Openat(dirFd, filepath.Base(path), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "auth")
	defer func() { _ = f.Close() }()
	if err := checkAuthFile(fd); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxAuthStoreBytes+1))
	if err != nil || len(raw) > maxAuthStoreBytes {
		return nil, errAuthUnreadable
	}
	return raw, nil
}

// openAuthDir opens the store's directory, which must belong to the current
// user and not be group or other writable. The caller closes the descriptor.
func openAuthDir(dir string) (int, error) {
	dirFd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(dirFd, &st); err != nil {
		_ = unix.Close(dirFd)
		return -1, err
	}
	if int(st.Uid) != os.Geteuid() || st.Mode&0o022 != 0 {
		_ = unix.Close(dirFd)
		return -1, errAuthUnreadable
	}
	return dirFd, nil
}

// checkAuthFile requires the opened store to be a small regular file of the
// current user with no group or other access.
func checkAuthFile(fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Geteuid() || st.Mode&0o077 != 0 || st.Size > maxAuthStoreBytes {
		return errAuthUnreadable
	}
	return nil
}
