package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/usage"
)

// RetiredUsageKeys are the [usage] keys of the retired HTTP usage probe. A
// layer may still set them: each one present costs one stderr warning and is
// otherwise ignored, so an old config keeps loading. Exact spelling only — a
// case variant is an unknown key.
var RetiredUsageKeys = []string{"endpoint", "halted_poll_seconds", "timeout_seconds"}

// RetiredKeyWarnings receives warnRetiredUsageKeys', warnRetiredUsageEnabled's
// and warnRetiredWorkerKeys' lines: one per retired key per layer, on every
// Load. It is process stderr for the same reason as localLayerWarnings
// (internal/config cannot journal). It is exported ONLY as a test seam, like
// MinUsagePollSeconds: a test in another package (cmd/lotan) points it at
// the buffer it passes to run() as stderr, and restores it in t.Cleanup.
// Production code never assigns it.
var RetiredKeyWarnings io.Writer = os.Stderr

// RetiredWorkerKeys are the [worker] keys that no longer configure anything.
// A layer may still set them, with any value of any type: each one present
// costs one stderr warning per file and is otherwise ignored, never validated
// and never decoded into a setting. Exact spelling only, as for
// RetiredUsageKeys.
var RetiredWorkerKeys = []string{"fallback_persona"}

// warnRetiredTopTier ignores the retired key without decoding or echoing its value.
func warnRetiredTopTier(md toml.MetaData, path string) map[string]bool {
	if !md.IsDefined("top_tier", "frontier_persona") {
		return map[string]bool{}
	}
	_, _ = fmt.Fprintf(RetiredKeyWarnings, "%s: warning: %s: top_tier.frontier_persona is retired and ignored (the top tier is [top_tier] tier); remove it\n", Program, path)
	return map[string]bool{"top_tier.frontier_persona": true}
}

// warnRetiredWorkerKeys is warnRetiredUsageKeys for RetiredWorkerKeys. The
// consumed keys it returns are dotted ("worker.fallback_persona").
func warnRetiredWorkerKeys(md toml.MetaData, path string) map[string]bool {
	consumed := map[string]bool{}
	for _, key := range RetiredWorkerKeys {
		if !md.IsDefined("worker", key) {
			continue
		}
		consumed["worker."+key] = true
		_, _ = fmt.Fprintf(RetiredKeyWarnings,
			"%s: warning: %s: worker.%s is retired and ignored (every Build pane's model and effort now come from [worker] orchestrator_persona); remove it\n",
			Program, path, key)
	}
	return consumed
}

// warnRetiredUsageKeys writes one warning line per key of RetiredUsageKeys the
// layer at path (with metadata md) sets, in any TOML spelling and with any
// value, and returns those keys, dotted ("usage.endpoint"), as consumed so
// unknownKeys skips them. The
// value is never written: endpoint could carry a credential. The write error
// is ignored, as in warnLocalLayerUnchecked.
func warnRetiredUsageKeys(md toml.MetaData, path string) map[string]bool {
	consumed := map[string]bool{}
	for _, key := range RetiredUsageKeys {
		if !md.IsDefined("usage", key) {
			continue
		}
		consumed["usage."+key] = true
		_, _ = fmt.Fprintf(RetiredKeyWarnings,
			"%s: warning: %s: usage.%s is retired and ignored (usage now comes from the agent harness's failover state file); remove it\n",
			Program, path, key)
	}
	return consumed
}

// warnRetiredUsageEnabled is warnRetiredUsageKeys for usage.enabled, the
// retired on/off switch that usage.mode replaced. It is not one of
// RetiredUsageKeys because its warning points at usage.mode rather than at
// the failover state file. A layer that sets it, in any TOML spelling and
// with any value, costs one warning line per Load and the key is returned
// as consumed so unknownKeys skips it; the value is never written and never
// changes the mode.
func warnRetiredUsageEnabled(md toml.MetaData, path string) map[string]bool {
	if !md.IsDefined("usage", "enabled") {
		return map[string]bool{}
	}
	_, _ = fmt.Fprintf(RetiredKeyWarnings,
		"%s: warning: %s: usage.enabled is retired and ignored (set [usage] mode = %q or %q); remove it\n",
		Program, path, UsageModeAPI, UsageModeSubscription)
	return map[string]bool{"usage.enabled": true}
}

