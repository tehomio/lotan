// Decoding one TOML layer into a Config, done by BurntSushi/toml's struct
// decoder.
//
// DESIGN. Load starts from DefaultConfig and decodes every layer, lowest
// precedence first, straight into that one Config. Each layer is decoded into
// a map[string]toml.Primitive first, and decodeLayer then decodes the
// top-level keys it knows, in a fixed order, into the matching Config field.
// A key a layer leaves out is not touched, so the earlier value stands and
// nested tables ([worker.limits], [worker.env]) merge key by key. Arrays
// replace. Validation (load.go's validate) runs once, after every layer.
//
// UNKNOWN KEYS ARE FOUND BY AN EXACT-TAG WALK, NOT BY MetaData.Undecoded().
// BurntSushi matches a key to a field with a strings.EqualFold fallback, so
// "[zellij] MAX_PANES = 3" is decoded into max_panes and never reported as
// undecoded. unknownKeys walks every key in MetaData.Keys() against the
// Config type's `toml` tags with exact comparison instead, which catches all
// Undecoded() would and the case variants too. The case variant is still
// decoded, but the unknown-key refusal comes before Load returns, so no
// Config built from it escapes.
//
// THREE TYPED HOOKS (StringList, EnvVars, ArgvList) stringify non-string list
// items, env values and argv words, which a plain []string /
// map[string]string field would refuse.
//
// BEHAVIOUR ON REFUSED OR PATHOLOGICAL INPUT, by number (other files cite
// these):
//
//   - D1 Each layer is type-checked on its own. A wrong type in a lower layer
//     is refused even when a higher layer (or TEVEL_SCHEDULER_WORKER_CMD)
//     overrides it; state_dir is resolved per layer too.
//   - D2 Type and shape refusals read "<layer path>: <decoder text naming the
//     last key>". StringList, EnvVars and ArgvList carry their own phrases,
//     as "<path>: "<dotted key>" <phrase> (at line L, column C)".
//     "state_dir must be a string" is the one exception.
//   - D3 Unknown keys read "<layer path>: unknown key "<full.dotted.key>"".
//     Per section, the earliest layer's lexicographically smallest key wins.
//   - D4 Every decode-phase type error comes before every unknown-key and
//     value refusal. Within a section, unknown keys still come before value
//     refusals.
//   - D5 With two wrongly typed keys in one table of one layer, which one is
//     reported is random (BurntSushi walks the table in map order).
//   - D6 An integer with |n| >= 2^53 (above 2^53-1) for a float key is
//     refused at decode.
//   - D7 Unknown top-level keys and tables, case variants of
//     section names, and a top-level repo_root are ignored.
//   - D8 Non-string list items, env values and argv words are stringified
//     by the hooks below.
//   - D9 The committed-credential refusal asks MetaData.IsDefined rather than
//     a map lookup. It fires at a fixed point in Load.
//   - D10 A TABLE written as a [worker.env] value in two layers is not
//     deep-merged before stringification: the higher layer's table replaces
//     the lower one's. It is a multi-layer,
//     nonsensical input (an env var holding "map[a:1]"), so it is recorded
//     rather than given a hook that would have to keep raw tables around.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
)

