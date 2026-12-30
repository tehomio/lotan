package watcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
)

const (
	// MaxSecretFileBytes bounds any secret file read so a misconfigured path
	// cannot pull arbitrary large files into memory.
	MaxSecretFileBytes     int64 = 16 << 10
	minRegisteredSecretLen       = 4
)

// SecretResolver resolves logical secret_ref names (or direct file/env sources)
// locally on the executing process and records resolved values for exact-match
// redaction.
type SecretResolver interface {
	Resolve(ctx context.Context, ref string) (string, error)
	KnownSecrets() []string
}

// SecretSource defines where a single secret is loaded from. Exactly one of
// File or Env must be set.
type SecretSource struct {
	File string `toml:"secret_file,omitempty" json:"secret_file,omitempty"`
	Env  string `toml:"secret_env,omitempty" json:"secret_env,omitempty"`
}

// Validate checks that exactly one of File or Env is configured.
func (s SecretSource) Validate() error {
	hasFile := strings.TrimSpace(s.File) != ""
	hasEnv := strings.TrimSpace(s.Env) != ""
	if hasFile && hasEnv {
		return errors.New("watcher: secret source must not set both secret_file and secret_env")
	}
	if !hasFile && !hasEnv {
		return errors.New("watcher: secret source must set either secret_file or secret_env")
	}
	return nil
}

// DefaultSecretResolver resolves configured logical secret_ref names on every
// call (opening files via os.Open so Kubernetes ..data symlinks rotate live)
// and tracks every resolved value for exact-match scrubbing.
type DefaultSecretResolver struct {
	mu      sync.RWMutex
	sources map[string]SecretSource
	known   map[string]struct{}
}

var _ SecretResolver = (*DefaultSecretResolver)(nil)

// NewSecretResolver validates sources and builds a DefaultSecretResolver.
func NewSecretResolver(sources map[string]SecretSource) (*DefaultSecretResolver, error) {
	cp := make(map[string]SecretSource, len(sources))
	for ref, src := range sources {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return nil, errors.New("watcher: secret_ref name must not be empty")
		}
		if err := src.Validate(); err != nil {
			return nil, fmt.Errorf("watcher: secret_ref %q: %w", ref, err)
		}
		cp[ref] = SecretSource{
			File: strings.TrimSpace(src.File),
			Env:  strings.TrimSpace(src.Env),
		}
	}
	return &DefaultSecretResolver{
		sources: cp,
		known:   make(map[string]struct{}),
	}, nil
}

// Resolve loads the current value for ref and registers it for redaction.
// Errors never echo secret material.
func (r *DefaultSecretResolver) Resolve(ctx context.Context, ref string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("watcher: secret_ref is empty")
	}
	r.mu.RLock()
	src, ok := r.sources[ref]
	r.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("watcher: unknown secret_ref %q", ref)
	}
	val, err := ResolveSource(ctx, src)
	if err != nil {
		return "", fmt.Errorf("watcher: secret_ref %q: %w", ref, err)
	}
	r.Remember(val)
	return val, nil
}

// Remember registers a resolved secret value for exact-match scrubbing.
func (r *DefaultSecretResolver) Remember(val string) {
	if len(val) < minRegisteredSecretLen {
		return
	}
	r.mu.Lock()
	r.known[val] = struct{}{}
	r.mu.Unlock()
}

// KnownSecrets returns a snapshot of all secret values resolved so far.
func (r *DefaultSecretResolver) KnownSecrets() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.known))
	for s := range r.known {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// ResolveSource reads a secret from a SecretSource on every call.
func ResolveSource(ctx context.Context, src SecretSource) (string, error) {
	if err := src.Validate(); err != nil {
		return "", err
	}
	if src.File != "" {
		return ResolveFile(ctx, src.File)
	}
	return ResolveEnv(ctx, src.Env)
}

// ResolveFile opens path (following symlinks so Kubernetes ..data mounts rotate
// live), reads at most MaxSecretFileBytes, trims whitespace, and rejects empty
// or NUL-containing values. Errors never echo file contents.
func ResolveFile(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	data, err := ReadFileCapped(path, MaxSecretFileBytes)
	if err != nil {
		return "", err
	}
	val := strings.TrimSpace(string(data))
	if val == "" {
		return "", fmt.Errorf("secret file %q is empty", path)
	}
	if strings.ContainsRune(val, '\x00') {
		return "", fmt.Errorf("secret file %q contains NUL byte", path)
	}
	return val, nil
}

// ResolveEnv reads a trimmed non-empty secret value from environment variable
// name. Errors never echo the variable's value.
func ResolveEnv(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	v, ok := os.LookupEnv(name)
	if !ok {
		return "", fmt.Errorf("secret env %q is not set", name)
	}
	val := strings.TrimSpace(v)
	if val == "" {
		return "", fmt.Errorf("secret env %q is empty", name)
	}
	if strings.ContainsRune(val, '\x00') {
		return "", fmt.Errorf("secret env %q contains NUL byte", name)
	}
	return val, nil
}

// ReadFileCapped opens path (following symlinks) and reads at most limit bytes,
// returning an error if the file exceeds limit.
func ReadFileCapped(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file %q exceeds %d bytes", path, limit)
	}
	return data, nil
}

// KnownSecretsFrom returns resolver.KnownSecrets() when resolver is non-nil,
// plus any extra secrets provided.
func KnownSecretsFrom(resolver SecretResolver, extra ...string) []string {
	var out []string
	if resolver != nil {
		out = append(out, resolver.KnownSecrets()...)
	}
	for _, s := range extra {
		if len(s) >= minRegisteredSecretLen {
			out = append(out, s)
		}
	}
	return out
}
