package telemetry

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
)

// Refusal rules for the user OTLP config file, in the order they are evaluated.
const (
	// RuleNotRegular: the path is not a regular file (or a link to one).
	RuleNotRegular = "not-regular"
	// RuleSymlink: the path is a symbolic link.
	RuleSymlink = "symlink"
	// RuleOwner: the file is not owned by the current user.
	RuleOwner = "owner"
	// RuleMode: the file is accessible by group or others.
	RuleMode = "mode"
	// RuleSize: the file is larger than the size limit.
	RuleSize = "size"
	// RuleGrammar: a line breaks the file grammar.
	RuleGrammar = "grammar"
	// RuleDuplicateKey: a key appears more than once.
	RuleDuplicateKey = "duplicate-key"
	// RuleHeaders: the headers value is malformed.
	RuleHeaders = "headers"
	// RuleCleartextEndpoint: the file holds headers and an endpoint that is neither https
	// nor http to a loopback host, so the headers (a bearer) would travel in plain text.
	RuleCleartextEndpoint = "cleartext-endpoint"
	// RuleUnreadable is Go-only: an open or read I/O error other than ENOENT/ELOOP.
	RuleUnreadable = "unreadable"
)

const maxOTLPFileSize = 16384

// OTLPProblem says why the config file was ignored. It never carries a file value.
type OTLPProblem struct {
	Path string
	Rule string
}

// Error implements error.
func (p *OTLPProblem) Error() string {
	return fmt.Sprintf("telemetry config file ignored: %s: %s", p.Path, p.Rule)
}

// OTLPFile is the outcome of reading the user OTLP config file.
type OTLPFile struct {
	Path    string
	Values  map[string]string // accepted KEY->raw VALUE (incl. empty values); nil when absent or refused
	Problem *OTLPProblem      // non-nil iff refused; Values is nil then
}

// OTLPSource says where an effective setting came from.
type OTLPSource string

// The possible sources of an effective setting.
const (
	SourceNone OTLPSource = ""
	SourceEnv  OTLPSource = "env"
	SourceFile OTLPSource = "file"
)

// OTLPValue is one effective setting and its source.
type OTLPValue struct {
	Value  string
	Source OTLPSource
}

// OTLPSettings is the environment merged with the config file, key by key.
type OTLPSettings struct {
	Endpoint, Protocol, Headers                   OTLPValue
	TracesEndpoint, MetricsEndpoint, LogsEndpoint OTLPValue
	Disabled                                      bool              // accepted file marker; suppresses every routing value
	SDKDisabled                                   bool              // environment OTEL_SDK_DISABLED=true; also disables local logging
	SignalsOff                                    []string          // file only; these signals remain off even with an env endpoint
	ResourceAttributes, ResourceAttributesAdd     map[string]string // file only
	LocalLogMaxBytes                              int64             // file only; defaults to 104857600
	Namespace                                     string            // file only (LOTAN_TELEMETRY_NAMESPACE); "" when absent
	Problem                                       *OTLPProblem      // copied from the OTLPFile, for Install's one stderr line
}

// Order is also the renderer's fixed line order; retain today's first three.
var otlpFileKeys = [...]string{
	otlpEndpointKey, otlpProtocolKey, otlpHeadersKey,
	otlpTracesEndpointKey, otlpMetricsEndpointKey, otlpLogsEndpointKey,
	disabledKey, signalsOffKey, attributesKey, attributesAddKey, localLogCapKey,
}

const (
	otlpEndpointKey        = "OTEL_EXPORTER_OTLP_ENDPOINT"
	otlpProtocolKey        = "OTEL_EXPORTER_OTLP_PROTOCOL"
	otlpHeadersKey         = "OTEL_EXPORTER_OTLP_HEADERS"
	otlpTracesEndpointKey  = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	otlpMetricsEndpointKey = "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
	otlpLogsEndpointKey    = "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"
)

var errOTLPHeaders = errors.New("malformed OTLP headers")

// XDG application directory names: XDGAppDir is preferred, LegacyXDGAppDir is
// still read (and written) while only it exists.
const (
	XDGAppDir       = "lotan"
	LegacyXDGAppDir = "shachar"
)

// xdgAppPath returns base/<app>/leaf for the application directory xdgAppDirFor
// selects under base.
func xdgAppPath(base, leaf string) string {
	return filepath.Join(base, xdgAppDirFor(base, leaf), leaf)
}

