// Validate one manual-session root's JSONL (8 MiB, 20,000 lines, 64 KiB per
// line), then stage and archive the original bytes and the shared fold result.
// The data allowlist (all events require molecule_root and goal_bead):
//
//   run.spawned      spawn, provider, model, persona, tier, effort, harness
//                    {name, version}; optional shachar_version
//   worker.started   spawn
//   worker.phase     phase, line; optional typed position keys: mol, parent,
//                    step, arm, lane, packages, outcome
//   input.requested (common keys only)
//   input.answered  (common keys only)
//   worker.usage     spawn; optional harness, token totals, legacy usage keys,
//                    steps and subagents (closed usage schemas below)
//   worker.finished spawn

package baseline

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/runrecord"
	"github.com/tehomio/lotan/internal/telemetry"
)

const (
	manualMaxBytes = 8 << 20
	manualMaxLines = 20_000
	manualMaxLine  = 64 << 10
)

// ManualDeps provides the phase declarations and optional Research review
// source to the importer.
type ManualDeps struct {
	// Now is the caller's clock; valid journals always supply the archive time
	// themselves, so the importer does not read this clock.
	Now func() time.Time
	// Phases maps position tokens to their declared phases.
	Phases runrecord.PhaseMap
	// Review supplies Research counts; nil leaves them unobserved.
	Review ReviewSource
}

// FoldManualJournal validates the entire journal before writing anything. It
// returns the path of the private archive entry named by the last event time.
func FoldManualJournal(ctx context.Context, archiveRoot, journalPath string, deps ManualDeps) (dir string, err error) {
	body, m, err := readManualJournal(journalPath)
	if err != nil {
		return "", err
	}
	archiveRoot, err = filepath.Abs(archiveRoot)
	if err != nil {
		return "", err
	}
	rootInfo, err := os.Lstat(archiveRoot)
	if err != nil {
		return "", fmt.Errorf("manual archive root: %w", err)
	}
	if !rootInfo.IsDir() {
		return "", errors.New("manual archive root is not a real directory")
	}
	// Resolve ancestor links after checking the final component, then pin its
	// identity for the staging writes and cleanup.
	archiveRoot, err = filepath.EvalSymlinks(archiveRoot)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(archiveRoot)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	if pinned, err := root.Stat("."); err != nil || !os.SameFile(rootInfo, pinned) {
		return "", errors.New("manual archive root changed before staging")
	}
	planned, err := archive.Plan(archiveRoot, m.run, m.when)
	if err != nil {
		return "", err
	}
	if !directChild(archiveRoot, planned) {
		return "", errors.New("manual archive destination escapes its root")
	}
	in := runrecord.Inputs{Origin: runrecord.OriginManual, Phases: deps.Phases}
	if m.workflow == runrecord.WorkflowResearch && deps.Review != nil {
		if counts, rounds, ok := deps.Review.ResearchCounts(ctx, m.root); ok {
			in.Review = &runrecord.ReviewSource{Counts: make(map[string]int64, len(counts)), Rounds: int64(rounds)}
			for key, count := range counts {
				in.Review.Counts[key] = int64(count)
			}
		}
	}
	record, err := runrecord.Marshal(runrecord.Fold(m.events, in))
	if err != nil {
		return "", err
	}
	return publishManual(root, rootInfo, m, body, record)
}

func readManualJournal(path string) ([]byte, manualRun, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, manualRun{}, fmt.Errorf("manual journal: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, manualRun{}, errors.New("manual journal is not a regular file")
	}
	body, err := readRegular(path, manualMaxBytes)
	if err != nil {
		return nil, manualRun{}, fmt.Errorf("manual journal: %w", err)
	}
	m, err := decodeManual(body)
	return body, m, err
}

func directChild(root, dest string) bool {
	rel, err := filepath.Rel(root, dest)
	return err == nil && rel != "." && rel != ".." && rel == filepath.Base(rel)
}

