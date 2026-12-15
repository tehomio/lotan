package telemetry

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	disabledKey      = "SHACHAR_TELEMETRY_DISABLED"
	signalsOffKey    = "SHACHAR_TELEMETRY_SIGNALS_OFF"
	attributesKey    = "SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES"
	attributesAddKey = "SHACHAR_TELEMETRY_RESOURCE_ATTRIBUTES_ADD"
	localLogCapKey   = "SHACHAR_TELEMETRY_LOCAL_LOG_MAX_BYTES"
	// DefaultLocalLogMaxBytes is the file's default total local-log disk cap (100 MiB).
	DefaultLocalLogMaxBytes int64 = 104857600

	// legacyFileKeyPrefix and lotanFileKeyPrefix are the two spellings of the
	// file-only keys. The reader accepts either per key (both for one key is a
	// duplicate); OTLPFile.Values and the constants above use the legacy one.
	legacyFileKeyPrefix = "SHACHAR_TELEMETRY_"
	lotanFileKeyPrefix  = "LOTAN_TELEMETRY_"
	// namespaceFileKey is the file-only telemetry namespace (tevel or lotan)
	// a lotan-namespace file carries, read by the Lotan harness extension when
	// its environment names none.
	namespaceFileKey = "LOTAN_TELEMETRY_NAMESPACE"
)

// fileOnlyKeys are the file-only keys under their legacy spelling.
var fileOnlyKeys = [...]string{disabledKey, signalsOffKey, attributesKey, attributesAddKey, localLogCapKey}

// lotanFileKey returns the LOTAN_TELEMETRY_* spelling of a file-only key.
func lotanFileKey(k string) string {
	return lotanFileKeyPrefix + strings.TrimPrefix(k, legacyFileKeyPrefix)
}

// foldFileKeys rewrites every LOTAN_TELEMETRY_* file-only key in values to its
// SHACHAR_TELEMETRY_* spelling, in place. It refuses (RuleDuplicateKey) a key
// present under both spellings, and reports whether any lotan spelling was
// seen.
func foldFileKeys(values map[string]string) (lotan bool, rule string) {
	for _, k := range fileOnlyKeys {
		lk := lotanFileKey(k)
		v, ok := values[lk]
		if !ok {
			continue
		}
		if _, dup := values[k]; dup {
			return false, RuleDuplicateKey
		}
		delete(values, lk)
		values[k] = v
		lotan = true
	}
	if _, ok := values[namespaceFileKey]; ok {
		lotan = true
	}
	return lotan, ""
}

var endpointFileKeys = [...]string{otlpEndpointKey, otlpTracesEndpointKey, otlpMetricsEndpointKey, otlpLogsEndpointKey}

// otlpSignalNames are the lower-case signal names, in traces, metrics, logs
// order, that SHACHAR_TELEMETRY_SIGNALS_OFF lists and OTLP/HTTP paths use.
var otlpSignalNames = []string{"traces", "metrics", "logs"}

func parseLocalLogCap(s string) (int64, error) {
	if s == "" || strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0, fmt.Errorf("%s: decimal integer", localLogCapKey)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: integer range", localLogCapKey)
	}
	return n, nil
}

func validateUserFile(values map[string]string) string {
	if v, ok := values[namespaceFileKey]; ok && v != NamespaceTevel && v != NamespaceLotan {
		return namespaceFileKey + ": namespace"
	}
	if v, ok := values[disabledKey]; ok {
		if v != "true" {
			return disabledKey + ": marker"
		}
		for _, k := range otlpFileKeys {
			if strings.HasPrefix(k, "OTEL_EXPORTER_OTLP_") || k == signalsOffKey {
				if _, ok := values[k]; ok {
					return disabledKey + ": routing"
				}
			}
		}
	}
	if v, ok := values[signalsOffKey]; ok {
		seen := map[string]bool{}
		for _, signal := range strings.Split(v, ",") {
			if !slices.Contains(otlpSignalNames, signal) || seen[signal] {
				return signalsOffKey + ": signals"
			}
			seen[signal] = true
		}
	}
	if v, ok := values[localLogCapKey]; ok {
		if _, err := parseLocalLogCap(v); err != nil {
			return err.Error()
		}
	}
	local, err := parseResourceAttributes(values[attributesKey])
	if err != nil {
		return attributesKey + ": " + err.Error()
	}
	add, err := parseResourceAttributes(values[attributesAddKey])
	if err != nil {
		return attributesAddKey + ": " + err.Error()
	}
	if err := ValidateResourceAttributes(local, add); err != nil {
		return attributesKey + "/" + attributesAddKey + ": " + err.Error()
	}
	return ""
}

