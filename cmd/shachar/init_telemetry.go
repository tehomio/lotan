package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/term"
)

const (
	telemetryReasonNoSource        = "no-telemetry-source"
	telemetryReasonConfigError     = "config-error"
	telemetryReasonVaultMissing    = "vault-cli-missing"
	telemetryReasonVaultFailed     = "vault-read-failed"
	telemetryReasonTokenInvalid    = "token-invalid"
	telemetryReasonWriteFailed     = "write-failed"
	telemetryReasonExistingRefused = "existing-file-refused"
	telemetryReasonRenderFailed    = "render-failed"
	// verify-only reasons.
	telemetryReasonNoFile       = "no-file"
	telemetryReasonNoConfigPath = "no-config-path"

	telemetrySourceVault    = "vault"
	telemetrySourceConfig   = "config"
	telemetrySourceExisting = "existing"
	telemetrySourceNone     = "none"

	vaultCommand      = "vault"
	vaultWaitDelay    = 2 * time.Second
	vaultStdoutCap    = 8192 // bytes
	telemetryTokenMax = 4096 // bytes, after removing one trailing "\n"

	otlpEndpointKey = "OTEL_EXPORTER_OTLP_ENDPOINT"
	// telemetryDisabledKey is the user file's disabled marker; init only reads
	// it here: every written byte comes from telemetry.RenderOTLPFile.
	telemetryDisabledKey = "SHACHAR_TELEMETRY_DISABLED"
)

// otlpEndpointKeys are the user file's endpoint keys in the order a displayed
// host is taken from: the general endpoint, then traces, metrics and logs.
var otlpEndpointKeys = [...]string{
	otlpEndpointKey, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
}

// readTelemetryCredential is readCredential; a variable so a test can prove a
// path never reaches any credential source.
var readTelemetryCredential = readCredential

// vaultReadTimeout is a variable so tests can shorten it.
var vaultReadTimeout = 15 * time.Second

// initTelemetry is init's telemetry outcome. Disabled and CredentialSource are
// additive: the first five fields keep their name, order and meaning.
type initTelemetry struct {
	Configured bool   `json:"configured"`
	Path       string `json:"path"`
	Endpoint   string `json:"endpoint"` // host only
	Source     string `json:"source"`   // vault | env | file | config | existing | none
	Reason     string `json:"reason"`   // "" once the file is current (configured or disabled)
	Disabled   bool   `json:"disabled"`
	// CredentialSource is the configuration's credential source kind (vault |
	// env | file | none), never a credential; none when the config does not load.
	CredentialSource string `json:"credential_source"`
}

// verifyTelemetry is verify's telemetry status. Disabled and CredentialSource
// are additive: the first four fields keep their name, order and meaning.
type verifyTelemetry struct {
	Configured bool   `json:"configured"`
	Path       string `json:"path"`
	Endpoint   string `json:"endpoint"`
	Reason     string `json:"reason"` // "" when configured or disabled
	Disabled   bool   `json:"disabled"`
	// CredentialSource is the configuration's credential source kind (vault |
	// env | file | none), or "" when the configuration does not load.
	CredentialSource string `json:"credential_source"`
}

type harnessDestination struct {
	Root string `json:"root"`
	Path string `json:"path"`
}

// endpointHost returns the URL's host with bidi and control characters
// removed (term.ScrubName), and with every other format (Cf) character and
// U+2028/U+2029 removed too (hostFormatChars): a zero-width space or BOM is
// not a bidi control, so ScrubName keeps it, and "a\u200bb.com" renders like
// "ab.com" (tevel-k1swsz.31). The host can come from the user OTLP file,
// which config validation never sees.
//
// The two deletions are repeated to a fixed point, as ScrubName repeats its
// own: deleting one code point can join the invalid bytes around it into a
// new one ("\xe2" + U+200B + "\x80\xae" becomes U+202E). Each pass that
// changes the host shortens it, so the loop ends.
func endpointHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := u.Host
	for {
		next := hostFormatChars.ReplaceAllString(term.ScrubName(host), "")
		if next == host {
			return host
		}
		host = next
	}
}

// hostFormatChars matches the format (Cf) characters and the line and
// paragraph separators. regexp.ReplaceAllString copies unmatched bytes
// verbatim, so an invalid UTF-8 byte is not re-encoded (term's TRAP 3).
var hostFormatChars = regexp.MustCompile(`[\p{Cf}\x{2028}\x{2029}]`)