func publishManual(root *os.Root, info os.FileInfo, m manualRun, journal, record []byte) (dir string, err error) {
	if err := unchangedArchiveRoot(root.Name(), info); err != nil {
		return "", err
	}
	name := ".baseline-staging-" + rand.Text()
	if err := root.Mkdir(name, 0o700); err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, root.RemoveAll(name)) }()
	for _, file := range []struct {
		name string
		body []byte
	}{{"journal.jsonl", journal}, {archive.RecordFilename, record}} {
		f, err := root.OpenFile(filepath.Join(name, file.name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", err
		}
		if err := writeAndSync(f, file.body); err != nil {
			return "", err
		}
	}
	if err := syncManualDir(root, name); err != nil {
		return "", err
	}
	if err := unchangedArchiveRoot(root.Name(), info); err != nil {
		return "", err
	}
	stageInfo, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	result, err := archive.Move(filepath.Join(root.Name(), name), root.Name(), m.run, m.when)
	if err != nil {
		return "", err
	}
	if !result.Moved || !directChild(root.Name(), result.Path) {
		return "", errors.New("manual archive move did not land inside its root")
	}
	finalName := filepath.Base(result.Path)
	if landed, err := root.Lstat(finalName); err != nil || !os.SameFile(stageInfo, landed) {
		return "", errors.New("manual archive move did not preserve the staging directory")
	}
	if err := errors.Join(unchangedArchiveRoot(root.Name(), info), syncManualDir(root, ".")); err != nil {
		return "", errors.Join(err, root.RemoveAll(finalName))
	}
	return result.Path, nil
}

func unchangedArchiveRoot(path string, original os.FileInfo) error {
	if current, err := os.Lstat(path); err != nil || !current.IsDir() || !os.SameFile(original, current) {
		return errors.New("manual archive root changed during import")
	}
	return nil
}