// MinUsagePollSeconds is the floor on usage.poll_seconds, the interval between
// reads of the agent harness's failover state file and the auth store's keys:
// a near-zero interval would spin on the filesystem. It is a variable ONLY as
// a test seam — tests that drive the throttle through a loaded config lower it
// (and restore it) so they need not wait 30s per read; production code never
// assigns it.
var MinUsagePollSeconds = 30.0

// validateUsage validates the Go-only [usage] section. Every check runs in
// both billing modes: an API-mode section must still be well-formed, so
// switching to subscription later cannot surface a latent typo.
func validateUsage(section Usage, harnesses []string, repoRoot string, layers usageKeyLayers) (Usage, error) {
	if err := validateUsageMode(section.Mode, layers.mode); err != nil {
		return Usage{}, err
	}
	if err := validateAgyFallback(section.AgyFallback, layers.agyFallback); err != nil {
		return Usage{}, err
	}
	if err := validateUsageDurations(&section); err != nil {
		return Usage{}, err
	}
	if err := resolveAuthKeys(&section, harnesses, layers); err != nil {
		return Usage{}, err
	}
	authFile, err := resolveAuthFile(section.AuthFile, repoRoot)
	if err != nil {
		return Usage{}, err
	}
	section.AuthFile = authFile
	return section, nil
}

// validateUsageMode refuses any billing mode but the two exact spellings,
// an explicitly empty one included; layer is the path of the last layer that
// set usage.mode ("" when none did, which leaves the built-in default).
func validateUsageMode(mode, layer string) error {
	switch mode {
	case UsageModeSubscription, UsageModeAPI:
		return nil
	}
	return errs.Configf("usage.mode (set in %s) must be %q or %q, got %q",
		layerLabel(layer), UsageModeSubscription, UsageModeAPI, mode)
}

// validateAgyFallback refuses any agy_fallback policy but the three exact
// spellings, an explicitly empty one included; layer is the path of the last
// layer that set usage.agy_fallback ("" when none did).
func validateAgyFallback(value, layer string) error {
	switch value {
	case UsageAgyFallbackAuto, UsageAgyFallbackOff, UsageAgyFallbackForce:
		return nil
	}
	return errs.Configf("usage.agy_fallback (set in %s) must be %q, %q, or %q, got %q",
		layerLabel(layer), UsageAgyFallbackAuto, UsageAgyFallbackOff, UsageAgyFallbackForce, value)
}

// validateUsageDurations normalises the section's second-valued keys in
// place: the poll interval must be a positive sleep, the stale window and the
// handoff grace merely comparable. A negative grace is clamped to 0 here,
// so every reader — the phase's timing, the notice typed into a pane, the
// report — sees the same 0 rather than "closed in -5s".
func validateUsageDurations(section *Usage) error {
	poll, err := RequireSleepSeconds(section.PollSeconds, "usage.poll_seconds")
	if err != nil {
		return err
	}
	if poll == 0 {
		return errs.Configf("usage.poll_seconds must be greater than zero")
	}
	if poll < MinUsagePollSeconds {
		return errs.Configf("usage.poll_seconds must be at least %g seconds", MinUsagePollSeconds)
	}
	section.PollSeconds = poll
	for _, d := range []struct {
		value *float64
		key   string
	}{
		{&section.StaleAfterSeconds, "usage.stale_after_seconds"},
		{&section.HandoffGraceSeconds, "usage.handoff_grace_seconds"},
	} {
		v, err := RequireComparableSeconds(*d.value, d.key)
		if err != nil {
			return err
		}
		*d.value = v
	}
	section.HandoffGraceSeconds = max(0, section.HandoffGraceSeconds)
	return nil
}

// resolveAuthFile expands a leading ~ and anchors a relative path at the
// repository root.
func resolveAuthFile(authFile, repoRoot string) (string, error) {
	if authFile == "" {
		return "", errs.Configf("usage.auth_file must not be empty")
	}
	candidate, ok := fspath.ExpandUser(authFile)
	if !ok {
		return "", errs.Configf(
			"usage.auth_file names a home directory that cannot be resolved: %q — "+
				"only \"~\" and \"~/...\" are expanded", authFile)
	}
	if filepath.IsAbs(candidate) {
		return filepath.Clean(candidate), nil
	}
	return filepath.Join(repoRoot, candidate), nil
}