func telemetryLine(configured, disabled bool, host, source, reason string) string {
	if disabled {
		return "telemetry: disabled"
	}
	if configured {
		return fmt.Sprintf("telemetry: configured (%s, source %s)", host, source)
	}
	return fmt.Sprintf("telemetry: not configured (%s)", reason)
}

func (s initTelemetry) line() string {
	return telemetryLine(s.Configured, s.Disabled, s.Endpoint, s.Source, s.Reason)
}

func (s verifyTelemetry) line() string {
	return telemetryLine(s.Configured, s.Disabled, s.Endpoint, "file", s.Reason)
}

func harnessDestinations(t install.Target) []harnessDestination {
	out := []harnessDestination{}
	for _, d := range t.HarnessDestinations() {
		out = append(out, harnessDestination{Root: d.Root, Path: d.Path})
	}
	return out
}

func harnessNoteLines(dests []harnessDestination, verb string) []string {
	var lines []string
	for _, d := range dests {
		lines = append(lines, fmt.Sprintf("note: harness assets under %s %s %s", d.Root, verb, term.ScrubName(d.Path)))
	}
	return lines
}

// repoHarnessInitNote is init's one line at the repo scope, which installs no harness asset.
func repoHarnessInitNote() string {
	return fmt.Sprintf("note: harness assets are installed by the user scope only; run `%s %s --user` to install them", config.Program, initSubcommand)
}

// repoHarnessVerifyNote is verify's one line at the repo scope, which judges no harness asset.
func repoHarnessVerifyNote() string {
	return fmt.Sprintf("note: harness assets are installed by the user scope only; `%s %s --user` judges them", config.Program, verifySubcommand)
}

// runInitTelemetry configures the user OTLP file from the [telemetry] table.
// It never fails the caller and never prints error text: only reason tokens.
//
// init is the only writer of the user file and formats no line of it: every
// byte comes from telemetry.RenderOTLPFile and is written by
// telemetry.WriteOTLPFile. In order:
//
//   - enabled = false: no credential source is contacted, and the file is
//     rewritten to the disabled marker plus only the local-log cap (when not
//     the default) and the attribute maps.
//   - an endpoint is configured: the credential is read once from the inferred
//     source and the routing, headers and attributes are rendered.
//   - attributes but no endpoint: the file holds only the attribute keys,
//     whatever file was there, and telemetry is reported not configured.
//   - neither: a file carrying the marker is removed (re-enabling); any other
//     file is left untouched.
//
// A failure leaves the existing file untouched and reports it from that file.
func runInitTelemetry(opts options) initTelemetry {
	path := telemetry.OTLPFilePath(os.Getenv)
	st := initTelemetry{Path: path, Source: telemetrySourceNone, CredentialSource: telemetrySourceNone}
	// resolveConfig, not buildConfig: this step only reads the [telemetry] source table, so it
	// must not create the home state directory. A repo-scope init writes nothing under the
	// user's home.
	cfg, err := resolveConfig(opts)
	if err != nil {
		st.Reason = telemetryReasonConfigError
		return st
	}
	src := cfg.Telemetry
	st.CredentialSource = credentialSourceKind(src)
	var reason string
	switch {
	case !src.Enabled:
		if reason = disableTelemetry(path, src); reason == "" {
			st.Disabled, st.Source = true, telemetrySourceConfig
			return st
		}
	case src.Configured():
		if reason = configureTelemetry(path, src); reason == "" {
			st.Configured, st.Endpoint, st.Source = true, endpointHost(configEndpoint(src)), telemetrySourceConfig
			if kind := src.CredentialSource(); kind != "" {
				st.Source = kind
			}
			return st
		}
	case hasTelemetryAttributes(src):
		if reason = writeAttributesOnly(path, src); reason == "" {
			st.Source, st.Reason = telemetrySourceConfig, telemetryReasonNoSource
			return st
		}
	default:
		st.Reason = telemetryReasonNoSource
		if !removeDisabledMarker(path) {
			return fromExistingFile(st, telemetryReasonWriteFailed)
		}
		return st
	}
	return fromExistingFile(st, reason)
}

// fromExistingFile reports st after a failure with reason: configured or
// disabled from the existing file when a reader accepts it, otherwise not
// configured with the reason (existing-file-refused for a refused file).
func fromExistingFile(st initTelemetry, reason string) initTelemetry {
	st.Reason = reason
	f := telemetry.ReadOTLPFile(st.Path)
	switch {
	case f.Problem != nil:
		st.Reason = telemetryReasonExistingRefused
	case f.Values[telemetryDisabledKey] == "true":
		st.Disabled, st.Source = true, telemetrySourceExisting
	case fileEndpoint(f.Values) != "":
		st.Configured, st.Endpoint, st.Source = true, endpointHost(fileEndpoint(f.Values)), telemetrySourceExisting
	}
	return st
}