// xdgAppDirFor selects the application directory under an XDG base: lotan
// when base/lotan/leaf exists, else shachar when base/shachar/leaf exists,
// else lotan when base/lotan exists, else shachar when base/shachar exists,
// else lotan. Existence is an lstat that does not fail with ENOENT, so a
// planted link at the lotan path still selects it (and is then refused by
// the reader or writer). The choice depends only on what exists, so a reader
// and a writer of the same file always agree, an un-migrated legacy tree keeps
// being used in place, and a fresh machine starts under lotan.
func xdgAppDirFor(base, leaf string) string {
	exists := func(p string) bool {
		_, err := os.Lstat(p)
		return err == nil || !errors.Is(err, fs.ErrNotExist)
	}
	switch {
	case exists(filepath.Join(base, XDGAppDir, leaf)):
		return XDGAppDir
	case exists(filepath.Join(base, LegacyXDGAppDir, leaf)):
		return LegacyXDGAppDir
	case exists(filepath.Join(base, XDGAppDir)):
		return XDGAppDir
	case exists(filepath.Join(base, LegacyXDGAppDir)):
		return LegacyXDGAppDir
	}
	return XDGAppDir
}

// OTLPFilePath locates the user OTLP config file, or returns "" when no absolute home exists:
// <config>/lotan/otlp.env, or <config>/shachar/otlp.env while only the legacy one exists (see
// xdgAppDirFor), where <config> is an absolute XDG_CONFIG_HOME verbatim, else ~/.config.
// A home from HOME (or the user database) has its
// existing prefix symlink-resolved, as install scope resolves it (fspath.ResolvePrefix), so a
// system symlink such as /home -> /var/home does not make the writer refuse the path; a failure
// to resolve counts as no home. A symlink below the resolved home (e.g. a symlinked ~/.config)
// is still refused by WriteOTLPFile; ReadOTLPFile refuses only a symlink at the file itself.
func OTLPFilePath(getenv func(string) string) string {
	if x := getenv("XDG_CONFIG_HOME"); filepath.IsAbs(x) {
		return xdgAppPath(x, "otlp.env")
	}
	home := getenv("HOME")
	if home == "" {
		if h, ok := fspath.ExpandUser("~"); ok {
			home = h
		}
	}
	if !filepath.IsAbs(home) {
		return ""
	}
	home, err := fspath.ResolvePrefix(home)
	if err != nil {
		return ""
	}
	return xdgAppPath(filepath.Join(home, ".config"), "otlp.env")
}

func refused(path, rule string) OTLPFile {
	return OTLPFile{Path: path, Problem: &OTLPProblem{Path: path, Rule: rule}}
}

// otlpPreOpenRule applies the path-level checks before opening: missing reports an absent file,
// otherwise a non-empty rule refuses the path.
func otlpPreOpenRule(path string) (rule string, missing bool) {
	li, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", true
		}
		return RuleUnreadable, false
	}
	if si, err := os.Stat(path); err != nil || !si.Mode().IsRegular() {
		return RuleNotRegular, false
	}
	if li.Mode()&fs.ModeSymlink != 0 {
		return RuleSymlink, false
	}
	return "", false
}

