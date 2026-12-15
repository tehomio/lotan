package config

import (
	"errors"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
)

// Telemetry is the [telemetry] table: whether telemetry is on, where `shachar
// init` obtains the export credential, where signals are sent and how, and
// the local-log cap. It holds no credential itself (credential_env names a
// variable, credential_file a path, the vault keys a Vault secret).
//
// LAYER CLASSES. enabled, namespace and [telemetry.attributes] are
// COMMITTABLE: a committed layer may turn telemetry off, choose the telemetry
// namespace (a later local layer overrides it), and may add resource
// attributes (committed-class, see telemetry_attributes.go). EVERY OTHER KEY IS
// LOCAL-ONLY, and stricter than any other key: those values decide which Vault
// host receives the operator's Vault token, which credential is read, and
// which endpoint every harness session on the machine then sends it to. A
// committed layer may not define any of them, in any TOML spelling
// (refuseCommittedTelemetry). The local layer is the home-local one
// (LocalLayerName), trusted by ownership, type, path and mode; the legacy
// repository-relative layer is never loaded, so there is no unconfirmed local
// layer to refuse it in. Layers merge key by key like every other table
// ([telemetry.headers] included), and enabled resolves by ordinary layer
// order, so a local false beats a committed true.
//
// Every refusal names the key and NEVER the value: the table routes a
// credential, and a refusal is printed wherever the load error is captured.
type Telemetry struct {
	// Enabled is the kill switch (committable; default true). False means
	// init contacts no credential source and writes the disabled marker.
	Enabled bool `toml:"enabled"`
	// Namespace is the telemetry naming scheme (committable; default
	// TelemetryNamespaceTevel, which is also what an empty value reads as):
	// "tevel" keeps today's tevel.* names, "lotan" selects the lotan.* ones.
	// Any other value is refused naming telemetry.namespace. Layers resolve
	// it by ordinary layer order, so a local layer overrides a committed one.
	Namespace string `toml:"namespace"`
	// OTLPEndpoint is the general OTLP endpoint (local-only; default unset).
	// Like the three per-signal endpoints it must be an absolute URL with a
	// host, no user info and no display-unsafe character, with scheme https,
	// or http only to localhost, a canonical 127.x.x.x literal or [::1]
	// (isOTLPEndpointURL).
	OTLPEndpoint string `toml:"otlp_endpoint"`
	// OTLPProtocol is the OTLP transport (local-only): "http/protobuf" (the
	// default, and what an empty value reads as) or "grpc"; any other value
	// is refused.
	OTLPProtocol string `toml:"otlp_protocol"`
	// TracesEndpoint, MetricsEndpoint and LogsEndpoint are the per-signal
	// endpoints (local-only; default unset), under the otlp_endpoint rule.
	TracesEndpoint  string `toml:"traces_endpoint"`
	MetricsEndpoint string `toml:"metrics_endpoint"`
	LogsEndpoint    string `toml:"logs_endpoint"`
	// TracesEnabled, MetricsEnabled and LogsEnabled switch one signal off
	// (local-only; default true).
	TracesEnabled  bool `toml:"traces_enabled"`
	MetricsEnabled bool `toml:"metrics_enabled"`
	LogsEnabled    bool `toml:"logs_enabled"`
	// VaultAddress is the Vault server the credential is read from, an
	// absolute https URL with a host (local-only). With VaultSecret and
	// VaultField it forms the vault credential source: all three or none.
	VaultAddress string `toml:"vault_address"`
	// VaultSecret is the KV path of the credential (local-only).
	VaultSecret string `toml:"vault_secret"`
	// VaultField is the field inside VaultSecret holding the credential
	// (local-only).
	VaultField string `toml:"vault_field"`
	// CredentialEnv names the environment variable init reads the
	// credential from, the env source (local-only; an environment variable
	// name, [A-Za-z_][A-Za-z0-9_]*).
	CredentialEnv string `toml:"credential_env"`
	// CredentialFile is the absolute path init reads the credential from,
	// the file source (local-only).
	CredentialFile string `toml:"credential_file"`
	// CredentialHeader is the header the credential is sent in (local-only;
	// default "Authorization"; an RFC 7230 token). Set to anything but the
	// default without an endpoint it is refused.
	CredentialHeader string `toml:"credential_header"`
	// CredentialPrefix precedes the credential in that header (local-only;
	// default "Bearer "; no control, format or line/paragraph separator
	// character). Set to anything but the default without an endpoint it is
	// refused.
	CredentialPrefix string `toml:"credential_prefix"`
	// Headers are static headers sent with every export ([telemetry.headers],
	// local-only; default none). Names are RFC 7230 tokens; values carry no
	// control, format or line/paragraph separator character and no leading
	// or trailing space. Under otlp_protocol grpc they are also gRPC metadata
	// (checkTelemetryGRPCMetadata), as are credential_header and
	// credential_prefix while a credential source is set. Any header without
	// an endpoint is refused, and so
	// is one whose name equals credential_header ignoring ASCII case while a
	// credential source is set.
	Headers map[string]string `toml:"headers"`
	// LocalAttributes and CommittedAttributes are the [telemetry.attributes]
	// resource attributes by layer class (a key set in both appears only in
	// LocalAttributes). Not decoded by the struct decoder:
	// captureTelemetryAttributes fills them per layer class and
	// validateTelemetryAttributes bounds them (telemetry_attributes.go). Both
	// stay nil when no layer sets an attribute.
	LocalAttributes     map[string]string `toml:"-"`
	CommittedAttributes map[string]string `toml:"-"`
	// LocalLogMaxBytes caps the disk the local log uses while telemetry is
	// off (local-only; default 104857600; 0 writes nothing; negative is
	// refused).
	LocalLogMaxBytes int64 `toml:"local_log_max_bytes"`
}