// layerLabel names a layer path in a refusal.
func layerLabel(path string) string {
	if path == "" {
		return "built-in default"
	}
	return path
}

var accountSlotSuffix = regexp.MustCompile(`^-account-[0-9]+$`)

// resolveAuthKeys folds the legacy auth_key into auth_keys, validates the
// list and the weights, and sets AuthKey to AuthKeys[0].
func resolveAuthKeys(section *Usage, harnesses []string, layers usageKeyLayers) error {
	section.AuthKey = strings.TrimSpace(section.AuthKey)
	keys := make([]string, len(section.AuthKeys))
	for i, k := range section.AuthKeys {
		keys[i] = strings.TrimSpace(k)
	}
	switch {
	case section.AuthKey != "" && len(keys) > 0:
		return errs.Configf("usage.auth_key (set in %s) and usage.auth_keys (set in %s) are mutually exclusive: "+
			"remove usage.auth_key, or replace it with usage.auth_keys in the local layer, which replaces the committed list",
			layerLabel(layers.authKey), layerLabel(layers.authKeys))
	case section.AuthKey != "":
		if section.AuthKey == usage.PoolAccount {
			return errs.Configf("usage.auth_key must not be %q: that name labels the pooled usage series", usage.PoolAccount)
		}
		keys = []string{section.AuthKey}
	case len(keys) == 0:
		if section.AuthKeys != nil || layers.authKeys != "" {
			return errs.Configf("usage.auth_keys must not be empty")
		}
		if layers.authKey != "" {
			return errs.Configf("usage.auth_key must not be empty")
		}
		keys = defaultAuthKeys(harnesses)
	}
	seen := map[string]bool{}
	for _, k := range keys {
		switch {
		case k == events.ProviderAntigravityGemini:
			key, layer := "usage.auth_keys", layers.authKeys
			if section.AuthKey != "" {
				key, layer = "usage.auth_key", layers.authKey
			}
			return errs.Configf("%s (set in %s) names the retired provider %q: replace it with %q, "+
				"which Pi serves natively",
				key, layerLabel(layer), events.ProviderAntigravityGemini, events.ProviderGoogleAIUltra)
		case k == "":
			return errs.Configf("usage.auth_keys entries must not be empty")
		case k == usage.PoolAccount:
			return errs.Configf("usage.auth_keys must not list %q: that name labels the pooled usage series", k)
		case seen[k]:
			return errs.Configf("usage.auth_keys lists %q twice", k)
		}
		seen[k] = true
	}
	for _, k := range keys {
		for _, base := range keys {
			if base != k && strings.HasPrefix(k, base) && accountSlotSuffix.MatchString(k[len(base):]) {
				return errs.Configf("usage.auth_keys lists %q, which is an account slot of %q", k, base)
			}
		}
	}
	if err := requireProviderHarnesses(keys, harnesses, layers); err != nil {
		return err
	}
	weights := make(map[string]int, len(keys))
	for _, k := range keys {
		w, ok := section.ProviderWeights[k]
		if !ok {
			w = 1
		}
		if w < 1 {
			return errs.Configf("usage.provider_weights.%s must be a positive integer", k)
		}
		weights[k] = w
	}
	section.AuthKeys = keys
	section.ProviderWeights = weights
	section.AuthKey = keys[0]
	return nil
}

// defaultAuthKeys is the auth_keys an unset list means: anthropic, unless the
// first listed harness is agy, which serves the agy families (gemini and
// claude) when agy is the only harness, and gemini beside anthropic when a
// non-agy harness is listed too.
func defaultAuthKeys(harnesses []string) []string {
	switch {
	case len(harnesses) == 0 || harnesses[0] != WorkerHarnessAgy:
		return []string{usage.DefaultAuthKey}
	case len(harnesses) == 1:
		return []string{events.ProviderAgyGemini, events.ProviderAgyClaude}
	}
	return []string{events.ProviderAgyGemini, events.ProviderAnthropic}
}