// otlpFileInfoRule applies the post-open fstat checks (not-regular, owner, mode, size), in order.
func otlpFileInfoRule(fi fs.FileInfo) string {
	if !fi.Mode().IsRegular() {
		return RuleNotRegular
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != uint32(os.Getuid()) {
		return RuleOwner
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return RuleMode
	}
	if fi.Size() > maxOTLPFileSize {
		return RuleSize
	}
	return ""
}

// ReadOTLPFile reads the config file under the strict grammar. A missing file is not a problem.
// A refused file yields a Problem and no values and cannot enable a local log.
// UTF-8 KEY=raw VALUE lines accept exactly the eleven keys in user-file-format:
// the general endpoint/protocol/headers, three per-signal endpoints, and file-only
// SHACHAR_TELEMETRY_DISABLED, SIGNALS_OFF, RESOURCE_ATTRIBUTES,
// RESOURCE_ATTRIBUTES_ADD and LOCAL_LOG_MAX_BYTES (each with the same prefix).
// Each file-only key may instead be spelled LOTAN_TELEMETRY_* (one key under both
// spellings is a duplicate-key refusal) and Values carries it under its
// SHACHAR_TELEMETRY_* spelling either way; LOTAN_TELEMETRY_NAMESPACE (tevel or lotan)
// is accepted as well.
// Blank/comment lines are ignored. Values are raw: quotes and escapes are not
// interpreted. Export prefixes, CRLF, duplicate keys, symlinks, non-regular files,
// foreign owners, group/other permissions and files over 16 KiB are refused. Headers and attributes use percent-encoded key=value
// pairs. The marker accepts only true and cannot coexist with routing keys, even
// empty ones. Signals-off is a nonempty duplicate-free subset of traces,metrics,logs;
// the cap is an int64 decimal >=0. Attributes obey ValidateResourceAttributes.
// With headers present each file endpoint must satisfy today's cleartext rule.
// Today's three-key files retain their original grammar and refusal ordering.
// Read once per process; neither reading nor resolving changes the environment.
func ReadOTLPFile(path string) (result OTLPFile) {
	if path == "" {
		return OTLPFile{}
	}
	if rule, missing := otlpPreOpenRule(path); missing {
		return OTLPFile{Path: path}
	} else if rule != "" {
		return refused(path, rule)
	}
	f, rule := openOTLPFile(path)
	if rule != "" {
		return refused(path, rule)
	}
	defer func() {
		if err := f.Close(); err != nil && result.Problem == nil {
			result = refused(path, RuleUnreadable)
		}
	}()
	fi, err := f.Stat()
	if err != nil {
		return refused(path, RuleUnreadable)
	}
	if rule := otlpFileInfoRule(fi); rule != "" {
		return refused(path, rule)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxOTLPFileSize+1))
	if err != nil {
		return refused(path, RuleUnreadable)
	}
	if len(data) > maxOTLPFileSize {
		return refused(path, RuleSize)
	}
	values, rule := parseOTLPFile(data)
	if rule != "" {
		return refused(path, rule)
	}
	return OTLPFile{Path: path, Values: values}
}

// openOTLPFile opens path without following a final symbolic link (and without blocking on a
// FIFO). A non-empty rule reports why it could not be opened.
func openOTLPFile(path string) (*os.File, string) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, RuleSymlink
	}
	if err != nil {
		return nil, RuleUnreadable
	}
	return os.NewFile(uintptr(fd), path), ""
}

type otlpPair struct{ k, v string }

// otlpFileKeyAccepted reports whether k is a key the file grammar accepts:
// one of otlpFileKeys, the LOTAN_TELEMETRY_* spelling of a file-only key, or
// LOTAN_TELEMETRY_NAMESPACE.
func otlpFileKeyAccepted(k string) bool {
	if slices.Contains(otlpFileKeys[:], k) || k == namespaceFileKey {
		return true
	}
	for _, fk := range fileOnlyKeys {
		if k == lotanFileKey(fk) {
			return true
		}
	}
	return false
}

// parseOTLPLine applies the line grammar. skip reports a blank or comment line; ok is false on a violation.
func parseOTLPLine(line string) (p otlpPair, skip, ok bool) {
	if strings.HasSuffix(line, "\r") {
		return p, false, false
	}
	t := strings.TrimLeft(line, " \t")
	if t == "" || t[0] == '#' {
		return p, true, true
	}
	k, v, found := strings.Cut(line, "=")
	if !found || !otlpFileKeyAccepted(k) {
		return p, false, false
	}
	return otlpPair{k, v}, false, true
}

// parseOTLPFile runs the grammar, duplicate, headers and cleartext-endpoint passes over the whole file, in that order.
func parseOTLPFile(data []byte) (map[string]string, string) {
	if !utf8.Valid(data) {
		return nil, RuleGrammar
	}
	var pairs []otlpPair
	for _, line := range strings.Split(string(data), "\n") {
		p, skip, ok := parseOTLPLine(line)
		if !ok {
			return nil, RuleGrammar
		}
		if !skip {
			pairs = append(pairs, p)
		}
	}
	values := make(map[string]string, len(pairs))
	for _, p := range pairs {
		if _, dup := values[p.k]; dup {
			return nil, RuleDuplicateKey
		}
		values[p.k] = p.v
	}
	lotan, rule := foldFileKeys(values)
	if rule != "" {
		return nil, rule
	}
	if v := values[otlpHeadersKey]; v != "" {
		if _, err := ParseHeaders(v); err != nil {
			return nil, RuleHeaders
		}
		for _, key := range endpointFileKeys {
			if e := values[key]; e != "" && !otlpEndpointProtected(e) {
				return nil, RuleCleartextEndpoint
			}
		}
	}
	if rule := validateUserFile(values); rule != "" {
		if lotan {
			rule = strings.ReplaceAll(rule, legacyFileKeyPrefix, lotanFileKeyPrefix)
		}
		return nil, rule
	}
	return values, ""
}

