package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

const (
	defaultHTTPTimeout = 15 * time.Second
	maxHTTPBodyBytes   = 2 << 20 // 2 MiB upper cap for upstream API JSON responses
)

func defaultHTTPClient() *http.Client {
	return &http.Client{Timeout: defaultHTTPTimeout}
}

func resolveSecret(ctx context.Context, resolver watcher.SecretResolver, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", nil
	}
	if resolver == nil {
		return "", fmt.Errorf("builtin: secret_ref %q requested without a SecretResolver", ref)
	}
	return resolver.Resolve(ctx, ref)
}

func applyAuthHeader(req *http.Request, headerName, scheme, secret string) {
	if secret == "" {
		return
	}
	headerName = strings.TrimSpace(headerName)
	if headerName == "" {
		headerName = "Authorization"
		if strings.TrimSpace(scheme) == "" {
			scheme = "Bearer"
		}
	}
	if strings.TrimSpace(scheme) != "" {
		req.Header.Set(headerName, strings.TrimSpace(scheme)+" "+secret)
		return
	}
	req.Header.Set(headerName, secret)
}

func readBodyCapped(r io.Reader, limit int64) ([]byte, bool, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return data[:limit], true, nil
	}
	return data, false, nil
}

func paramString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func paramBool(m map[string]any, key string, def bool) bool {
	if m == nil {
		return def
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def
	}
	b, ok := v.(bool)
	if !ok {
		return def
	}
	return b
}

func paramInt(m map[string]any, key string, def int) (int, error) {
	if m == nil {
		return def, nil
	}
	v, ok := m[key]
	if !ok || v == nil {
		return def, nil
	}
	switch n := v.(type) {
	case int:
		return n, nil
	case int32:
		return int(n), nil
	case int64:
		return int(n), nil
	case float64:
		return int(n), nil
	case json.Number:
		parsed, err := n.Int64()
		if err != nil {
			return 0, fmt.Errorf("param %q must be an integer", key)
		}
		return int(parsed), nil
	default:
		return 0, fmt.Errorf("param %q must be an integer", key)
	}
}

func paramFloat(m map[string]any, key string) (float64, bool, error) {
	if m == nil {
		return 0, false, nil
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false, nil
	}
	switch n := v.(type) {
	case float64:
		return n, true, nil
	case float32:
		return float64(n), true, nil
	case int:
		return float64(n), true, nil
	case int32:
		return float64(n), true, nil
	case int64:
		return float64(n), true, nil
	case json.Number:
		f, err := strconv.ParseFloat(n.String(), 64)
		if err != nil {
			return 0, false, fmt.Errorf("param %q must be a number", key)
		}
		return f, true, nil
	default:
		return 0, false, fmt.Errorf("param %q must be a number", key)
	}
}

func paramStringSlice(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	switch s := v.(type) {
	case []string:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				if t := strings.TrimSpace(str); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// RegisterAll registers all standard built-in watcher plugins (http, promql,
// loki, alertmanager, k8s, discord, slack, webhook) in reg.
func RegisterAll(reg *watcher.Registry, k8sCfg K8sConfig) error {
	if reg == nil {
		return errors.New("builtin: registry is nil")
	}
	plugins := []watcher.Plugin{
		NewHTTPPlugin(nil),
		NewPromQLPlugin(nil),
		NewLokiPlugin(nil),
		NewAlertmanagerPlugin(nil),
		NewK8sPlugin(k8sCfg),
		NewDiscordNotifier(nil),
		NewSlackNotifier(nil),
		NewWebhookNotifier(nil),
	}
	for _, p := range plugins {
		if err := reg.Register(p); err != nil {
			return err
		}
	}
	return nil
}