// telemetryURLRule is the refusal rule for vault_address (isHTTPSURLWithHost).
const telemetryURLRule = "be an absolute https URL with a host, no user info and no bidi control, " +
	"format, control or line/paragraph separator character"

// telemetryEndpointRule is the refusal rule for the four endpoint keys
// (isOTLPEndpointURL).
const telemetryEndpointRule = "be an absolute https URL, or an http URL to localhost, a canonical 127.x.x.x " +
	"address or [::1], with a host, no user info and no bidi control, format, control or line/paragraph " +
	"separator character"

const (
	// TelemetryNamespaceTevel is the default [telemetry] namespace.
	TelemetryNamespaceTevel = "tevel"
	// TelemetryNamespaceLotan is the Lotan [telemetry] namespace.
	TelemetryNamespaceLotan = "lotan"
)

const (
	// TelemetryProtocolHTTPProtobuf is the default [telemetry] otlp_protocol.
	TelemetryProtocolHTTPProtobuf = "http/protobuf"
	// TelemetryProtocolGRPC is the OTLP/gRPC [telemetry] otlp_protocol.
	TelemetryProtocolGRPC = "grpc"
)

// Defaults of the [telemetry] keys that have one.
const (
	defaultTelemetryCredentialHeader = "Authorization"
	defaultTelemetryCredentialPrefix = "Bearer "
	defaultTelemetryLocalLogMaxBytes = int64(104857600)
)

// Credential source kinds CredentialSource reports.
const (
	telemetrySourceVault = "vault"
	telemetrySourceEnv   = "env"
	telemetrySourceFile  = "file"
)

// DefaultTelemetry returns the built-in [telemetry] defaults: enabled with
// every signal on, no endpoint (no destination), no credential source, the
// http/protobuf protocol, the Authorization header with the "Bearer "
// prefix, and a 100 MiB local-log cap.
func DefaultTelemetry() Telemetry {
	return Telemetry{
		Enabled:          true,
		Namespace:        TelemetryNamespaceTevel,
		OTLPProtocol:     TelemetryProtocolHTTPProtobuf,
		TracesEnabled:    true,
		MetricsEnabled:   true,
		LogsEnabled:      true,
		CredentialHeader: defaultTelemetryCredentialHeader,
		CredentialPrefix: defaultTelemetryCredentialPrefix,
		LocalLogMaxBytes: defaultTelemetryLocalLogMaxBytes,
	}
}

// Configured reports whether the table names a telemetry destination: true
// when any endpoint (otlp_endpoint or a per-signal one) is set. A credential
// source is not required; an endpoint alone is a valid destination.
func (t Telemetry) Configured() bool {
	return t.OTLPEndpoint != "" || t.TracesEndpoint != "" || t.MetricsEndpoint != "" || t.LogsEndpoint != ""
}