var otlpLoopbackIPv4 = regexp.MustCompile(`^127(\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])){3}$`)

// asciiLower lowercases only the bytes 'A'-'Z'. strings.ToLower would also fold non-ASCII
// letters (U+212A KELVIN SIGN to 'k', U+0130 to 'i'), and strings.EqualFold would also match
// U+017F (long s) with 's'; the scheme and host checks must accept none of those.
// The TypeScript adapter's asciiLower folds exactly the same ASCII letters (A-Z), so the Go
// and TypeScript predicates agree.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// otlpEndpointProtected reports whether headers may travel to endpoint: it is https, or http to
// exactly localhost, a canonical 127.x.x.x address or [::1].
// Accepting localhost by name trusts the local resolver to map it to a loopback address; the
// 127.x.x.x and [::1] literals do not depend on it. It is lexical and fail-closed (anything
// it does not recognise is unprotected) because Go's net/url and the WHATWG URL parser disagree on
// odd inputs (backslashes, userinfo, host folding). It mirrors otlpEndpointProtected in the
// TypeScript adapter; the shared vectors keep the two identical.
func otlpEndpointProtected(endpoint string) bool {
	if len(endpoint) >= 8 && asciiLower(endpoint[:8]) == "https://" {
		return true
	}
	if len(endpoint) < 7 || asciiLower(endpoint[:7]) != "http://" {
		return false
	}
	authority := endpoint[7:]
	if i := strings.IndexAny(authority, "/?#"); i >= 0 {
		authority = authority[:i]
	}
	if strings.Contains(authority, "@") {
		return false
	}
	if rest, ok := strings.CutPrefix(authority, "[::1]"); ok {
		return rest == "" || rest[0] == ':'
	}
	host, _, _ := strings.Cut(authority, ":")
	return asciiLower(host) == "localhost" || otlpLoopbackIPv4.MatchString(host)
}

// ResolveOTLP merges each OTEL routing key (including per-signal endpoints)
// using nonempty environment > file > unset precedence. SHACHAR_TELEMETRY_*
// settings are file-only: a valid marker suppresses all routing despite the
// environment; SignalsOff suppresses its signals in exporter selection. Attributes
// preserve their local/ADD classes and the cap defaults to 100 MiB (0 means none).
// SDKDisabled reflects environment OTEL_SDK_DISABLED=true, which disables both
// network export and local logging. A refused file contributes nothing, including
// no marker, and its Problem is retained for one value-free diagnostic. No values
// are installed in the process environment; callers read the file once.
func ResolveOTLP(getenv func(string) string, f OTLPFile) OTLPSettings {
	pick := func(key string) OTLPValue {
		if ev := getenv(key); ev != "" {
			return OTLPValue{Value: ev, Source: SourceEnv}
		}
		if fv := f.Values[key]; fv != "" {
			return OTLPValue{Value: fv, Source: SourceFile}
		}
		return OTLPValue{}
	}
	s := OTLPSettings{Problem: f.Problem, LocalLogMaxBytes: DefaultLocalLogMaxBytes, SDKDisabled: strings.EqualFold(getenv("OTEL_SDK_DISABLED"), "true")}
	// Defend against an inconsistent manually constructed refused result as well.
	if f.Problem != nil {
		f.Values = nil
	}
	if f.Values[disabledKey] == "true" {
		s.Disabled = true
	} else {
		s.Endpoint = pick(otlpEndpointKey)
		s.Protocol = pick(otlpProtocolKey)
		s.Headers = pick(otlpHeadersKey)
		s.TracesEndpoint = pick(otlpTracesEndpointKey)
		s.MetricsEndpoint = pick(otlpMetricsEndpointKey)
		s.LogsEndpoint = pick(otlpLogsEndpointKey)
	}
	if v := f.Values[signalsOffKey]; v != "" {
		s.SignalsOff = strings.Split(v, ",")
	}
	s.ResourceAttributes, _ = parseResourceAttributes(f.Values[attributesKey])
	s.ResourceAttributesAdd, _ = parseResourceAttributes(f.Values[attributesAddKey])
	if v, ok := f.Values[localLogCapKey]; ok {
		s.LocalLogMaxBytes, _ = parseLocalLogCap(v)
	}
	s.Namespace = f.Values[namespaceFileKey]
	return s
}

