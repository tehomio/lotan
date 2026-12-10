// This file resolves the model a benchmark run drives: --tier and --provider
// through the configured tier ladder, or --model directly, and the provider
// API key the harness receives.

package bench

import (
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/evalcore"
	tierladder "github.com/tehomio/lotan/internal/tiers"
)

// BindRequest is the operator's model selection: Model (a Pi route
// <provider>/<model>) overrides the tier binding; otherwise Tier, with an
// optional Provider (default: the ladder's default provider), picks the model
// and reasoning effort from the ladder.
type BindRequest struct {
	Tier     string
	Provider string
	Model    string
}

// ModelBinding is the resolved model every trial of a run uses.
type ModelBinding struct {
	// Tier is the ladder tier the binding came from, empty for a bare --model.
	Tier string `json:"tier,omitempty"`
	// Provider is the model's provider, the prefix of Model.
	Provider string `json:"provider"`
	// Model is the Pi route <provider>/<model>.
	Model string `json:"model"`
	// Thinking is the reasoning effort passed as --thinking; empty keeps
	// the harness default.
	Thinking string `json:"thinking,omitempty"`
}

// Bind resolves req against ladder l. A --model override wins over the tier
// binding; with a --tier as well, the tier's effort for the model's provider
// (when it binds one) is kept. Every unresolvable request (no tier or model,
// an unknown tier, a provider the tier does not bind, a malformed model
// route) is refused with an error matching evalcore.ErrRefused.
func Bind(l *tierladder.Ladder, req BindRequest) (ModelBinding, error) {
	var tier map[string]tierladder.Binding
	if req.Tier != "" {
		if l == nil {
			return ModelBinding{}, evalcore.Refusef("--tier %s: no tier ladder is loaded", req.Tier)
		}
		t, ok := l.Tier(req.Tier)
		if !ok {
			return ModelBinding{}, evalcore.Refusef("--tier %s: unknown tier (defined: %s)", req.Tier,
				strings.Join(l.TierNames(), ", "))
		}
		tier = t
	}

	if req.Model != "" {
		provider, name, ok := strings.Cut(req.Model, "/")
		if !ok || provider == "" || name == "" || strings.ContainsAny(req.Model, " \t\n") {
			return ModelBinding{}, evalcore.Refusef("--model %q must be a <provider>/<model> route", req.Model)
		}
		if req.Provider != "" && req.Provider != provider {
			return ModelBinding{}, evalcore.Refusef("--provider %s contradicts --model %s", req.Provider, req.Model)
		}
		b := ModelBinding{Tier: req.Tier, Provider: provider, Model: req.Model}
		if tb, ok := tier[provider]; ok {
			b.Thinking = tb.Effort
		}
		return b, nil
	}

	if req.Tier == "" {
		return ModelBinding{}, evalcore.Refusef("a model is required: pass --tier or --model")
	}
	provider := req.Provider
	if provider == "" {
		provider = l.DefaultProvider()
	}
	tb, ok := tier[provider]
	if !ok {
		bound := make([]string, 0, len(tier))
		for p := range tier {
			bound = append(bound, p)
		}
		slices.Sort(bound)
		return ModelBinding{}, evalcore.Refusef("--tier %s binds no model for provider %q (bound: %s)",
			req.Tier, provider, strings.Join(bound, ", "))
	}
	model := tb.Model
	if !strings.HasPrefix(model, provider+"/") {
		model = provider + "/" + model
	}
	return ModelBinding{Tier: req.Tier, Provider: provider, Model: model, Thinking: tb.Effort}, nil
}

// providerKeyEnv is the environment variable each known provider's harness
// reads its API key from.
var providerKeyEnv = map[string]string{
	"anthropic": "ANTHROPIC_API_KEY",
	"openai":    "OPENAI_API_KEY",
	"google":    "GEMINI_API_KEY",
	"gemini":    "GEMINI_API_KEY",
}

// APIKeys returns the provider key environment the harness runner (and only
// it, never a code grader) receives: the provider's standard variable, read
// from fromEnv when set (--api-key-env) and from the standard variable
// otherwise. A provider without a known variable and no fromEnv, or an empty
// key, is refused with an error matching evalcore.ErrRefused; the error never
// carries the key.
func APIKeys(provider, fromEnv string, getenv func(string) string) (map[string]string, error) {
	name, ok := providerKeyEnv[provider]
	if !ok {
		if fromEnv == "" {
			return nil, evalcore.Refusef("provider %q has no known API key variable; pass --api-key-env", provider)
		}
		name = fromEnv
	}
	src := name
	if fromEnv != "" {
		src = fromEnv
	}
	v := getenv(src)
	if strings.TrimSpace(v) == "" {
		return nil, evalcore.Refusef("API key variable %s is unset or empty", src)
	}
	return map[string]string{name: v}, nil
}
