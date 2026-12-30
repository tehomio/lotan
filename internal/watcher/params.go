package watcher

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/security"
)

// ParamType identifies the allowed JSON/TOML scalar or list type for one
// parameter in a ParamSchema allowlist.
type ParamType string

const (
	ParamTypeString     ParamType = "string"
	ParamTypeInt        ParamType = "int"
	ParamTypeFloat      ParamType = "float"
	ParamTypeBool       ParamType = "bool"
	ParamTypeStringList ParamType = "string_list"
)

const defaultMaxParamStringLen = 4096

// ParamSpec declares the allowlist constraints for a single parameter key.
type ParamSpec struct {
	Type     ParamType `toml:"type" json:"type"`
	Required bool      `toml:"required" json:"required"`
	Pattern  string    `toml:"pattern,omitempty" json:"pattern,omitempty"`
	Enum     []string  `toml:"enum,omitempty" json:"enum,omitempty"`
	Min      *float64  `toml:"min,omitempty" json:"min,omitempty"`
	Max      *float64  `toml:"max,omitempty" json:"max,omitempty"`
	MaxLen   int       `toml:"max_len,omitempty" json:"max_len,omitempty"`
}

// ParamSchema is a fail-closed allowlist of parameter specifications keyed by
// parameter name. Any key not present in the schema is rejected.
type ParamSchema map[string]ParamSpec

const shellMetachars = ";&|$`()<>\\\n\r\x00"

// ContainsShellMetachars reports whether s contains any shell metacharacter or
// line/NUL control character: ; & | $ ` ( ) < > \ \n \r \x00.
func ContainsShellMetachars(s string) bool {
	return strings.ContainsAny(s, shellMetachars)
}

// ValidateSchema verifies that every entry in s has a valid ParamType, valid
// regex Pattern, and consistent bounds.
func (s ParamSchema) ValidateSchema() error {
	for _, key := range sortedKeys(s) {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("watcher: param schema contains empty key")
		}
		spec := s[key]
		switch spec.Type {
		case ParamTypeString, ParamTypeInt, ParamTypeFloat, ParamTypeBool, ParamTypeStringList:
		default:
			return fmt.Errorf("watcher: param %q has unsupported type %q", key, spec.Type)
		}
		if spec.Pattern != "" {
			if spec.Type != ParamTypeString && spec.Type != ParamTypeStringList {
				return fmt.Errorf("watcher: param %q pattern is only valid for string or string_list", key)
			}
			if _, err := regexp.Compile(spec.Pattern); err != nil {
				return fmt.Errorf("watcher: param %q invalid pattern: %w", key, err)
			}
		}
		if spec.Min != nil && spec.Max != nil && *spec.Min > *spec.Max {
			return fmt.Errorf("watcher: param %q min (%v) exceeds max (%v)", key, *spec.Min, *spec.Max)
		}
		if spec.MaxLen < 0 {
			return fmt.Errorf("watcher: param %q max_len must not be negative", key)
		}
	}
	return nil
}

// Validate validates params fail-closed against s and returns a normalized copy
// containing only allowlisted keys. Unknown keys, missing required keys, type
// mismatches, regex/enum/range violations, and shell metacharacters are all
// rejected.
func (s ParamSchema) Validate(params map[string]any) (map[string]any, error) {
	if err := s.ValidateSchema(); err != nil {
		return nil, err
	}
	for _, k := range sortedAnyKeys(params) {
		if _, ok := s[k]; !ok {
			return nil, fmt.Errorf("watcher: unknown parameter %s", security.SafeIdentifier(k, 64))
		}
	}

	out := make(map[string]any, len(params))
	for _, k := range sortedKeys(s) {
		spec := s[k]
		raw, present := params[k]
		if !present || raw == nil {
			if spec.Required {
				return nil, fmt.Errorf("watcher: missing required parameter %q", k)
			}
			continue
		}
		val, err := validateParamValue(k, spec, raw)
		if err != nil {
			return nil, err
		}
		out[k] = val
	}
	return out, nil
}