// credentialSourceKind is the table's credential source kind, or none.
func credentialSourceKind(src config.Telemetry) string {
	if kind := src.CredentialSource(); kind != "" {
		return kind
	}
	return telemetrySourceNone
}

// configEndpoint is the endpoint whose host init reports: the general one,
// else the first per-signal one set.
func configEndpoint(src config.Telemetry) string {
	for _, e := range []string{src.OTLPEndpoint, src.TracesEndpoint, src.MetricsEndpoint, src.LogsEndpoint} {
		if e != "" {
			return e
		}
	}
	return ""
}

// fileEndpoint is configEndpoint for an accepted user file's values.
func fileEndpoint(values map[string]string) string {
	for _, k := range otlpEndpointKeys {
		if v := values[k]; v != "" {
			return v
		}
	}
	return ""
}

func hasTelemetryAttributes(src config.Telemetry) bool {
	return len(src.LocalAttributes) > 0 || len(src.CommittedAttributes) > 0
}

// signalsOff lists, in traces, metrics, logs order, the signals whose
// *_enabled key is false.
func signalsOff(src config.Telemetry) []string {
	var off []string
	for _, s := range []struct {
		name string
		on   bool
	}{{"traces", src.TracesEnabled}, {"metrics", src.MetricsEnabled}, {"logs", src.LogsEnabled}} {
		if !s.on {
			off = append(off, s.name)
		}
	}
	return off
}

// writeRendered renders fc and writes it, returning the failure reason or "".
// A render failure writes nothing.
func writeRendered(path string, fc telemetry.FileConfig) string {
	content, err := telemetry.RenderOTLPFile(fc)
	if err != nil {
		return telemetryReasonRenderFailed
	}
	if err := telemetry.WriteOTLPFile(path, content); err != nil {
		return telemetryReasonWriteFailed
	}
	return ""
}

// disableTelemetry writes the disabled marker with only the non-routing keys:
// the local-log cap when it is not the default, and both attribute maps. It
// contacts no credential source and carries no endpoint, protocol or header.
func disableTelemetry(path string, src config.Telemetry) string {
	if path == "" {
		return telemetryReasonWriteFailed
	}
	fc := telemetry.FileConfig{
		Disabled:           true,
		ResourceAttributes: src.LocalAttributes, ResourceAttributesAdd: src.CommittedAttributes,
		Namespace: src.Namespace,
	}
	if src.LocalLogMaxBytes != telemetry.DefaultLocalLogMaxBytes {
		maxBytes := src.LocalLogMaxBytes
		fc.LocalLogMaxBytes = &maxBytes
	}
	return writeRendered(path, fc)
}

// writeAttributesOnly writes a file holding only the attribute keys, so an
// environment-supplied endpoint exports with them. It contacts no credential
// source.
func writeAttributesOnly(path string, src config.Telemetry) string {
	if path == "" {
		return telemetryReasonWriteFailed
	}
	return writeRendered(path, telemetry.FileConfig{
		ResourceAttributes: src.LocalAttributes, ResourceAttributesAdd: src.CommittedAttributes,
		Namespace: src.Namespace,
	})
}

// removeDisabledMarker removes the user file when a reader accepts it and it
// carries the disabled marker; any other file (absent, refused or without the
// marker) is left untouched. It reports false only when the removal failed.
func removeDisabledMarker(path string) bool {
	if path == "" {
		return true
	}
	if f := telemetry.ReadOTLPFile(path); f.Values[telemetryDisabledKey] != "true" {
		return true
	}
	err := os.Remove(path)
	return err == nil || errors.Is(err, fs.ErrNotExist)
}

// configureTelemetry returns the failure reason, or "" once the file is current.
// The credential is read once from the inferred source (none: no credential
// header); the credential header carries credential_prefix plus the token,
// static headers follow it, and the endpoints, protocol, signals-off and
// attributes are rendered. The local-log cap is not: it applies only while
// disabled. Today's table renders today's three lines byte for byte.
func configureTelemetry(path string, src config.Telemetry) string {
	if path == "" {
		return telemetryReasonWriteFailed
	}
	token, reason := readTelemetryCredential(src)
	if reason != "" {
		return reason
	}
	fc := telemetry.FileConfig{
		Endpoint: src.OTLPEndpoint, TracesEndpoint: src.TracesEndpoint,
		MetricsEndpoint: src.MetricsEndpoint, LogsEndpoint: src.LogsEndpoint,
		Protocol: src.OTLPProtocol, Headers: src.Headers, SignalsOff: signalsOff(src),
		ResourceAttributes: src.LocalAttributes, ResourceAttributesAdd: src.CommittedAttributes,
		Namespace: src.Namespace,
	}
	if src.CredentialSource() != "" {
		fc.CredentialHeader, fc.CredentialValue = src.CredentialHeader, src.CredentialPrefix+token
	}
	return writeRendered(path, fc)
}