// ParseHeaders decodes an OTEL_EXPORTER_OTLP_HEADERS value (comma-separated, percent-encoded
// key=value pairs). The error never includes the input.
func ParseHeaders(s string) (map[string]string, error) {
	m := map[string]string{}
	if s == "" {
		return m, nil
	}
	for _, el := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(el, "=")
		if !ok {
			return nil, errOTLPHeaders
		}
		key, err := url.PathUnescape(k)
		if err != nil {
			return nil, errOTLPHeaders
		}
		val, err := url.PathUnescape(v)
		if err != nil {
			return nil, errOTLPHeaders
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "" {
			return nil, errOTLPHeaders
		}
		m[key] = val
	}
	return m, nil
}

// otlpSignalURL joins the per-signal path onto an OTLP/HTTP base endpoint.
func otlpSignalURL(endpoint, signal string) (string, bool) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	return u.JoinPath("v1", signal).String(), true
}

// otlpWrite and otlpFsync are passed to fspath.WriteFileAt (Write, Fsync) and otlpOpenDirAt to
// fspath.OpenChildDir (OpenAt), so a test can force a failure or swap a component; nothing
// outside a test reassigns them.
var (
	otlpWrite     = unix.Write
	otlpFsync     = unix.Fsync
	otlpOpenDirAt = unix.Openat
)

// openOTLPChild opens the directory name inside dirFd without following a link, creating it 0700
// when missing. shown is the full path used in errors. The caller keeps ownership of dirFd.
func openOTLPChild(dirFd int, name, shown string) (int, error) {
	fd, err := fspath.OpenChildDir(dirFd, name, fspath.ChildDirOptions{Mode: 0o700, Access: otlpDirFlags, OpenAt: otlpOpenDirAt})
	if err == nil {
		return fd, nil
	}
	var r *fspath.RefusedError
	var op *fspath.OpError
	switch {
	case errors.As(err, &r) && r.Kind == fspath.ChildSymlink:
		return -1, fmt.Errorf("%s is a symbolic link; refusing to write through it", shown)
	case errors.As(err, &r) && r.Kind == fspath.ChildChanged:
		return -1, fmt.Errorf("%s changed during the walk; refusing to write through it", shown)
	case errors.As(err, &r):
		return -1, fmt.Errorf("%s is not a directory", shown)
	case errors.As(err, &op):
		return -1, fmt.Errorf("%s %s: %w", op.Op, shown, op.Err)
	}
	return -1, err
}

// openOTLPDir walks dir from "/" relative to each opened directory, never following a link and
// creating missing components 0700, so a component swapped for a link mid-walk is refused and the
// temp-file create and rename that follow happen in the directory that was checked. The caller
// closes the returned descriptor.
func openOTLPDir(dir string) (int, error) {
	fd, err := unix.Open("/", otlpDirFlags, 0)
	if err != nil {
		return -1, fmt.Errorf("open /: %w", err)
	}
	cur := "/"
	for _, el := range strings.Split(strings.TrimPrefix(dir, "/"), "/") {
		if el == "" {
			continue
		}
		cur = filepath.Join(cur, el)
		next, err := openOTLPChild(fd, el, cur)
		_ = unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

// otlpUnchanged reports whether name in dirFd is a regular 0600 file holding exactly content.
func otlpUnchanged(dirFd int, name string, content []byte) (unchanged bool) {
	fd, err := unix.Openat(dirFd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() {
		if err := f.Close(); err != nil {
			unchanged = false
		}
	}()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(content))+1))
	return err == nil && bytes.Equal(data, content)
}

// WriteOTLPFile atomically writes content to path as a 0600 file, creating missing parent
// directories 0700. It refuses any symbolic-link parent component and leaves an already-correct
// file untouched. Errors carry the path at most, never content. Every step after the walk is
// relative to the opened parent directory descriptor, so nothing is checked by path and then
// written by path. On Linux the walk needs only search permission on each ancestor (O_PATH);
// on other platforms (darwin) it opens each ancestor O_RDONLY, so every ancestor must also be
// readable — an execute-only ancestor such as a 0711 home is refused there.
func WriteOTLPFile(path string, content []byte) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("config file path %q is not absolute", path)
	}
	path = filepath.Clean(path)
	name := filepath.Base(path)
	if name == "/" {
		return fmt.Errorf("config file path %q has no file name", path)
	}
	dirFd, err := openOTLPDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFd) }()
	if otlpUnchanged(dirFd, name, content) {
		return nil
	}
	if err := fspath.WriteFileAt(dirFd, name, content, fspath.WriteOptions{
		Perm: 0o600, Temp: fspath.TempName{Infix: ".", Suffix: ".tmp"},
		Write: otlpWrite, Fsync: otlpFsync,
	}); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
