// Package netutil builds the outbound HTTP transports lotan's network
// clients share, so corporate networks work uniformly: the proxy comes from
// the standard environment (HTTP_PROXY, HTTPS_PROXY, NO_PROXY) and private
// certificate authorities are merged into the system trust roots. It never
// disables certificate verification.
package netutil

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// Environment variables naming PEM bundles of extra trusted authorities.
// LOTAN_CA_BUNDLE is the scheduler's own and must load. The other two are ambient conventions (OpenSSL, Python requests)
// and are skipped when they name a file that does not exist, as the Go
// standard library does for SSL_CERT_FILE.
const (
	CABundleEnv         = "LOTAN_CA_BUNDLE"
	sslCertFileEnv      = "SSL_CERT_FILE"
	requestsCABundleEnv = "REQUESTS_CA_BUNDLE"
)

// RootCAs returns the system certificate pool extended with the PEM
// certificates in the files named by LOTAN_CA_BUNDLE, SSL_CERT_FILE and
// REQUESTS_CA_BUNDLE and by extraCAFiles. Unreadable or certificate-free
// files are an error rather than silently dropped, so a mistyped bundle fails
// closed instead of weakening trust; the error names the path, never contents.
func RootCAs(extraCAFiles ...string) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	type source struct {
		path    string
		ambient bool
	}
	sources := []source{
		{os.Getenv(CABundleEnv), false},
		{os.Getenv(sslCertFileEnv), true},
		{os.Getenv(requestsCABundleEnv), true},
	}
	for _, p := range extraCAFiles {
		sources = append(sources, source{p, false})
	}
	seen := map[string]bool{}
	for _, s := range sources {
		if s.path == "" || seen[s.path] {
			continue
		}
		seen[s.path] = true
		pem, err := os.ReadFile(s.path)
		if err != nil {
			if s.ambient && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("netutil: reading CA bundle %s: %w", s.path, err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("netutil: CA bundle %s holds no PEM certificate", s.path)
		}
	}
	return pool, nil
}

// CAPathFiles returns the sorted paths of the regular files directly inside
// dir (a VAULT_CAPATH-style directory of PEM certificates), skipping
// subdirectories and dotfiles; a symlink counts when it resolves to a regular
// file, as in an OpenSSL c_rehash directory. A missing or unreadable dir is an
// error so a mistyped CA directory fails closed. Pass the result to RootCAs,
// which refuses any file holding no PEM certificate.
func CAPathFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("netutil: reading CA directory %s: %w", dir, err)
	}
	var files []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("netutil: reading CA directory %s: %w", dir, err)
		}
		if info.Mode().IsRegular() {
			files = append(files, p)
		}
	}
	sort.Strings(files)
	return files, nil
}

// NewHTTPTransport returns a clone of http.DefaultTransport that routes through
// the proxy the environment names (read now, so a later change to HTTP_PROXY,
// HTTPS_PROXY or NO_PROXY does not affect it) and trusts the system roots plus
// the CA bundles RootCAs merges. Certificate verification is never disabled.
func NewHTTPTransport(extraCAFiles ...string) (*http.Transport, error) {
	pool, err := RootCAs(extraCAFiles...)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	proxyFunc := httpproxy.FromEnvironment().ProxyFunc()
	tr.Proxy = func(req *http.Request) (*url.URL, error) { return proxyFunc(req.URL) }
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return tr, nil
}

// NewHTTPClient returns a client over NewHTTPTransport with timeout. When
// noRedirect is set it returns a 3xx response unfollowed instead of following
// it, so credentials never travel to a redirect target. If the CA bundles
// cannot be loaded every request fails with that error (see FailClosed).
func NewHTTPClient(timeout time.Duration, noRedirect bool, extraCAFiles ...string) *http.Client {
	c := &http.Client{Timeout: timeout}
	tr, err := NewHTTPTransport(extraCAFiles...)
	if err != nil {
		c.Transport = FailClosed(err)
	} else {
		c.Transport = tr
	}
	if noRedirect {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return c
}

// FailClosed returns a RoundTripper that fails every request with err, for a
// caller that cannot return the error NewHTTPTransport reported but must not
// fall back to weaker trust.
func FailClosed(err error) http.RoundTripper { return failedTransport{err} }

type failedTransport struct{ err error }

func (f failedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, f.err
}