func syncManualDir(root *os.Root, path string) error {
	dir, err := root.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

const (
	manualIDPrefix = `[a-z][a-z0-9]*-`
	manualIssueID  = manualIDPrefix + `[a-z0-9]+`
	// bd's Dolt wisp allocator adds the wisp prefix and a 4–8 digit base36 hash.
	manualWispID = manualIDPrefix + `wisp-[a-z0-9]{4,8}`
)

var (
	manualBead       = regexp.MustCompile(`^` + manualIssueID + `(\.[0-9]+)*$`)
	manualRootID     = regexp.MustCompile(`^(?:` + manualIssueID + `(\.[0-9]+)*|` + manualWispID + `)$`)
	manualPositionID = regexp.MustCompile(`^(?:` + manualIssueID + `|` + manualWispID + `)(\.[a-z0-9][a-z0-9-]*)*$`)
	manualToken      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,127}$`)
	manualModel      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:+-]{0,127}(/[a-zA-Z0-9][a-zA-Z0-9._:+-]{0,127})?$`)
	manualPhase      = regexp.MustCompile(`^[a-z][a-z0-9-]*\.[a-z][a-z0-9-]*$`)
	manualUTC        = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|\+00:00)$`)
)

type manualRun struct {
	root, goal, run, spawn, workflow string
	when                             time.Time
	events                           []events.Event
}

func decodeManual(body []byte) (manualRun, error) {
	var m manualRun
	var requested int
	for line := range bytes.SplitSeq(bytes.TrimSuffix(body, []byte("\n")), []byte("\n")) {
		n := len(m.events) + 1
		bad := func(reason string) (manualRun, error) {
			return manualRun{}, fmt.Errorf("manual journal line %d: %s", n, reason)
		}
		if n > manualMaxLines || len(line) > manualMaxLine {
			return bad("journal line or line count exceeds limit")
		}
		e, ok := manualEnvelope(line, int64(n))
		if !ok {
			return bad("invalid event envelope or sequence")
		}
		when, err := time.Parse(time.RFC3339Nano, e.TS)
		if err != nil || !manualUTC.MatchString(e.TS) || (n > 1 && when.Before(m.when)) {
			return bad("timestamp is not monotone RFC 3339 UTC")
		}
		if !validManualData(e) {
			return bad("event or event data is outside the allowlist")
		}
		root, goal := e.Data["molecule_root"].(string), e.Data["goal_bead"].(string)
		if n == 1 {
			m.root, m.goal, m.run = root, goal, "manual-"+root
			if e.Event != events.RunSpawned || !config.ValidRunID(m.run) {
				return bad("expected run.spawned with a valid run id")
			}
			m.spawn = e.Data["spawn"].(string)
		} else if e.Event == events.RunSpawned || m.events[n-2].Event == events.WorkerFinished {
			return bad("run.spawned must be first and worker.finished must be last")
		}
		if e.Run != m.run || root != m.root || goal != m.goal {
			return bad("inconsistent run, molecule root or goal bead")
		}
		if spawn, ok := e.Data["spawn"]; ok && spawn != m.spawn {
			return bad("inconsistent spawn")
		}
		switch e.Event {
		case events.InputRequested:
			requested++
		case events.InputAnswered:
			if requested == 0 {
				return bad("input.answered has no open input.requested")
			}
			requested--
		case events.WorkerPhase:
			if !m.acceptPosition(e.Data) {
				return bad("position does not belong to this root")
			}
		}
		m.when = when.UTC()
		m.events = append(m.events, manualFoldEvent(e, m.root))
	}
	return m, nil
}

func (m *manualRun) acceptPosition(data map[string]any) bool {
	mol, _ := data["mol"].(string)
	parent, _ := data["parent"].(string)
	if mol == "" || mol == m.root {
		if parent != "" {
			return false
		}
		if m.workflow == "" {
			m.workflow, _, _ = strings.Cut(data["phase"].(string), ".")
		}
		return true
	}
	return parent != ""
}

// The shared fold understands scheduler journal conventions. Translate only
// validated typed fields; never accept or persist a raw detail string.
func manualFoldEvent(e events.Event, root string) events.Event {
	switch e.Event {
	case events.RunSpawned:
		e.Data["bead"] = e.Data["goal_bead"]
		harness := e.Data["harness"].(map[string]any)
		e.Data["harness_name"], e.Data["harness_version"] = harness["name"], harness["version"]
	case events.WorkerPhase:
		if _, ok := e.Data["mol"]; !ok {
			e.Data["mol"] = root
		}
		var fields []string
		for _, key := range []string{"mol", "parent", "step", "arm", "lane", "outcome"} {
			if v, ok := e.Data[key].(string); ok && v != "" {
				fields = append(fields, key+"="+v)
			}
		}
		e.Data["detail"] = strings.Join(fields, " ")
	}
	return e
}

func manualEnvelope(line []byte, expected int64) (events.Event, bool) {
	if !utf8.Valid(line) {
		return events.Event{}, false
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	value, err := strictValue(d)
	obj, ok := value.(map[string]any)
	if err != nil || !ok || len(obj) != 6 || d.Decode(new(any)) != io.EOF {
		return events.Event{}, false
	}
	actor, _ := obj["actor"].(string)
	switch actor {
	case events.ActorScheduler, events.ActorWorker, events.ActorHuman:
	default:
		return events.Event{}, false
	}
	seq, sok := obj["seq"].(json.Number)
	ts, tok := obj["ts"].(string)
	kind, kok := obj["event"].(string)
	run, rok := obj["run"].(string)
	data, dok := obj["data"].(map[string]any)
	if !sok || !tok || !kok || !rok || !dok {
		return events.Event{}, false
	}
	n, err := seq.Int64()
	return events.Event{Seq: n, TS: ts, Actor: actor, Event: kind, Run: run, Data: data}, err == nil && n == expected
}

// strictValue preserves exact numeric types and rejects duplicate object keys
// at every level instead of allowing a later key to conceal an earlier one.
func strictValue(d *json.Decoder) (any, error) {
	value, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch value {
	case json.Delim('{'):
		obj := map[string]any{}
		for d.More() {
			token, err := d.Token()
			key, ok := token.(string)
			if err != nil || !ok {
				return nil, errors.New("invalid object key")
			}
			if _, exists := obj[key]; exists {
				return nil, errors.New("duplicate object key")
			}
			obj[key], err = strictValue(d)
			if err != nil {
				return nil, err
			}
		}
		_, err := d.Token()
		return obj, err
	case json.Delim('['):
		var list []any
		for d.More() {
			value, err := strictValue(d)
			if err != nil {
				return nil, err
			}
			list = append(list, value)
		}
		_, err := d.Token()
		return list, err
	case json.Delim('}'), json.Delim(']'):
		return nil, errors.New("unexpected closing delimiter")
	default:
		return value, nil
	}
}

type checkValue func(any) bool

type manualField struct {
	check    checkValue
	required bool
}

type manualSchema map[string]manualField

func required(check checkValue) manualField { return manualField{check, true} }
func optional(check checkValue) manualField { return manualField{check, false} }

func matching(re *regexp.Regexp, empty bool) checkValue {
	return func(value any) bool {
		v, ok := value.(string)
		return ok && ((empty && v == "") || re.MatchString(v))
	}
}

func integer(min int64) checkValue {
	return func(value any) bool {
		num, ok := value.(json.Number)
		if !ok {
			return false
		}
		n, err := num.Int64()
		return err == nil && n >= min
	}
}

func enum(values ...string) checkValue {
	return func(value any) bool {
		v, ok := value.(string)
		return ok && slices.Contains(values, v)
	}
}

func object(schema manualSchema) checkValue {
	return func(value any) bool {
		data, ok := value.(map[string]any)
		return ok && matchesSchema(data, schema, nil)
	}
}

func rows(check checkValue) checkValue {
	return func(value any) bool {
		list, ok := value.([]any)
		return ok && slices.IndexFunc(list, func(row any) bool { return !check(row) }) == -1
	}
}

// matchesSchema requires every mandatory field and rejects keys not in either
// schema. A nil second schema is an ordinary closed object, not a wildcard.
func matchesSchema(obj map[string]any, first, second manualSchema) bool {
	seen := 0
	for _, schema := range []manualSchema{first, second} {
		for key, rule := range schema {
			v, present := obj[key]
			if present {
				seen++
				if !rule.check(v) {
					return false
				}
			} else if rule.required {
				return false
			}
		}
	}
	return seen == len(obj)
}

var usageTokenKeys = [...]string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens"}

var (
	token          = matching(manualToken, false)
	modelToken     = matching(manualModel, false)
	nonnegative    = integer(0)
	positive       = integer(1)
	harnessObject  = object(manualSchema{"name": required(token), "version": required(token)})
	manualIdentity = manualSchema{
		"molecule_root": required(matching(manualRootID, false)),
		"goal_bead":     required(matching(manualBead, true)),
	}
	manualEvents = map[string]manualSchema{
		events.RunSpawned: {
			"spawn": required(token), "provider": required(token), "model": required(modelToken),
			"persona": required(token), "tier": required(token), "effort": required(token),
			"harness": required(harnessObject), "shachar_version": optional(token),
		},
		events.WorkerStarted: {"spawn": required(token)},
		events.WorkerPhase: {
			"phase": required(matching(manualPhase, false)), "line": required(positive),
			"mol": optional(matching(manualPositionID, false)), "step": optional(matching(manualPositionID, false)),
			"parent": optional(matching(manualPositionID, true)), "arm": optional(matching(manualToken, true)),
			"lane":     optional(enum(runrecord.LaneDirect, runrecord.LaneSingle, runrecord.LaneMulti)),
			"packages": optional(nonnegative), "outcome": optional(enum(runrecord.Outcomes...)),
		},
		events.InputRequested:      nil,
		events.InputAnswered:       nil,
		telemetry.WorkerUsageEvent: usageSchema(),
		events.WorkerFinished:      {"spawn": required(token)},
	}
)

func usageSchema() manualSchema {
	return withUsageTokens(manualSchema{
		"spawn": required(token), "harness": optional(harnessObject),
		"harness_name": optional(matching(manualToken, true)), "harness_version": optional(matching(manualToken, true)),
		"persona": optional(matching(manualToken, true)), "provider": optional(matching(manualToken, true)),
		"effort":        optional(matching(manualToken, true)),
		"request_model": optional(matching(manualModel, true)), "response_model": optional(matching(manualModel, true)),
		"total_input_tokens": optional(nonnegative), "total_output_tokens": optional(nonnegative),
		"chat_calls": optional(nonnegative), "tool_calls": optional(nonnegative), "subagent_calls": optional(nonnegative),
		"steps": optional(rows(usageRow(false))), "subagents": optional(rows(usageRow(true))),
	})
}

func usageRow(subagent bool) checkValue {
	row := manualSchema{
		"workflow": required(matching(manualToken, true)), "step": required(matching(manualToken, true)),
		"round": optional(nonnegative), "arm": required(matching(manualToken, true)),
		"complete": required(func(v any) bool { _, ok := v.(bool); return ok }),
	}
	if subagent {
		row["persona"], row["count"], row["round"] = required(token), required(positive), optional(positive)
		row["provider"], row["model"], row["effort"] = optional(token), optional(modelToken), optional(token)
	}
	validate := object(withUsageTokens(row))
	return func(v any) bool {
		if !validate(v) {
			return false
		}
		data := v.(map[string]any)
		if !data["complete"].(bool) {
			return true
		}
		for _, field := range usageTokenKeys {
			if _, ok := data[field]; !ok {
				return false
			}
		}
		return true
	}
}

func withUsageTokens(schema manualSchema) manualSchema {
	for _, key := range usageTokenKeys {
		schema[key] = optional(nonnegative)
	}
	return schema
}

func validManualData(e events.Event) bool {
	schema, ok := manualEvents[e.Event]
	return ok && matchesSchema(e.Data, manualIdentity, schema)
}
