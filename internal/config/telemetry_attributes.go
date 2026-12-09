// [telemetry.attributes]: the configured OpenTelemetry resource attributes,
// captured per layer by layer class and bounded on the merged result.
//
// LAYER CLASSES. Each layer is classified once, where Load lists and reads
// it: a layer held to the committed-only refusals (the committed policy, or
// an environment-named or explicit file that is the policy under another
// name, isCommittedLayer) is COMMITTED-CLASS; the home-local layer, the
// environment-named layer and the explicit --config file are LOCAL-CLASS. The
// legacy repository-relative local layer is never loaded, so no unconfirmed
// local layer reaches this capture; were one loaded it would be committed-class.
// Within a class the layers merge key by key in layer order, and a key set in
// both classes is reported only as local-class: a local attribute may override
// the process's own resource attributes, a committed one may only add.
//
// BOUNDS, the contract the telemetry package's ValidateResourceAttributes and
// both user-file readers apply too: at most 16 distinct keys across both
// classes; a key matches telemetryAttributeKeyPattern; a value is a string of
// 1 to 128 bytes with no control (Cc), format (Cf), line-separator or
// paragraph-separator code point. Every refusal names the key and never the
// value. TestTelemetryAttributesAgreeWithSharedVectors pins the agreement.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment.

package config

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
)

// telemetryAttributesKey is the key of the attributes table below [telemetry].
const telemetryAttributesKey = "attributes"

// Bounds of [telemetry.attributes].
const (
	maxTelemetryAttributes          = 16
	maxTelemetryAttributeValueBytes = 128
)

// telemetryAttributeKeyPattern is the resource-attribute key rule, the same
// pattern as telemetry.resourceAttributeKey.
var telemetryAttributeKeyPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,127}$`)

// isTelemetryAttributesKey reports whether k (the segments of a key) is
// telemetry.attributes or a key below it. Exact comparison: a case variant
// (ATTRIBUTES) is not the attributes table.
func isTelemetryAttributesKey(k toml.Key) bool {
	return len(k) >= 2 && k[0] == "telemetry" && k[1] == telemetryAttributesKey
}

// captureTelemetryAttributes decodes the [telemetry.attributes] a layer sets
// (top, with its metadata md) into cfg's attribute map of the layer's class,
// committed or local, key by key over what earlier layers of that class set.
// path names the layer in a refusal. A layer without the table leaves both
// maps untouched. An attributes value that is not a table, and an attribute
// value that is not a string, is refused naming the key and never the value.
//
// It runs after the layer's [telemetry] was decoded into cfg.Telemetry, so a
// [telemetry] that is not a table has already been refused as a type error.
func captureTelemetryAttributes(cfg *Config, md toml.MetaData, top map[string]toml.Primitive, path string, committed bool) error {
	p, ok := top["telemetry"]
	if !ok {
		return nil
	}
	var section map[string]toml.Primitive
	if err := md.PrimitiveDecode(p, &section); err != nil {
		return decodeFailure(path, err)
	}
	raw, ok := section[telemetryAttributesKey]
	if !ok {
		return nil
	}
	var value any
	if err := md.PrimitiveDecode(raw, &value); err != nil {
		return decodeFailure(path, err)
	}
	table, ok := value.(map[string]any)
	if !ok {
		return errs.Configf("%s: telemetry.attributes must be a table of string values", path)
	}
	dst := &cfg.Telemetry.LocalAttributes
	if committed {
		dst = &cfg.Telemetry.CommittedAttributes
	}
	for _, key := range slices.Sorted(maps.Keys(table)) {
		s, ok := table[key].(string)
		if !ok {
			return errs.Configf("%s: telemetry.attributes key %+q must have a string value", path, key)
		}
		if *dst == nil {
			*dst = map[string]string{}
		}
		(*dst)[key] = s
	}
	return nil
}

// validateTelemetryAttributes applies the override rule and the bounds to the
// merged attributes of section: a key in both LocalAttributes and
// CommittedAttributes is dropped from CommittedAttributes (into a new map, so
// a caller's map is never changed); then every key, local class first and in
// name order within a class, must match telemetryAttributeKeyPattern and
// carry a valid value (validTelemetryAttributeValue); then at most 16
// distinct keys may be set across both classes. Both maps are checked as
// given, an overridden committed value included, as
// telemetry.ValidateResourceAttributes checks both of its maps. A refusal
// names the key, never the value.
func validateTelemetryAttributes(section Telemetry) (Telemetry, error) {
	if err := checkTelemetryAttributeClass(section.LocalAttributes); err != nil {
		return Telemetry{}, err
	}
	if err := checkTelemetryAttributeClass(section.CommittedAttributes); err != nil {
		return Telemetry{}, err
	}
	distinct := distinctTelemetryAttributeKeys(section.LocalAttributes, section.CommittedAttributes)
	if distinct > maxTelemetryAttributes {
		return Telemetry{}, errs.Configf("telemetry.attributes sets %d distinct keys across the committed and local "+
			"layers; at most %d are allowed", distinct, maxTelemetryAttributes)
	}
	if distinct < len(section.LocalAttributes)+len(section.CommittedAttributes) {
		section.CommittedAttributes = dropOverriddenCommitted(section.LocalAttributes, section.CommittedAttributes)
	}
	return section, nil
}

// checkTelemetryAttributeClass checks every key of one attribute class, in
// name order: the key must match telemetryAttributeKeyPattern and its value
// must pass validTelemetryAttributeValue. A refusal names the key, never the
// value.
func checkTelemetryAttributeClass(attrs map[string]string) error {
	for _, key := range slices.Sorted(maps.Keys(attrs)) {
		if !telemetryAttributeKeyPattern.MatchString(key) {
			return errs.Configf("telemetry.attributes key %+q must match %s",
				key, telemetryAttributeKeyPattern.String())
		}
		if !validTelemetryAttributeValue(attrs[key]) {
			return errs.Configf("telemetry.attributes.%s must be a string of 1 to %d bytes on one "+
				"line with no control, format, line-separator or paragraph-separator character",
				key, maxTelemetryAttributeValueBytes)
		}
	}
	return nil
}

// distinctTelemetryAttributeKeys counts the keys of the union of local and
// committed.
func distinctTelemetryAttributeKeys(local, committed map[string]string) int {
	distinct := len(local)
	for key := range committed {
		if _, shadowed := local[key]; !shadowed {
			distinct++
		}
	}
	return distinct
}

// dropOverriddenCommitted returns a new map holding the entries of committed
// whose key local does not set; neither input map is changed.
func dropOverriddenCommitted(local, committed map[string]string) map[string]string {
	kept := make(map[string]string, len(committed))
	for key, value := range committed {
		if _, shadowed := local[key]; !shadowed {
			kept[key] = value
		}
	}
	return kept
}

// validTelemetryAttributeValue reports whether v is an attribute value the
// bounds admit: valid UTF-8 of 1 to 128 bytes holding no control (Cc), format
// (Cf), line-separator (U+2028) or paragraph-separator (U+2029) code point,
// the rule telemetry.ValidateResourceAttributes applies.
func validTelemetryAttributeValue(v string) bool {
	if len(v) < 1 || len(v) > maxTelemetryAttributeValueBytes || !utf8.ValidString(v) {
		return false
	}
	return !strings.ContainsFunc(v, func(r rune) bool {
		return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}