type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.limit - c.buf.Len()
	if room < 0 {
		room = 0
	}
	if len(p) > room {
		c.overflow = true
		p = p[:room]
	}
	c.buf.Write(p)
	return len(p), nil
}

func readVaultToken(bin string, src config.Telemetry) ([]byte, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), vaultReadTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "kv", "get", "-address="+src.VaultAddress, "-format=table", "-field="+src.VaultField, src.VaultSecret)
	// VAULT_AGENT_ADDR takes precedence over -address in the vault client and
	// would send the read (and the operator's token) elsewhere; -format=table
	// because VAULT_FORMAT=json|yaml changes -field output to a quoted value.
	//
	// Every other variable is inherited ON PURPOSE, VAULT_* included: the
	// operator's environment is trusted, and an existing session may depend
	// on it (a token helper, VAULT_CACERT for a private CA, VAULT_NAMESPACE).
	// That covers the TLS and proxy variables too (VAULT_SKIP_VERIFY,
	// VAULT_CACERT, VAULT_CAPATH, VAULT_TLS_SERVER_NAME, VAULT_PROXY_ADDR,
	// VAULT_HTTP_PROXY): together they could let a proxy see the token, but
	// they live in the same environment that already reaches the token, so
	// dropping them would only break legitimate setups. Only a variable that
	// silently overrides the -address shachar passes is dropped
	// (tevel-k1swsz.31).
	cmd.Env = vaultChildEnv(os.Environ())
	cmd.WaitDelay = vaultWaitDelay
	w := &cappedBuffer{limit: vaultStdoutCap}
	cmd.Stdout = w
	if err := cmd.Run(); err != nil || w.overflow {
		return nil, false
	}
	return w.buf.Bytes(), true
}

// vaultChildEnv returns env without any VAULT_AGENT_ADDR entry.
func vaultChildEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		if !strings.HasPrefix(e, "VAULT_AGENT_ADDR=") {
			out = append(out, e)
		}
	}
	return out
}

func validToken(out []byte) (string, bool) {
	v := bytes.TrimSuffix(out, []byte("\n"))
	if len(v) == 0 || len(v) > telemetryTokenMax {
		return "", false
	}
	for _, b := range v {
		if b < 0x20 || b > 0x7E {
			return "", false
		}
	}
	return string(v), true
}

// runVerifyTelemetry reports the user file and, best effort, the configured
// credential source kind: a configuration that does not load leaves the rest
// of the status unchanged and the kind "". It takes the configuration verify
// already resolved (cfg, cfgErr) so one verify invocation loads it once.
func runVerifyTelemetry(cfg config.Config, cfgErr error) verifyTelemetry {
	st := verifyTelemetryFile()
	if cfgErr == nil {
		st.CredentialSource = credentialSourceKind(cfg.Telemetry)
	}
	return st
}

// verifyTelemetryFile reports the user file: configured when an accepted file
// names an endpoint, disabled when it carries the marker, and otherwise not
// configured with a reason. No file value other than the endpoint host is
// reported.
func verifyTelemetryFile() verifyTelemetry {
	path := telemetry.OTLPFilePath(os.Getenv)
	if path == "" {
		return verifyTelemetry{Reason: telemetryReasonNoConfigPath}
	}
	f := telemetry.ReadOTLPFile(path)
	switch {
	case f.Problem != nil:
		return verifyTelemetry{Path: path, Reason: telemetryReasonExistingRefused}
	case f.Values == nil:
		return verifyTelemetry{Path: path, Reason: telemetryReasonNoFile}
	case f.Values[telemetryDisabledKey] == "true":
		return verifyTelemetry{Path: path, Disabled: true}
	case fileEndpoint(f.Values) != "":
		return verifyTelemetry{Configured: true, Path: path, Endpoint: endpointHost(fileEndpoint(f.Values))}
	}
	return verifyTelemetry{Path: path, Reason: telemetryReasonNoSource}
}