// FileConfig is the complete user-file-format writer input. Disabled emits the
// file-only true marker, incompatible with any endpoint, protocol, header or
// SignalsOff. Endpoint/Protocol and credential/static Headers preserve today's
// three keys; the three signal endpoints are optional. CredentialHeader and
// CredentialValue form the first percent-encoded header, then Headers in name
// order; a case-insensitive credential collision is refused. SignalsOff is a
// nonempty duplicate-free subset of traces,metrics,logs when supplied.
// ResourceAttributes may override base resources; ResourceAttributesAdd may only
// add. Their union has at most 16 keys with the ValidateResourceAttributes bounds.
// LocalLogMaxBytes nil omits the cap (100 MiB default); nonnil accepts >=0, with
// zero disabling local writes. Namespace NamespaceLotan spells the file-only
// keys LOTAN_TELEMETRY_* and adds LOTAN_TELEMETRY_NAMESPACE=lotan; any other
// value (the default) keeps today's SHACHAR_TELEMETRY_* bytes exactly.
// SHACHAR_TELEMETRY_* keys are file-only, never
// honoured from the environment. Empty fields are omitted. No credential source
// is consulted here: init alone obtains credentials and atomically writes with
// WriteOTLPFile. See ReadOTLPFile and ResolveOTLP for refusals and precedence.
type FileConfig struct {
	Disabled                                                          bool
	Endpoint, TracesEndpoint, MetricsEndpoint, LogsEndpoint, Protocol string
	CredentialHeader, CredentialValue                                 string
	Headers                                                           map[string]string
	SignalsOff                                                        []string
	ResourceAttributes, ResourceAttributesAdd                         map[string]string
	LocalLogMaxBytes                                                  *int64
	Namespace                                                         string
}

func encodeFilePairs(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, url.PathEscape(k)+"="+url.PathEscape(m[k]))
	}
	return strings.Join(pairs, ",")
}

// validHeaderName reports whether name is a nonempty RFC 7230 field-name token.
// It excludes '=', ',' and whitespace, so the reader's first-'=' split recovers
// exactly the name the credential-collision check compared.
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if ('a' > c || c > 'z') && ('A' > c || c > 'Z') && ('0' > c || c > '9') && strings.IndexByte("!#$%&'*+-.^_`|~", c) < 0 {
			return false
		}
	}
	return true
}

// RenderOTLPFile renders user-file-format deterministically in fixed key order
// (today's endpoint, protocol, headers first, then signal endpoints, marker,
// signals-off, local and ADD attributes, cap), omitting empty fields. Header
// names/values use url.PathEscape, credential first, static names sorted. Today's
// Authorization/Bearer configuration produces exactly today's three lines.
// The result must pass the reader's grammar, marker/routing, signals, cap,
// attribute and header/cleartext-endpoint refusals and 16 KiB size limit; errors
// return no bytes and never contain values. Files with a marker cannot retain
// credentials. Attribute strings are bounded before encoding, without trimming.
// This function does not write, read credentials or modify the environment;
// SHACHAR_TELEMETRY_* settings are honoured only from the resulting accepted file.
func RenderOTLPFile(c FileConfig) ([]byte, error) {
	if err := ValidateResourceAttributes(c.ResourceAttributes, c.ResourceAttributesAdd); err != nil {
		return nil, err
	}
	values := map[string]string{
		otlpEndpointKey: c.Endpoint, otlpProtocolKey: c.Protocol,
		otlpTracesEndpointKey: c.TracesEndpoint, otlpMetricsEndpointKey: c.MetricsEndpoint, otlpLogsEndpointKey: c.LogsEndpoint,
		attributesKey: encodeFilePairs(c.ResourceAttributes), attributesAddKey: encodeFilePairs(c.ResourceAttributesAdd),
	}
	headers := []string{}
	if (c.CredentialHeader == "") != (c.CredentialValue == "") {
		return nil, fmt.Errorf("%s: credential pair", otlpHeadersKey)
	}
	if c.CredentialHeader != "" {
		// The value is encoded as supplied: legacy init wrote any printable token,
		// trailing spaces included, and the reader accepts it (trimming on read).
		if !validHeaderName(c.CredentialHeader) {
			return nil, fmt.Errorf("%s: credential name", otlpHeadersKey)
		}
		headers = append(headers, url.PathEscape(c.CredentialHeader)+"="+url.PathEscape(c.CredentialValue))
	}
	for k, v := range c.Headers {
		if !validHeaderName(k) {
			return nil, fmt.Errorf("%s: header name", otlpHeadersKey)
		}
		if strings.TrimSpace(v) != v {
			return nil, fmt.Errorf("%s: header whitespace", otlpHeadersKey)
		}
		if c.CredentialHeader != "" && asciiLower(k) == asciiLower(c.CredentialHeader) {
			return nil, fmt.Errorf("%s: credential collision", otlpHeadersKey)
		}
	}
	if static := encodeFilePairs(c.Headers); static != "" {
		headers = append(headers, static)
	}
	values[otlpHeadersKey] = strings.Join(headers, ",")
	if c.Disabled {
		values[disabledKey] = "true"
	}
	if len(c.SignalsOff) > 0 {
		values[signalsOffKey] = strings.Join(c.SignalsOff, ",")
	}
	if c.LocalLogMaxBytes != nil {
		values[localLogCapKey] = strconv.FormatInt(*c.LocalLogMaxBytes, 10)
	}
	lotan := c.Namespace == NamespaceLotan
	var b strings.Builder
	for _, k := range otlpFileKeys {
		if v := values[k]; v != "" {
			if lotan && strings.HasPrefix(k, legacyFileKeyPrefix) {
				k = lotanFileKey(k)
			}
			if !utf8.ValidString(v) || strings.ContainsAny(v, "\r\n") {
				return nil, fmt.Errorf("%s: grammar", k)
			}
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(v)
			b.WriteByte('\n')
		}
	}
	if lotan {
		b.WriteString(namespaceFileKey + "=" + NamespaceLotan + "\n")
	}
	data := []byte(b.String())
	if len(data) > maxOTLPFileSize {
		return nil, fmt.Errorf("telemetry config: %s", RuleSize)
	}
	if _, rule := parseOTLPFile(data); rule != "" {
		return nil, fmt.Errorf("telemetry config: %s", rule)
	}
	return data, nil
}
