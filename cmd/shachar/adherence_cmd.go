// The read-only `adherence` subcommand.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
)

const adherenceSubcommand = "adherence"

// The run.spawned keys the command prints as attribution, and no others.
const (
	spawnPersonaKey = "persona"
	spawnModelKey   = "model"
	spawnEffortKey  = "effort"
)

// adherencePayload is the --json document of `adherence`. Adherence is the
// same map run.summary carries under `adherence`, with exactly its five keys;
// Attribution is the persona, model and effort the run started on, when its
// run.spawned says so.
type adherencePayload struct {
	Run         string            `json:"run"`
	Adherence   map[string]any    `json:"adherence"`
	Attribution map[string]string `json:"attribution,omitempty"`
}

// runAdherenceSubcommand prints the orchestration adherence score of one
// Build run, computed from the journals alone ("Orchestration adherence is
// readable for a run with no summary").
//
// run.summary is written only when a Build run's bead closes, so a parked,
// live or lost run has none; this reads the same score for any Build run.
// It never writes: it opens no journal for append, so a run id with no
// journal is refused with one stderr line and creates nothing. The scheduler
// run id and a research run are refused. The only run.spawned keys it reads
// are persona, model and effort, for attribution; persona_source is not read,
// so the older label and fallback records and the orchestrator one print the
// same way.
func runAdherenceSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var asJSON bool
	fs := newSubcommandFlags(adherenceSubcommand)
	fs.BoolVar(&asJSON, "json", false, "machine-readable output")
	if code, ok := parseSubcommand(fs, argv, adherenceUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() == 0 {
		return subparserError(stderr, adherenceSubcommand, adherenceParserUsage,
			"the following arguments are required: run-id")
	}
	if code, ok := refuseExtras(fs, 1, adherenceUsage, stderr); !ok {
		return code
	}
	runID := fs.Arg(0)
	if err := validateRunID(runID, externalRun); err != nil {
		return admissionError(stderr, err)
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	score, records, err := scheduler.ReadAdherence(store.New(cfg, nil), runID)
	if err != nil {
		return admissionError(stderr, err)
	}
	if len(records) == 0 {
		return admissionError(stderr, fmt.Errorf("%s: no such run: it has no journal", runID))
	}
	if model.Replay(runID, records).IsResearch() {
		return admissionError(stderr, fmt.Errorf("%s: a research run has no adherence score", runID))
	}
	payload := adherencePayload{Run: runID, Adherence: score.Map(), Attribution: spawnAttribution(records)}
	emitTo(stdout, stderr, payload, renderAdherence(payload), opts.json || asJSON)
	return exitOK
}

// spawnAttribution reads persona, model and effort from the run's last
// run.spawned record that carries any of them. A string that is empty or not a
// string is absent; nil means the run's spawn recorded none.
func spawnAttribution(records []events.Event) map[string]string {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Event != events.RunSpawned {
			continue
		}
		out := map[string]string{}
		for _, key := range []string{spawnPersonaKey, spawnModelKey, spawnEffortKey} {
			if v, ok := records[i].Data[key].(string); ok && v != "" {
				out[key] = v
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// renderAdherence is the human rendering: one "key: value" line per component
// in the run.summary key order, then the attribution lines. The attribution is
// journal text, untrusted, and the whole document is scrubbed once.
func renderAdherence(p adherencePayload) string {
	lines := []string{"run: " + p.Run}
	for _, key := range []string{"poured", "personas_spawned", "position_reports", "review_gate_ran", "final_verb"} {
		lines = append(lines, fmt.Sprintf("%s: %v", key, p.Adherence[key]))
	}
	for _, key := range []string{spawnPersonaKey, spawnModelKey, spawnEffortKey} {
		if v, ok := p.Attribution[key]; ok {
			lines = append(lines, key+": "+v)
		}
	}
	return term.ScrubTerminalText(strings.Join(lines, "\n"))
}

func adherenceParserUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s adherence [-h] [--json] run-id\n", config.Program); err != nil {
		return
	}
}

func adherenceUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] adherence [--json] run-id\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Print a Build run's orchestration adherence score, computed from its"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "journal and the scheduler's alone, without changing either. It works for a"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "parked, live or lost run, which has no run.summary to read it from."); err != nil {
		return
	}
}