// CredentialSource returns the inferred credential source of a validated
// table: "vault" (the vault triple), "env" (credential_env), "file"
// (credential_file), or "" for none. validateTelemetry admits at most one.
func (t Telemetry) CredentialSource() string {
	switch {
	case t.VaultAddress != "" || t.VaultSecret != "" || t.VaultField != "":
		return telemetrySourceVault
	case t.CredentialEnv != "":
		return telemetrySourceEnv
	case t.CredentialFile != "":
		return telemetrySourceFile
	}
	return ""
}

var (
	// telemetryVaultSecretPattern and telemetryVaultFieldPattern restrict the
	// first character to a letter, digit or '_': in particular neither value
	// may begin with "-", so neither can be read as a flag of the Vault
	// command it is handed to.
	telemetryVaultSecretPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
	telemetryVaultFieldPattern  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	// telemetryEnvNamePattern is an environment variable name.
	telemetryEnvNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// validateTelemetry refuses a table that is inconsistent or carries a value
// the init step must not use. It runs once, on the MERGED configuration:
// layers merge key by key like every other table, so a table may be assembled
// from several layers (each of which already passed the committed refusal),
// and consistency is judged on the result. Every refusal names the key and
// NEVER the value.
//
// The rules, in the order they are checked: namespace is tevel (an empty
// value reads as it) or lotan; otlp_protocol is http/protobuf
// (an empty value reads as it) or grpc; local_log_max_bytes is >= 0; each set
// endpoint follows the endpoint rule; the vault triple is all-or-none and
// well-formed; credential_env is a variable name and credential_file an
// absolute path; at most one credential source is set; credential_header,
// credential_prefix and every static header are well-formed (under grpc also
// as gRPC metadata, checkTelemetryGRPCMetadata); a credential source, a
// non-default credential_header or credential_prefix, or a static
// header needs an endpoint; and while a credential source is set no static
// header may be named credential_header ignoring ASCII case. An endpoint
// alone is valid, and today's four-key vault table is unchanged.
func validateTelemetry(section Telemetry) (Telemetry, error) {
	ns, err := resolveTelemetryNamespace(section.Namespace)
	if err != nil {
		return Telemetry{}, err
	}
	section.Namespace = ns
	if section.OTLPProtocol == "" {
		section.OTLPProtocol = TelemetryProtocolHTTPProtobuf
	}
	if section.OTLPProtocol != TelemetryProtocolHTTPProtobuf && section.OTLPProtocol != TelemetryProtocolGRPC {
		return Telemetry{}, errs.Configf("telemetry.otlp_protocol must be %q or %q",
			TelemetryProtocolHTTPProtobuf, TelemetryProtocolGRPC)
	}
	if section.LocalLogMaxBytes < 0 {
		return Telemetry{}, errs.Configf("telemetry.local_log_max_bytes must be an integer >= 0 (0 writes nothing)")
	}
	for _, e := range telemetryEndpoints(section) {
		if e.value != "" && !isOTLPEndpointURL(e.value) {
			return Telemetry{}, errs.Configf("telemetry.%s must %s", e.key, telemetryEndpointRule)
		}
	}
	if err := checkTelemetryVault(section); err != nil {
		return Telemetry{}, err
	}
	if err := checkTelemetryCredential(section); err != nil {
		return Telemetry{}, err
	}
	if err := checkTelemetryHeaders(section); err != nil {
		return Telemetry{}, err
	}
	if err := checkTelemetryNeedsEndpoint(section); err != nil {
		return Telemetry{}, err
	}
	return section, nil
}

// ValidateTelemetry applies the [telemetry] validation Load applies to the
// merged table (validateTelemetry) to a Telemetry a caller built itself. Such a
// caller may set only some keys (the local-layer seed sets today's five), so a
// zero CredentialHeader or CredentialPrefix is judged as its default; the
// returned value keeps every field as given except an empty OTLPProtocol,
// which reads as http/protobuf. A refusal names the key, never the value.
func ValidateTelemetry(section Telemetry) (Telemetry, error) {
	probe := section
	if probe.CredentialHeader == "" {
		probe.CredentialHeader = defaultTelemetryCredentialHeader
	}
	if probe.CredentialPrefix == "" {
		probe.CredentialPrefix = defaultTelemetryCredentialPrefix
	}
	checked, err := validateTelemetry(probe)
	if err != nil {
		return Telemetry{}, err
	}
	section.OTLPProtocol = checked.OTLPProtocol
	return section, nil
}

// resolveTelemetryNamespace returns the effective [telemetry] namespace of
// value: TelemetryNamespaceTevel for "", value itself when it is tevel or
// lotan, and a refusal naming telemetry.namespace otherwise.
func resolveTelemetryNamespace(value string) (string, error) {
	switch value {
	case "":
		return TelemetryNamespaceTevel, nil
	case TelemetryNamespaceTevel, TelemetryNamespaceLotan:
		return value, nil
	}
	return "", errs.Configf("telemetry.namespace must be %q or %q", TelemetryNamespaceTevel, TelemetryNamespaceLotan)
}

// telemetryKeyValue is one [telemetry] key and its value.
type telemetryKeyValue struct{ key, value string }

// telemetryEndpoints returns the four endpoint keys in declaration order.
func telemetryEndpoints(t Telemetry) []telemetryKeyValue {
	return []telemetryKeyValue{
		{"otlp_endpoint", t.OTLPEndpoint},
		{"traces_endpoint", t.TracesEndpoint},
		{"metrics_endpoint", t.MetricsEndpoint},
		{"logs_endpoint", t.LogsEndpoint},
	}
}

// checkTelemetryVault refuses a partial vault triple, naming every missing
// key, then checks the format of a complete one in key order.
func checkTelemetryVault(section Telemetry) error {
	var set, missing []string
	for _, k := range []telemetryKeyValue{
		{"vault_address", section.VaultAddress},
		{"vault_secret", section.VaultSecret},
		{"vault_field", section.VaultField},
	} {
		if k.value == "" {
			missing = append(missing, "telemetry."+k.key)
		} else {
			set = append(set, "telemetry."+k.key)
		}
	}
	if len(set) == 0 {
		return nil
	}
	if len(missing) > 0 {
		return errs.Configf(
			"%s must be set: telemetry.vault_address, telemetry.vault_secret and telemetry.vault_field "+
				"are set together or not at all (the merged [telemetry] sets %s)",
			strings.Join(missing, ", "), strings.Join(set, ", "))
	}
	for _, check := range []struct {
		key, rule string
		ok        bool
	}{
		{"vault_address", telemetryURLRule, isHTTPSURLWithHost(section.VaultAddress)},
		{"vault_secret", "match " + telemetryVaultSecretPattern.String() +
			" (letters, digits, '_', '.', '/' and '-'; the first character must be a letter, digit or '_')",
			telemetryVaultSecretPattern.MatchString(section.VaultSecret)},
		{"vault_field", "match " + telemetryVaultFieldPattern.String() +
			" (letters, digits, '_', '.' and '-'; the first character must be a letter, digit or '_')",
			telemetryVaultFieldPattern.MatchString(section.VaultField)},
	} {
		if !check.ok {
			return errs.Configf("telemetry.%s must %s", check.key, check.rule)
		}
	}
	return nil
}

// telemetrySourceKeys returns the keys of every credential source the table
// sets: the vault triple as telemetry.vault_address, then credential_env and
// credential_file.
func telemetrySourceKeys(section Telemetry) []string {
	var keys []string
	if section.VaultAddress != "" || section.VaultSecret != "" || section.VaultField != "" {
		keys = append(keys, "telemetry.vault_address")
	}
	if section.CredentialEnv != "" {
		keys = append(keys, "telemetry.credential_env")
	}
	if section.CredentialFile != "" {
		keys = append(keys, "telemetry.credential_file")
	}
	return keys
}

// checkTelemetryCredential checks credential_env and credential_file, then
// that at most one credential source is set (naming every one that is).
func checkTelemetryCredential(section Telemetry) error {
	if section.CredentialEnv != "" && !telemetryEnvNamePattern.MatchString(section.CredentialEnv) {
		return errs.Configf("telemetry.credential_env must name an environment variable (match %s)",
			telemetryEnvNamePattern.String())
	}
	if section.CredentialFile != "" &&
		(!filepath.IsAbs(section.CredentialFile) || strings.ContainsRune(section.CredentialFile, 0)) {
		return errs.Configf("telemetry.credential_file must be an absolute path")
	}
	if keys := telemetrySourceKeys(section); len(keys) > 1 {
		return errs.Configf("%s: at most one credential source may be set (the vault keys, "+
			"telemetry.credential_env or telemetry.credential_file)", strings.Join(keys, ", "))
	}
	return nil
}

// checkTelemetryHeaders checks credential_header, credential_prefix and every
// static header (in name order) against what telemetry.RenderOTLPFile can
// encode: a header name is an RFC 7230 token, a header value has no leading or
// trailing space, and neither a value nor the prefix carries a control,
// format or line/paragraph separator character. A static header named like
// credential_header ignoring ASCII case is refused while a credential source
// is set, because the credential header would then be sent twice.
func checkTelemetryHeaders(section Telemetry) error {
	if !validTelemetryHeaderName(section.CredentialHeader) {
		return errs.Configf("telemetry.credential_header must be an HTTP header name (an RFC 7230 token)")
	}
	if strings.IndexFunc(section.CredentialPrefix, displayUnsafe) >= 0 {
		return errs.Configf("telemetry.credential_prefix must not carry a bidi control, format, control or " +
			"line/paragraph separator character")
	}
	names := slices.Sorted(maps.Keys(section.Headers))
	sourced := len(telemetrySourceKeys(section)) > 0
	for _, name := range names {
		if !validTelemetryHeaderName(name) {
			return errs.Configf("telemetry.headers key %+q must be an HTTP header name (an RFC 7230 token)", name)
		}
		value := section.Headers[name]
		if strings.IndexFunc(value, displayUnsafe) >= 0 || strings.TrimSpace(value) != value {
			return errs.Configf("telemetry.headers.%s must have no leading or trailing space and no bidi "+
				"control, format, control or line/paragraph separator character", name)
		}
		if sourced && asciiLowerTelemetry(name) == asciiLowerTelemetry(section.CredentialHeader) {
			return errs.Configf("telemetry.headers.%s names telemetry.credential_header (ignoring ASCII case) "+
				"while a credential source is set; the credential header is sent from the source", name)
		}
	}
	if section.OTLPProtocol == TelemetryProtocolGRPC {
		return checkTelemetryGRPCMetadata(section, names, sourced)
	}
	return nil
}

// telemetryGRPCNameRule and telemetryGRPCValueRule are the gRPC metadata
// rules checkTelemetryGRPCMetadata applies.
const (
	telemetryGRPCNameRule = "be a gRPC metadata key under otlp_protocol \"grpc\" (after ASCII lowercasing " +
		"only 0-9, a-z, '-', '_' and '.')"
	telemetryGRPCValueRule = "carry only printable ASCII (0x20-0x7E) under otlp_protocol \"grpc\", " +
		"unless the header name ends in -bin"
)

// checkTelemetryGRPCMetadata applies, under otlp_protocol grpc, the rules
// grpc-go enforces on metadata (the gRPC exporters send headers as metadata,
// and a header grpc-go rejects fails every export request): a key, after ASCII
// lowercasing, holds only 0-9, a-z, '-', '_' and '.', and the value of a key
// not ending in "-bin" holds only printable ASCII. It checks every static
// header (names is their sorted names) and, while a credential source is set,
// credential_header and credential_prefix (the prefix begins the credential
// header's value). The HTTP rules checkTelemetryHeaders applies first still
// hold; these only narrow them.
func checkTelemetryGRPCMetadata(section Telemetry, names []string, sourced bool) error {
	if sourced {
		if !validTelemetryGRPCKey(section.CredentialHeader) {
			return errs.Configf("telemetry.credential_header must %s", telemetryGRPCNameRule)
		}
		if !telemetryGRPCBinaryKey(section.CredentialHeader) && !printableASCIITelemetry(section.CredentialPrefix) {
			return errs.Configf("telemetry.credential_prefix must %s", telemetryGRPCValueRule)
		}
	}
	for _, name := range names {
		if !validTelemetryGRPCKey(name) {
			return errs.Configf("telemetry.headers key %+q must %s", name, telemetryGRPCNameRule)
		}
		if !telemetryGRPCBinaryKey(name) && !printableASCIITelemetry(section.Headers[name]) {
			return errs.Configf("telemetry.headers.%s must %s", name, telemetryGRPCValueRule)
		}
	}
	return nil
}

// validTelemetryGRPCKey reports whether name, lowercased in ASCII as grpc-go
// lowercases metadata keys, is a key grpc-go accepts: nonempty, only 0-9,
// a-z, '-', '_' and '.'.
func validTelemetryGRPCKey(name string) bool {
	if name == "" {
		return false
	}
	lower := asciiLowerTelemetry(name)
	for i := range len(lower) {
		c := lower[i]
		if ('a' > c || c > 'z') && ('0' > c || c > '9') && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

// telemetryGRPCBinaryKey reports whether name is a binary gRPC metadata key
// (ends in "-bin" ignoring ASCII case), whose value grpc-go base64-encodes and
// so does not restrict.
func telemetryGRPCBinaryKey(name string) bool {
	return strings.HasSuffix(asciiLowerTelemetry(name), "-bin")
}

// printableASCIITelemetry reports whether every byte of s is printable ASCII
// (0x20-0x7E), the bytes grpc-go accepts in a non-binary metadata value.
func printableASCIITelemetry(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// checkTelemetryNeedsEndpoint refuses, when no endpoint is set, every key
// that only means something with one: a credential source, a non-default
// credential_header or credential_prefix, or a static header. The defaults
// cannot be told apart from an explicit default after the merge, so only a
// changed value counts as set.
func checkTelemetryNeedsEndpoint(section Telemetry) error {
	if section.Configured() {
		return nil
	}
	keys := telemetrySourceKeys(section)
	if section.CredentialHeader != defaultTelemetryCredentialHeader {
		keys = append(keys, "telemetry.credential_header")
	}
	if section.CredentialPrefix != defaultTelemetryCredentialPrefix {
		keys = append(keys, "telemetry.credential_prefix")
	}
	if len(section.Headers) > 0 {
		keys = append(keys, "telemetry.headers")
	}
	if len(keys) == 0 {
		return nil
	}
	return errs.Configf("%s needs an endpoint: set telemetry.otlp_endpoint or a per-signal endpoint "+
		"(telemetry.traces_endpoint, telemetry.metrics_endpoint, telemetry.logs_endpoint)", strings.Join(keys, ", "))
}

// validTelemetryHeaderName mirrors telemetry.validHeaderName (which this
// package cannot import): a nonempty RFC 7230 field-name token, so no '=',
// ',', space or non-ASCII byte.
func validTelemetryHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if ('a' > c || c > 'z') && ('A' > c || c > 'Z') && ('0' > c || c > '9') &&
			strings.IndexByte("!#$%&'*+-.^_`|~", c) < 0 {
			return false
		}
	}
	return true
}

// asciiLowerTelemetry lowercases only 'A'-'Z', mirroring telemetry.asciiLower:
// strings.ToLower and strings.EqualFold also fold non-ASCII letters (U+212A
// KELVIN SIGN to 'k'), which "ignoring ASCII case" must not.
func asciiLowerTelemetry(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// telemetryLoopbackIPv4 is a canonical 127.x.x.x literal, the same pattern as
// telemetry.otlpLoopbackIPv4.
var telemetryLoopbackIPv4 = regexp.MustCompile(`^127(\.(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])){3}$`)

// otlpEndpointProtected mirrors telemetry.otlpEndpointProtected, which is
// unexported and lives in a package config does not import (it would pull the
// OTel exporters into every config consumer): endpoint is https, or http to exactly localhost, a
// canonical 127.x.x.x literal or [::1]. It is lexical and fail-closed.
// TestTelemetryEndpointRuleAgreesWithSharedVectors pins its agreement with the
// telemetry package through user-config-vectors.json.
func otlpEndpointProtected(endpoint string) bool {
	if len(endpoint) >= 8 && asciiLowerTelemetry(endpoint[:8]) == "https://" {
		return true
	}
	if len(endpoint) < 7 || asciiLowerTelemetry(endpoint[:7]) != "http://" {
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
	return asciiLowerTelemetry(host) == "localhost" || telemetryLoopbackIPv4.MatchString(host)
}

// isOTLPEndpointURL is the endpoint rule: an absolute URL naming a host, with
// no user info and no display-unsafe code point (raw or percent-encoded in the
// host, as isHTTPSURLWithHost), whose scheme is https, or http when
// otlpEndpointProtected accepts it as a loopback host.
func isOTLPEndpointURL(raw string) bool {
	u, ok := parseTelemetryURL(raw)
	if !ok {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && otlpEndpointProtected(raw)
}

// parseTelemetryURL parses raw as an absolute URL with a host, no user info,
// no opaque part and no display-unsafe code point in the raw string or the
// decoded host.
func parseTelemetryURL(raw string) (*url.URL, bool) {
	if strings.IndexFunc(raw, displayUnsafe) >= 0 {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, false
	}
	if strings.IndexFunc(u.Host, displayUnsafe) >= 0 {
		return nil, false
	}
	return u, u.Hostname() != "" && u.User == nil && u.Opaque == ""
}

// isHTTPSURLWithHost reports whether raw is an absolute https URL naming a
// host. User info is refused too: the table holds no credential. A code point
// that could make the host render as something other than what it carries is
// refused (displayUnsafe): the Unicode bidi controls (tevel-k1swsz.25,
// matching fleets.NormalizeDomain, tevel-m9zu6.164), every other format (Cf)
// character such as the zero-width space U+200B and the BOM U+FEFF, the
// control (Cc) characters, and the line and paragraph separators U+2028 and
// U+2029 (tevel-k1swsz.31). The check runs on the raw string and again on the
// parsed host, because url.Parse decodes a percent-encoded code point
// (%E2%80%8B) in the host.
func isHTTPSURLWithHost(raw string) bool {
	u, ok := parseTelemetryURL(raw)
	return ok && u.Scheme == "https"
}

// displayUnsafe reports whether r is refused in a telemetry URL: a bidi
// control, a format (Cf) or control (Cc) character, or U+2028/U+2029. Every
// bidi control is also Cf; Bidi_Control is named so the rule reads as the
// superset of the earlier one.
func displayUnsafe(r rune) bool {
	return unicode.Is(unicode.Bidi_Control, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Cc, r) ||
		r == '\u2028' || r == '\u2029'
}

// localOnlyTelemetryKeys are the [telemetry] keys a committed layer may not
// define, in declaration order so a refusal names a real setting first.
var localOnlyTelemetryKeys = []string{
	"otlp_endpoint", "otlp_protocol", "traces_endpoint", "metrics_endpoint", "logs_endpoint",
	"traces_enabled", "metrics_enabled", "logs_enabled", "vault_address", "vault_secret", "vault_field",
	"credential_env", "credential_file", "credential_header", "credential_prefix", "headers",
	"local_log_max_bytes",
}

// committableTelemetryKey reports whether the key below [telemetry] whose
// segments are k (k[0] == "telemetry") is committable: telemetry.enabled,
// telemetry.namespace, or telemetry.attributes and anything below it. Exact
// comparison: a case variant (ENABLED) is not the committable key.
func committableTelemetryKey(k toml.Key) bool {
	return len(k) == 2 && (k[1] == "enabled" || k[1] == "namespace") || len(k) >= 2 && k[1] == "attributes"
}

// definedTelemetryKey returns the first local-only key below [telemetry] that
// md defines, as "telemetry.<key>", in any TOML spelling (a [telemetry] table,
// a dotted telemetry.<key> or an inline table) and whatever the value's type.
// The known local-only keys are checked first (localOnlyTelemetryKeys), so a
// refusal names a real setting when there is one; any other key below the
// table is refused too, since the rule is about the table, not its spelling.
// Only the committable keys are exempt (committableTelemetryKey): enabled,
// namespace, and [telemetry.attributes] with every key below it, which
// captureTelemetryAttributes decodes and bounds. A [telemetry]
// that is not a table is left for the decoder to report as a type error, and
// an empty table defines nothing.
func definedTelemetryKey(md toml.MetaData) (string, bool) {
	for _, key := range localOnlyTelemetryKeys {
		if md.IsDefined("telemetry", key) {
			return "telemetry." + key, true
		}
	}
	for _, k := range md.Keys() {
		if len(k) > 1 && k[0] == "telemetry" && !committableTelemetryKey(k) {
			return k.String(), true
		}
	}
	return "", false
}

// refuseCommittedTelemetry refuses a committed layer (path, with its metadata
// md) that defines any local-only [telemetry] key, before anything in it is
// decoded, by the rule and mechanism refuseCommittedUsageCredentials applies
// to the usage credential keys: a committed value would let any repository the
// operator runs shachar in, or any merged change to this one, redirect the
// operator's Vault token or the export credential. enabled (and
// [telemetry.attributes]) may be committed: a committed kill switch can only
// turn telemetry off, and the local layer still overrides it.
func refuseCommittedTelemetry(md toml.MetaData, path string) error {
	if key, ok := definedTelemetryKey(md); ok {
		return errs.Configf("%s: %s may only be set in the local layer (%s), not in the committed %s",
			path, key, LocalLayerName, NeutralConfigRelPath)
	}
	return nil
}

// repoOTLPFileName is the optional private per-repository OTLP file under
// ~/.shachar/repos/<key>/, which overrides the user's global otlp.env for
// this repository.
const repoOTLPFileName = "otlp.env"

// TelemetryPolicy is what ResolveTelemetryPolicy resolves: whether telemetry
// is enabled, the effective [telemetry] namespace (TelemetryNamespaceTevel or
// TelemetryNamespaceLotan), and the path of the repository's private otlp.env
// ("" when there is none).
type TelemetryPolicy struct {
	Enabled      bool
	Namespace    string
	RepoOTLPPath string
}

// ResolveTelemetryPolicy resolves, without a full Load, whether telemetry is
// enabled for repoRoot, its effective namespace and the path of the
// repository's private otlp.env. It walks the same layers as Load (explicit
// is the --config file, "" for none), under the same trust rules, reading only
// [telemetry] enabled and namespace. enabled follows the same monotonic rule:
// a committed true never lifts a user-global false; only a later local layer
// may. namespace follows ordinary layer order and is validated as Load
// validates it. It reports nothing else of the configuration, so an unrelated
// invalid key elsewhere does not hide an opt-out. An unsafe layer or an unsafe
// otlp.env is an error; a caller deciding whether to export fails closed on it.
func ResolveTelemetryPolicy(repoRoot, explicit string) (TelemetryPolicy, error) {
	layout, _, err := resolveLayout(repoRoot)
	if err != nil {
		return TelemetryPolicy{}, err
	}
	layers, err := layout.layers(explicit)
	if err != nil {
		return TelemetryPolicy{}, err
	}
	if layers, _, err = stealthLayers(layout, layers, false); err != nil {
		return TelemetryPolicy{}, err
	}
	enabled := DefaultTelemetry().Enabled
	namespace := ""
	var guard telemetryEnabledGuard
	var policyInfo os.FileInfo
	for _, layer := range layers {
		read, ok, err := readLayer(layout, layer, false)
		if err != nil {
			return TelemetryPolicy{}, err
		}
		if !ok {
			continue
		}
		if layer.kind == layerPolicy {
			policyInfo = read.info
		}
		if err := refuseByteOrderMark(read.data, layer.path); err != nil {
			return TelemetryPolicy{}, err
		}
		var doc struct {
			Telemetry struct {
				Enabled   *bool   `toml:"enabled"`
				Namespace *string `toml:"namespace"`
			} `toml:"telemetry"`
		}
		if _, err := toml.Decode(string(read.data), &doc); err != nil {
			return TelemetryPolicy{}, errs.Configf("%s: %s", layer.path, tomlFailure(err))
		}
		if doc.Telemetry.Namespace != nil {
			namespace = *doc.Telemetry.Namespace
		}
		if doc.Telemetry.Enabled == nil {
			continue
		}
		committed := isCommittedLayer(layer, read.info, policyInfo)
		enabled = guard.resolve(layer.kind, committed, enabled, *doc.Telemetry.Enabled)
	}
	ns, err := resolveTelemetryNamespace(namespace)
	if err != nil {
		return TelemetryPolicy{}, err
	}
	policy := TelemetryPolicy{Enabled: enabled, Namespace: ns}
	path := filepath.Join(layout.RepoDir, repoOTLPFileName)
	f, err := fspath.OpenPrivateRegular(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return policy, nil
	case err != nil:
		return TelemetryPolicy{}, errs.Configf("%s: refusing the per-repository OTLP file: %v", path, err)
	}
	_ = f.Close()
	policy.RepoOTLPPath = path
	return policy, nil
}