// requireProviderHarnesses refuses an auth_keys provider no listed harness
// can serve (ProviderHarnessCompatible): an agy family needs agy listed and
// every other provider needs a non-agy harness.
func requireProviderHarnesses(keys, harnesses []string, layers usageKeyLayers) error {
	for _, k := range keys {
		if slices.ContainsFunc(harnesses, func(h string) bool { return ProviderHarnessCompatible(k, h) }) {
			continue
		}
		key, layer := "usage.auth_keys", layers.authKeys
		if layers.authKey != "" && layers.authKeys == "" {
			key, layer = "usage.auth_key", layers.authKey
		}
		return errs.Configf("%s (set in %s) lists provider %q, which no harness in worker.harnesses %s can serve: "+
			"%s", key, layerLabel(layer), k, quotedList(harnesses), providerHarnessHint(k))
	}
	return nil
}

func providerHarnessHint(provider string) string {
	if isAgyProvider(provider) {
		return fmt.Sprintf("an agy provider needs %q in worker.harnesses", WorkerHarnessAgy)
	}
	return fmt.Sprintf("a non-agy provider needs a harness other than %q in worker.harnesses, or remove it from usage.auth_keys", WorkerHarnessAgy)
}

// HasCaps reports whether any hard spend cap (USD or tokens, per run or per
// day) is set.
func (b APIBudget) HasCaps() bool {
	return b.MaxUSDPerRun > 0 || b.MaxUSDPerDay > 0 || b.MaxTokensPerRun > 0 || b.MaxTokensPerDay > 0
}

// APIBudget is [usage.api_budget] (local-only): the spend caps and rate-limit
// backoff that apply in usage.mode = "api". A cap of 0 is off; every cap off
// (the default) disables the budget entirely. A committed layer may not set
// it: a merged line must not lift the operator's own spending limit.
type APIBudget struct {
	MaxUSDPerRun       float64 `toml:"max_usd_per_run"`
	MaxUSDPerDay       float64 `toml:"max_usd_per_day"`
	MaxTokensPerRun    int64   `toml:"max_tokens_per_run"`
	MaxTokensPerDay    int64   `toml:"max_tokens_per_day"`
	WarnRatio          float64 `toml:"warn_ratio"`
	BackoffBaseSeconds float64 `toml:"backoff_base_seconds"`
	BackoffMaxSeconds  float64 `toml:"backoff_max_seconds"`
}

// DefaultAPIBudget returns the built-in [usage.api_budget] defaults.
func DefaultAPIBudget() APIBudget {
	return APIBudget{WarnRatio: 0.80, BackoffBaseSeconds: 30, BackoffMaxSeconds: 600}
}

// validateAPIBudget refuses negative or non-finite caps, a warn ratio outside
// (0, 1], and a backoff window that is not positive or whose maximum is below
// its base.
func validateAPIBudget(section APIBudget) error {
	for _, key := range []struct {
		name  string
		value float64
	}{
		{"max_usd_per_run", section.MaxUSDPerRun},
		{"max_usd_per_day", section.MaxUSDPerDay},
	} {
		if !isFinite(key.value) || key.value < 0 {
			return errs.Configf("usage.api_budget.%s must be a finite, non-negative number; 0 turns the cap off", key.name)
		}
	}
	if section.MaxTokensPerRun < 0 || section.MaxTokensPerDay < 0 {
		return errs.Configf("usage.api_budget token caps must not be negative; 0 turns the cap off")
	}
	if !isFinite(section.WarnRatio) || section.WarnRatio <= 0 || section.WarnRatio > 1 {
		return errs.Configf("usage.api_budget.warn_ratio must be greater than 0 and at most 1")
	}
	if !isFinite(section.BackoffBaseSeconds) || section.BackoffBaseSeconds <= 0 {
		return errs.Configf("usage.api_budget.backoff_base_seconds must be a finite number greater than 0")
	}
	if !isFinite(section.BackoffMaxSeconds) || section.BackoffMaxSeconds < section.BackoffBaseSeconds {
		return errs.Configf("usage.api_budget.backoff_max_seconds must be a finite number no smaller than backoff_base_seconds")
	}
	return nil
}
