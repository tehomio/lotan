package tiers

import (
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// ProviderConfig is a [providers.<name>] binding: how a harness reaches the
// provider a tier names. The whole [providers] table is local-only: a
// committed layer may not declare any provider.
type ProviderConfig struct {
	Backend    string            // one of Backends
	BaseURL    string            // https://, or http:// on a loopback host
	Region     string            // AWS Bedrock or GCP Vertex region
	Project    string            // GCP Vertex project id
	Deployment string            // Azure OpenAI deployment
	APIVersion string            // Azure OpenAI api-version
	APIKeyEnv  string            // name of the env var holding the API key
	AuthEnv    []string          // names of extra auth env vars, e.g. AWS_PROFILE
	Headers    map[string]string // non-secret static request headers
}

// Backends is the closed set of [providers.<name>] backend values.
var Backends = []string{"anthropic", "openai", "google", "bedrock", "vertex", "azure-openai", "openai-compat", "anthropic-compat"}

// providerStringKeys are the provider keys other than auth_env and headers.
var providerStringKeys = []string{"backend", "base_url", "region", "project", "deployment", "api_version", "api_key_env"}

var (
	envNameRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	headerNameRe = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
)

// ProviderConfig returns the merged [providers.<name>] binding. The second
// result is false when no layer declares it.
func (l *Ladder) ProviderConfig(name string) (ProviderConfig, bool) {
	p, ok := l.providerConfigs[name]
	if !ok {
		return ProviderConfig{}, false
	}
	p.AuthEnv = slices.Clone(p.AuthEnv)
	if p.Headers != nil {
		h := make(map[string]string, len(p.Headers))
		for k, v := range p.Headers {
			h[k] = v
		}
		p.Headers = h
	}
	return p, true
}

// checkProviders schema-checks one layer's [providers] table. A committed
// layer may not declare any [providers.<name>] table, empty or not: the refusal
// names the file and the dotted key, never a value.
func checkProviders(file string, v any, committed bool) error {
	path := []string{"providers"}
	providers, err := asTable(file, v, path)
	if err != nil {
		return err
	}
	for _, name := range sortedKeys(providers) {
		if committed {
			return refuseCommittedProvider(file, providers[name], with(path, name))
		}
		if !nameRe.MatchString(name) {
			return layerErr(file, "provider name %q must match %s", name, nameRule)
		}
		pp := with(path, name)
		p, err := asTable(file, providers[name], pp)
		if err != nil {
			return err
		}
		for _, k := range sortedKeys(p) {
			kp := with(pp, k)
			if err := checkProviderKey(file, k, p[k], kp); err != nil {
				return err
			}
		}
	}
	return nil
}

// refuseCommittedProvider names the first key of a committed [providers.<name>]
// table (the table itself when it is empty or not a table).
func refuseCommittedProvider(file string, v any, path []string) error {
	if t, ok := v.(map[string]any); ok {
		if keys := sortedKeys(t); len(keys) > 0 {
			path = with(path, keys[0])
		}
	}
	return layerErr(file, "%s is local-only: set it in ~/.lotan/overlay/tiers.toml or ~/.lotan/overlay/repos/<key>/tiers.toml", dotted(path))
}

func checkProviderKey(file, k string, v any, path []string) error {
	switch {
	case slices.Contains(providerStringKeys, k):
		s, ok := v.(string)
		if !ok {
			return layerErr(file, "%s must be a string", dotted(path))
		}
		switch k {
		case "backend":
			if !slices.Contains(Backends, s) {
				return layerErr(file, "%s %q must be one of %s", dotted(path), s, strings.Join(Backends, "|"))
			}
		case "base_url":
			if !validBaseURL(s) {
				return layerErr(file, "%s must be an https:// URL or an http:// loopback URL", dotted(path))
			}
		case "api_key_env":
			if !envNameRe.MatchString(s) {
				return layerErr(file, "%s must be an environment variable name", dotted(path))
			}
		}
	case k == "auth_env":
		list, ok := v.([]any)
		if !ok {
			return layerErr(file, "%s must be an array of environment variable names", dotted(path))
		}
		for _, e := range list {
			if s, ok := e.(string); !ok || !envNameRe.MatchString(s) {
				return layerErr(file, "%s must be an array of environment variable names", dotted(path))
			}
		}
	case k == "headers":
		headers, err := asTable(file, v, path)
		if err != nil {
			return err
		}
		for _, h := range sortedKeys(headers) {
			if _, ok := headers[h].(string); !ok || !headerNameRe.MatchString(h) {
				return layerErr(file, "%s must map header names to strings", dotted(path))
			}
		}
	default:
		return layerErr(file, "unknown key %q", dotted(path))
	}
	return nil
}

// validBaseURL accepts https:// with a host, or http:// on a loopback host.
func validBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		host := u.Hostname()
		ip := net.ParseIP(host)
		return host == "localhost" || ip != nil && ip.IsLoopback()
	}
	return false
}

// checkProviderConfigs is the merged provider check: each declared provider
// names a backend and the fields that backend needs to be reached.
func (m *merged) checkProviderConfigs() error {
	for _, name := range sortedKeys(m.providerConfigs) {
		p := m.providerConfigs[name]
		file := m.file("providers", name)
		var missing string
		switch {
		case p.Backend == "":
			missing = "backend"
		case p.Backend == "bedrock" && p.Region == "":
			missing = "region"
		case p.Backend == "vertex" && p.Project == "":
			missing = "project"
		case p.Backend == "vertex" && p.Region == "":
			missing = "region"
		case (p.Backend == "azure-openai" || strings.HasSuffix(p.Backend, "-compat")) && p.BaseURL == "":
			missing = "base_url"
		case p.Backend == "azure-openai" && p.Deployment == "":
			missing = "deployment"
		}
		if missing != "" {
			return layerErr(file, "provider %q (backend %q) needs %s", name, p.Backend, missing)
		}
	}
	return nil
}

// providerConfigOf reads one schema-checked merged [providers.<name>] table.
func providerConfigOf(t map[string]any) ProviderConfig {
	s := func(k string) string { v, _ := t[k].(string); return v }
	p := ProviderConfig{
		Backend: s("backend"), BaseURL: s("base_url"), Region: s("region"), Project: s("project"),
		Deployment: s("deployment"), APIVersion: s("api_version"), APIKeyEnv: s("api_key_env"),
	}
	if list, ok := t["auth_env"].([]any); ok {
		for _, e := range list {
			p.AuthEnv = append(p.AuthEnv, e.(string))
		}
	}
	if h := tableOf(t["headers"]); len(h) != 0 {
		p.Headers = make(map[string]string, len(h))
		for k, v := range h {
			p.Headers[k] = v.(string)
		}
	}
	return p
}