func validateParamValue(key string, spec ParamSpec, raw any) (any, error) {
	switch spec.Type {
	case ParamTypeString:
		str, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("watcher: param %q must be a string", key)
		}
		if err := validateStringConstraint(key, spec, str); err != nil {
			return nil, err
		}
		return str, nil

	case ParamTypeStringList:
		items, err := toStringSlice(key, raw)
		if err != nil {
			return nil, err
		}
		for i, item := range items {
			if err := validateStringConstraint(fmt.Sprintf("%s[%d]", key, i), spec, item); err != nil {
				return nil, err
			}
		}
		return items, nil

	case ParamTypeInt:
		n, err := toInt64(key, raw)
		if err != nil {
			return nil, err
		}
		f := float64(n)
		if spec.Min != nil && f < *spec.Min {
			return nil, fmt.Errorf("watcher: param %q is below min %v", key, *spec.Min)
		}
		if spec.Max != nil && f > *spec.Max {
			return nil, fmt.Errorf("watcher: param %q exceeds max %v", key, *spec.Max)
		}
		return n, nil

	case ParamTypeFloat:
		f, err := toFloat64(key, raw)
		if err != nil {
			return nil, err
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("watcher: param %q must be a finite number", key)
		}
		if spec.Min != nil && f < *spec.Min {
			return nil, fmt.Errorf("watcher: param %q is below min %v", key, *spec.Min)
		}
		if spec.Max != nil && f > *spec.Max {
			return nil, fmt.Errorf("watcher: param %q exceeds max %v", key, *spec.Max)
		}
		return f, nil

	case ParamTypeBool:
		b, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("watcher: param %q must be a bool", key)
		}
		return b, nil

	default:
		return nil, fmt.Errorf("watcher: param %q has unsupported type %q", key, spec.Type)
	}
}

func validateStringConstraint(key string, spec ParamSpec, str string) error {
	if ContainsShellMetachars(str) {
		return fmt.Errorf("watcher: param %q contains disallowed shell metacharacter", key)
	}
	maxLen := spec.MaxLen
	if maxLen == 0 {
		maxLen = defaultMaxParamStringLen
	}
	if len(str) > maxLen {
		return fmt.Errorf("watcher: param %q exceeds max length %d", key, maxLen)
	}
	if spec.Pattern != "" {
		re, err := regexp.Compile(spec.Pattern)
		if err != nil {
			return fmt.Errorf("watcher: param %q invalid pattern: %w", key, err)
		}
		if !re.MatchString(str) {
			return fmt.Errorf("watcher: param %q does not match required pattern", key)
		}
	}
	if len(spec.Enum) > 0 && !slices.Contains(spec.Enum, str) {
		return fmt.Errorf("watcher: param %q value is not in allowed enum", key)
	}
	return nil
}

func toStringSlice(key string, raw any) ([]string, error) {
	switch v := raw.(type) {
	case []string:
		return slices.Clone(v), nil
	case []any:
		out := make([]string, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("watcher: param %q[%d] must be a string", key, i)
			}
			out[i] = s
		}
		return out, nil
	default:
		return nil, fmt.Errorf("watcher: param %q must be a string_list", key)
	}
}

func toInt64(key string, raw any) (int64, error) {
	switch v := raw.(type) {
	case int:
		return int64(v), nil
	case int32:
		return int64(v), nil
	case int64:
		return v, nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("watcher: param %q must be an integer", key)
		}
		return n, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("watcher: param %q must be an integer", key)
		}
		if v < math.MinInt64 || v >= float64(math.MaxInt64) {
			return 0, fmt.Errorf("watcher: param %q integer out of range", key)
		}
		return int64(v), nil
	default:
		return 0, fmt.Errorf("watcher: param %q must be an integer", key)
	}
}

func toFloat64(key string, raw any) (float64, error) {
	switch v := raw.(type) {
	case float64:
		return v, nil
	case float32:
		return float64(v), nil
	case int:
		return float64(v), nil
	case int32:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case json.Number:
		f, err := strconv.ParseFloat(v.String(), 64)
		if err != nil {
			return 0, fmt.Errorf("watcher: param %q must be a number", key)
		}
		return f, nil
	default:
		return 0, fmt.Errorf("watcher: param %q must be a number", key)
	}
}

func sortedKeys(m ParamSchema) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedAnyKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
