package telemetry

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// Signal names as they appear in the per-signal OTLP environment variables.
const (
	otlpSignalTraces  = "TRACES"
	otlpSignalMetrics = "METRICS"
	otlpSignalLogs    = "LOGS"
)

// otlpHTTPClient returns the HTTP client an OTLP exporter for signal sends
// through when its headers come from the user OTLP file. The client follows no
// redirect and returns the 3xx response to the exporter, which reports it as a
// failed export, so headers never reach a redirect target. Otherwise it matches
// the client the exporter would build itself: proxy from the environment, the
// OTLP TLS environment variables for signal, and timeout.
func otlpHTTPClient(signal string, timeout time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if cfg := otlpEnvTLS(os.Getenv, os.ReadFile, signal); cfg != nil {
		tr.TLSClientConfig = cfg
	}
	return &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: refuseOTLPRedirect}
}

// refuseOTLPRedirect makes the client return the redirect response unfollowed.
func refuseOTLPRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// otlpEnvTLS builds the TLS configuration the OTLP environment variables
// describe for signal: OTEL_EXPORTER_OTLP_CERTIFICATE and the CLIENT_CERTIFICATE
// and CLIENT_KEY pair, each overridden by its signal-specific counterpart when
// that loads. It returns nil when none yields a root pool or a client
// certificate, and never sets InsecureSkipVerify or any field beyond RootCAs
// and Certificates.
//
// These are the trace and metric exporters' semantics. The log exporter
// (otlploghttp v0.23) instead takes only the first non-empty of signal-then-
// generic and drops all TLS when a configured file fails to load. That differs
// only for an unreadable or invalid file. Invariant: verification is never
// disabled (no InsecureSkipVerify); the divergence only changes which
// operator-configured roots and client certificate are used when a configured
// file is unreadable or invalid (for example, this client keeps a valid generic
// CERTIFICATE or CLIENT_CERTIFICATE/CLIENT_KEY pair where the log SDK drops all
// TLS and falls back to the system pool with no client certificate).
//
// Failures are not reported: the exporter reads the same variables itself and
// reports them through the OTel error handler.
func otlpEnvTLS(getenv func(string) string, readFile func(string) ([]byte, error), signal string) *tls.Config {
	val := func(name string) string { return strings.TrimSpace(getenv(name)) }
	var roots *x509.CertPool
	var certs []tls.Certificate
	for _, prefix := range []string{"OTEL_EXPORTER_OTLP_", "OTEL_EXPORTER_OTLP_" + signal + "_"} {
		if pool := loadOTLPRootPool(readFile, val(prefix+"CERTIFICATE")); pool != nil {
			roots = pool
		}
		if pair, ok := loadOTLPClientPair(readFile, val(prefix+"CLIENT_CERTIFICATE"), val(prefix+"CLIENT_KEY")); ok {
			certs = []tls.Certificate{pair}
		}
	}
	if roots == nil && len(certs) == 0 {
		return nil
	}
	return &tls.Config{RootCAs: roots, Certificates: certs}
}

// loadOTLPRootPool returns the pool of PEM certificates at path, or nil when
// path is empty, unreadable, or holds no certificate.
func loadOTLPRootPool(readFile func(string) ([]byte, error), path string) *x509.CertPool {
	if path == "" {
		return nil
	}
	b, err := readFile(path)
	if err != nil {
		return nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		return nil
	}
	return pool
}

// loadOTLPClientPair returns the client certificate and key at the two paths.
// It reports false unless both paths are set, both files read, and they form a
// valid pair.
func loadOTLPClientPair(readFile func(string) ([]byte, error), certPath, keyPath string) (tls.Certificate, bool) {
	if certPath == "" || keyPath == "" {
		return tls.Certificate{}, false
	}
	cb, cerr := readFile(certPath)
	kb, kerr := readFile(keyPath)
	if cerr != nil || kerr != nil {
		return tls.Certificate{}, false
	}
	pair, err := tls.X509KeyPair(cb, kb)
	return pair, err == nil
}