// stringify renders one array element as a string — a non-string element is
// ACCEPTED and formatted, not refused.
//
// Booleans and floats use Go's own spelling ("true", "3"). Nothing writes such
// values — every array key in this config is a list of labels, paths or argv
// words — so the spelling only matters for pathological input.
func stringify(item any) string {
	switch v := item.(type) {
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// StringList is a config list of labels, paths or argv words. Its underlying
// type is []string, the old field type, so every consumer assigns it as
// before.
//
// It exists (D8) because a TOML array of non-strings ("include_labels = [1,
// 2]") was always accepted and stringified, and a plain []string field would
// make the decoder refuse it. Do not hand one to an `any` type switch that
// expects []string: it is a distinct type there, so convert with []string(x).
type StringList []string

// UnmarshalTOML replaces the list with data's elements, stringified. A value
// that is not an array is refused; the message never carries the value.
func (l *StringList) UnmarshalTOML(data any) error {
	items, ok := data.([]any)
	if !ok {
		return errors.New("must be an array")
	}
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = stringify(item)
	}
	*l = out
	return nil
}

// EnvVars is [worker] env, extra environment for a pane. Its underlying type
// is map[string]string, the old field type.
//
// It exists (D8) because an env value is a string to the process receiving
// it whatever it looked like in TOML ("N = 3" is "3"), and a plain
// map[string]string field would make the decoder refuse a non-string. Do not
// hand one to an `any` type switch that expects map[string]string.
type EnvVars map[string]string

// UnmarshalTOML MERGES data's entries, stringified, into the existing map,
// creating it when nil, so [worker.env] layers merge key by key. A value that
// is not a table, or an entry that is a table or array, is refused; the
// message never carries the value, which may be a credential.
func (e *EnvVars) UnmarshalTOML(data any) error {
	table, ok := data.(map[string]any)
	if !ok {
		return errors.New("must be a table of string values")
	}
	if *e == nil {
		*e = EnvVars{}
	}
	keys := make([]string, 0, len(table))
	for k := range table {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		switch table[k].(type) {
		case map[string]any, []any, []map[string]any:
			return fmt.Errorf("%s must be a string, number or boolean", k)
		}
		(*e)[k] = stringify(table[k])
	}
	return nil
}

// ArgvList is [worktree] setup_commands: an array of argv arrays. Its
// underlying type is [][]string, the old field type.
//
// It exists (D8) because argv words were always stringified ("[["echo",
// 1]]" runs "echo 1"), and because the nesting depth is part of the shape
// this key refuses when wrong. Do not hand one to an `any` type switch that
// expects [][]string.
type ArgvList [][]string

// UnmarshalTOML replaces the commands with data's rows, every word
// stringified. Anything but an array of arrays is refused; the message never
// carries the value.
func (a *ArgvList) UnmarshalTOML(data any) error {
	const badShape = "must be an array of argv arrays"
	rows, ok := data.([]any)
	if !ok {
		return errors.New(badShape)
	}
	out := make([][]string, len(rows))
	for i, raw := range rows {
		row, ok := raw.([]any)
		if !ok {
			return errors.New(badShape)
		}
		argv := make([]string, len(row))
		for j, word := range row {
			argv[j] = stringify(word)
		}
		out[i] = argv
	}
	*a = out
	return nil
}

// decodeFailure renders a decode-phase type or shape error for the layer at
// path. A toml.ParseError (a hook's refusal, or an out-of-range number) is
// rendered from its parts so the dotted key is %q-escaped and a position is
// given; anything else is BurntSushi's own text, which names the last key and
// the two types involved but never the value.
func decodeFailure(path string, err error) error {
	var pe toml.ParseError
	if errors.As(err, &pe) {
		return errs.Configf("%s: %q %s (at line %d, column %d)",
			path, pe.LastKey, pe.Message, pe.Position.Line, pe.Position.Col)
	}
	return errs.Configf("%s: %v", path, err)
}

// unknownKey is one key a layer set that no Config field is tagged with.
// section is its first segment, the step of validate that reports it.
type unknownKey struct {
	path, key, section string
}

// unknownKeys returns every key in md that names no Config field, sorted by
// dotted key. The comparison is EXACT, unlike the decoder's (see the file
// header).
//
// An unknown TOP-LEVEL key is ignored (D7); so is repo_root, which is not a
// config key. Below the top level a key ends at a map field (any key is
// allowed in [worker.env]) or at any scalar or list field, even with segments
// left: a table where a scalar belongs is the decoder's type error to report,
// not an unknown key. A retired key (retired, dotted "section.key", from
// warnRetiredUsageKeys, warnRetiredUsageEnabled and warnRetiredWorkerKeys; or a
// whole retired top-level table, "fleets" or "fleet") and anything below it is
// not unknown: it was warned about and is ignored. Nor is
// telemetry.attributes or any key below it (isTelemetryAttributesKey):
// captureTelemetryAttributes decodes that table, which has no field of its
// own.
func unknownKeys(md toml.MetaData, path string, retired map[string]bool) []unknownKey {
	root := reflect.TypeFor[Config]()
	var out []unknownKey
	for _, k := range md.Keys() {
		if len(k) == 0 || k[0] == "repo_root" {
			continue
		}
		if retired[k[0]] || (len(k) >= 2 && retired[k[0]+"."+k[1]]) {
			continue
		}
		if isTelemetryAttributesKey(k) {
			continue
		}
		field, ok := fieldByTag(root, k[0])
		if !ok {
			continue
		}
		if !knownBelow(field.Type, k[1:]) {
			out = append(out, unknownKey{path: path, key: k.String(), section: k[0]})
		}
	}
	slices.SortFunc(out, func(a, b unknownKey) int { return strings.Compare(a.key, b.key) })
	return out
}

// knownBelow reports whether rest, the segments of a key below a field of
// type t, names something t can hold.
func knownBelow(t reflect.Type, rest []string) bool {
	for _, segment := range rest {
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Struct {
			t = t.Elem()
		}
		if t.Kind() == reflect.Map {
			// A map accepts any key; the segment is that key and the walk
			// goes on into the element type (a no-op for map[string]string,
			// strict for map[string]AlertSource).
			t = t.Elem()
			continue
		}
		if t.Kind() != reflect.Struct {
			// Any other leaf stops the walk and leaves a shape error to the
			// decoder.
			return true
		}
		field, ok := fieldByTag(t, segment)
		if !ok {
			return false
		}
		t = field.Type
	}
	return true
}

// fieldByTag finds the field of struct type t whose `toml` tag is exactly
// tag.
func fieldByTag(t reflect.Type, tag string) (reflect.StructField, bool) {
	for i := range t.NumField() {
		if f := t.Field(i); f.Tag.Get("toml") == tag {
			return f, true
		}
	}
	return reflect.StructField{}, false
}

// layerDestination is one top-level key and the Config field it decodes into.
type layerDestination struct {
	key string
	dst any
}

// layerDestinations lists, in decode order, every top-level key decodeLayer
// decodes straight into cfg. state_dir is not here (it is resolved against
// the repository root first) and neither is repo_root (never decoded).
//
// fleets comes first: decodeLayer nils cfg.Fleets before decoding it.
func layerDestinations(cfg *Config) []layerDestination {
	return []layerDestination{
		{"fleets", &cfg.Fleets},
		{"selection", &cfg.Selection},
		{"poll_interval_seconds", &cfg.PollIntervalSeconds},
		{"zellij", &cfg.Zellij},
		{"multiplexer", &cfg.Multiplexer},
		{"worker", &cfg.Worker},
		{"antigravity", &cfg.Antigravity},
		{"worktree", &cfg.Worktree},
		{"fleet", &cfg.Fleet},
		{"guardrails", &cfg.Guardrails},
		{"reap", &cfg.Reap},
		{"reload", &cfg.Reload},
		{"refresh", &cfg.Refresh},
		{"tracker", &cfg.Tracker},
		{"stall", &cfg.Stall},
		{"compact", &cfg.Compact},
		{"prompts", &cfg.Prompts},
		{"usage", &cfg.Usage},
		{"update", &cfg.Update},
		{"telemetry", &cfg.Telemetry},
		{"spawn_budget", &cfg.SpawnBudget},
		{"top_tier", &cfg.TopTier},
		{"server", &cfg.Server},
		{"git", &cfg.Git},
		{"forge", &cfg.Forge},
		{"notifications", &cfg.Notifications},
		{"supervisor", &cfg.Supervisor},
		{"disk", &cfg.Disk},
		{"release_pipeline", &cfg.ReleasePipeline},
	}
}

// decodeSelection decodes a layer's [selection] table into cfg.Selection key by
// key, so a retired key (retiredSelectionKeys) holding the wrong TOML type is
// warned and cleared like any other and never a decode error: its decode error
// is dropped, which leaves the field as it was (only domain_dimension
// survives normalizeDrains, as data). Every other key keeps the decoder's type
// refusals. A value that is not a table is decoded the ordinary way, which
// refuses it.
func decodeSelection(cfg *Config, md toml.MetaData, p toml.Primitive) error {
	var raw any
	if err := md.PrimitiveDecode(p, &raw); err != nil {
		return err
	}
	if _, isTable := raw.(map[string]any); !isTable {
		return md.PrimitiveDecode(p, &cfg.Selection)
	}
	var fields map[string]toml.Primitive
	if err := md.PrimitiveDecode(p, &fields); err != nil {
		return err
	}
	dst := reflect.ValueOf(&cfg.Selection).Elem()
	for key, sub := range fields {
		for i := range dst.NumField() {
			tag := dst.Type().Field(i).Tag.Get("toml")
			if !strings.EqualFold(tag, key) {
				continue
			}
			err := md.PrimitiveDecode(sub, dst.Field(i).Addr().Interface())
			if err != nil && !slices.Contains(retiredSelectionKeys, "selection."+tag) {
				return err
			}
			break
		}
	}
	return nil
}

// decodeLayer decodes one layer's top-level keys (top, with its metadata md)
// into cfg, leaving every key the layer does not set untouched. path names
// the layer in a refusal.
//
// state_dir is resolved per layer, against repoRoot, and its own refusal text
// is returned unwrapped. The retired tables fleets and fleet are never
// decoded, and decodeSelection skips the retired selection keys.
//
// Retired keys (selection_mode.go) a layer sets are recorded, and once the
// mode accumulated so far is drains, normalizeDrains warns and clears them. It
// runs on every layer, so a mode set by a later layer clears and warns the
// keys an earlier layer set; in legacy mode nothing is written.
//
// [telemetry.attributes] is not decoded into any Telemetry field by the
// struct decoder (no field is tagged attributes); captureTelemetryAttributes
// adds it, last, to the attribute map of the layer's class: committed for a
// layer held to the committed-only refusals, local otherwise.
func decodeLayer(cfg *Config, md toml.MetaData, top map[string]toml.Primitive, path, repoRoot string, committed, identityLayer bool) error {
	if p, ok := top["state_dir"]; ok {
		var raw any
		if err := md.PrimitiveDecode(p, &raw); err != nil {
			return decodeFailure(path, err)
		}
		stateDir, err := resolvePath(raw, repoRoot, cfg.StateDir)
		if err != nil {
			return err
		}
		cfg.StateDir = stateDir
	}
	for _, d := range layerDestinations(cfg) {
		p, ok := top[d.key]
		if !ok {
			continue
		}
		var err error
		switch d.key {
		case "fleets", "fleet":
			// Retired tables: whatever they hold is never decoded, so no
			// shape of them is a load error. normalizeDrains clears them.
			continue
		case "selection":
			err = decodeSelection(cfg, md, p)
		case "supervisor":
			err = decodeSupervisor(&cfg.Supervisor, md, p)
		case "tracker":
			err = decodeTracker(&cfg.Tracker, md, p, identityLayer)
		case "worker":
			err = decodeWorker(&cfg.Worker, md, p)
		default:
			err = md.PrimitiveDecode(p, d.dst)
		}
		if err != nil {
			return decodeFailure(path, err)
		}
	}
	recordRetiredKeys(cfg, md, path)
	if cfg.Selection.Mode == SelectionModeDrains {
		normalizeDrains(cfg)
	}
	return captureTelemetryAttributes(cfg, md, top, path, committed)
}

// decodeWorker decodes one layer's [worker] table into dst. The struct decoder
// replaces a whole Profiles map entry with a zeroed struct, dropping the
// fields a lower layer set, so the entries the layer names are decoded again
// field by field over the earlier layer's value.
func decodeWorker(dst *Worker, md toml.MetaData, p toml.Primitive) error {
	earlier := maps.Clone(dst.Profiles)
	if err := md.PrimitiveDecode(p, dst); err != nil {
		return err
	}
	var top map[string]toml.Primitive
	if err := md.PrimitiveDecode(p, &top); err != nil {
		return err
	}
	pp, ok := top["profiles"]
	if !ok {
		return nil
	}
	var layer map[string]toml.Primitive
	if err := md.PrimitiveDecode(pp, &layer); err != nil {
		return err
	}
	for name, ep := range layer {
		prof := earlier[name]
		var fields map[string]toml.Primitive
		if err := md.PrimitiveDecode(ep, &fields); err != nil {
			return err
		}
		if err := decodeFields(md, fields, reflect.ValueOf(&prof).Elem()); err != nil {
			return err
		}
		dst.Profiles[name] = prof
	}
	return nil
}

// decodeTracker decodes one layer's [tracker] table into section. Outside the user layers
// (identityLayer false) the retired shape, server_host and server_port are never decoded, so a
// value of any type is ignored rather than refused (warnRetiredTrackerKeys warned about it).
func decodeTracker(section *Tracker, md toml.MetaData, p toml.Primitive, identityLayer bool) error {
	if identityLayer {
		return md.PrimitiveDecode(p, section)
	}
	rest := struct {
		CommitIntervalSeconds float64         `toml:"commit_interval_seconds"`
		External              TrackerExternal `toml:"external"`
	}{section.CommitIntervalSeconds, section.External}
	if err := md.PrimitiveDecode(p, &rest); err != nil {
		return err
	}
	section.CommitIntervalSeconds, section.External = rest.CommitIntervalSeconds, rest.External
	return nil
}
