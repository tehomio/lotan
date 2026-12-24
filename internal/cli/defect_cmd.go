// The `defect` subcommand: list, show, ingest, retro and resume the escaped
// defects of a hub repository (every verb a thin client of the hub's defect
// API, internal/hubserver/defects.go) or, for list and show, of this
// repository's standalone defect store (`supervisor defects`'s defects.sqlite).
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/term"
)

const (
	defectSubcommand = "defect"
	// defectSchema identifies every `defect` JSON document.
	defectSchema = "lotan.defect.cli/v1"

	defectVerbList   = "list"
	defectVerbShow   = "show"
	defectVerbIngest = "ingest"
	defectVerbRetro  = "retro"
	defectVerbResume = "resume"

	defectTargetHub   = "hub"
	defectTargetLocal = "local"

	// defectDefaultLimit and defectMaxLimit bound a list, matching the hub's.
	defectDefaultLimit = 100
	defectMaxLimit     = 500
	// defectLocalEventLimit and defectLocalRetroScan bound a local show.
	defectLocalEventLimit = 50
	defectLocalRetroScan  = 500
)

// defectVerbFlags is, per verb, the verb-specific flags it accepts; a flag set
// for another verb is a usage error rather than silently ignored.
var defectVerbFlags = map[string][]string{
	defectVerbList:   {"status", "origin-epic", "limit"},
	defectVerbShow:   {},
	defectVerbIngest: {"source", "file"},
	defectVerbRetro:  {"file"},
	defectVerbResume: {},
}

// defectAllVerbFlags is every verb-specific flag name.
var defectAllVerbFlags = []string{"status", "origin-epic", "limit", "source", "file"}

// defectOriginDoc is where a defect escaped from.
type defectOriginDoc struct {
	Epic       string `json:"epic"`
	Bead       string `json:"bead"`
	Commit     string `json:"commit"`
	Confidence string `json:"confidence"`
}

// defectDoc is one defect as `defect` reports it.
type defectDoc struct {
	DefectID        string          `json:"defect_id"`
	Fingerprint     string          `json:"fingerprint"`
	SourceKind      string          `json:"source_kind"`
	Service         string          `json:"service"`
	Severity        string          `json:"severity"`
	Status          string          `json:"status"`
	Title           string          `json:"title"`
	BeadID          string          `json:"bead_id"`
	SoakID          string          `json:"soak_id"`
	DeploySHA       string          `json:"deploy_sha"`
	FixPRNumber     int             `json:"fix_pr_number"`
	FixDeploySHA    string          `json:"fix_deploy_sha"`
	FixAttempts     int             `json:"fix_attempts"`
	RecurrenceCount int             `json:"recurrence_count"`
	OccurrenceCount int             `json:"occurrence_count"`
	Origin          defectOriginDoc `json:"origin"`
	EscapeClass     string          `json:"escape_class"`
	FirstSeenAt     string          `json:"first_seen_at"`
	LastSeenAt      string          `json:"last_seen_at"`
	ResolvedAt      string          `json:"resolved_at,omitempty"`
	// Evidence is the sanitized lotan.defect.evidence/v1 the defect carries;
	// only `show` fills it.
	Evidence json.RawMessage `json:"evidence,omitempty"`
}

// defectEventDoc is one recorded occurrence of a defect.
type defectEventDoc struct {
	EventID     string `json:"event_id"`
	Source      string `json:"source"`
	SourceKind  string `json:"source_kind"`
	Fingerprint string `json:"fingerprint"`
	DeploySHA   string `json:"deploy_sha"`
	SoakID      string `json:"soak_id"`
	Severity    string `json:"severity"`
	OccurredAt  string `json:"occurred_at"`
	IngestedAt  string `json:"ingested_at"`
}

// defectRetroDoc is one escape retro filed for a defect.
type defectRetroDoc struct {
	RetroID       string `json:"retro_id"`
	DefectID      string `json:"defect_id"`
	OriginEpic    string `json:"origin_epic"`
	EscapeStage   string `json:"escape_stage"`
	EscapeClass   string `json:"escape_class"`
	Summary       string `json:"summary"`
	SiblingsFound int    `json:"siblings_found"`
	SiblingsFiled int    `json:"siblings_filed"`
	Tier2Eligible bool   `json:"tier2_eligible"`
	Tier2BeadID   string `json:"tier2_bead_id"`
	CreatedAt     string `json:"created_at"`
}

// defectBreakerDoc is a hub repository's circuit-breaker state.
type defectBreakerDoc struct {
	StormPaused    bool   `json:"storm_paused"`
	StormPausedAt  string `json:"storm_paused_at,omitempty"`
	Halted         bool   `json:"halted"`
	HaltReason     string `json:"halt_reason,omitempty"`
	AutoDrains     int    `json:"auto_drains"`
	MaxOpenDefects int    `json:"max_open_defects"`
}

// defectHeader opens every `defect` document.
type defectHeader struct {
	Schema  string `json:"schema"`
	Command string `json:"command"`
	// Target is "hub" (the hub's defect API) or "local" (this repository's
	// standalone store).
	Target  string `json:"target"`
	HubRepo string `json:"hub_repo,omitempty"`
}

type defectListDoc struct {
	defectHeader
	Breaker *defectBreakerDoc `json:"breaker,omitempty"`
	Defects []defectDoc       `json:"defects"`
}

type defectShowDoc struct {
	defectHeader
	Defect defectDoc        `json:"defect"`
	Events []defectEventDoc `json:"events"`
	Retros []defectRetroDoc `json:"retros"`
}

type defectIngestItemDoc struct {
	DefectID    string `json:"defect_id"`
	Fingerprint string `json:"fingerprint"`
	Status      string `json:"status"`
	BeadID      string `json:"bead_id"`
	Correlated  bool   `json:"correlated"`
}

type defectIngestDoc struct {
	defectHeader
	Source     string                `json:"source"`
	Received   int                   `json:"received"`
	Recorded   int                   `json:"recorded"`
	Correlated int                   `json:"correlated"`
	Wakes      int                   `json:"wakes"`
	Defects    []defectIngestItemDoc `json:"defects"`
}

type defectRetroResultDoc struct {
	defectHeader
	RetroID       string   `json:"retro_id"`
	DefectID      string   `json:"defect_id"`
	SiblingsFound int      `json:"siblings_found"`
	SiblingsFiled int      `json:"siblings_filed"`
	SiblingBeads  []string `json:"sibling_beads"`
	Tier2Eligible bool     `json:"tier2_eligible"`
	Tier2Reason   string   `json:"tier2_reason,omitempty"`
	Tier2BeadID   string   `json:"tier2_bead_id,omitempty"`
}

type defectResumeDoc struct {
	defectHeader
	Breaker defectBreakerDoc `json:"breaker"`
}

// ---- the hub's reply views ----

type hubDefectView struct {
	DefectID        string `json:"defectId"`
	Fingerprint     string `json:"fingerprint"`
	SourceKind      string `json:"sourceKind"`
	Service         string `json:"service"`
	Severity        string `json:"severity"`
	Status          string `json:"status"`
	Title           string `json:"title"`
	BeadID          string `json:"beadId"`
	SoakID          string `json:"soakId"`
	DeploySHA       string `json:"deploySha"`
	FixPRNumber     int    `json:"fixPrNumber"`
	FixDeploySHA    string `json:"fixDeploySha"`
	FixAttempts     int    `json:"fixAttempts"`
	RecurrenceCount int    `json:"recurrenceCount"`
	OccurrenceCount int    `json:"occurrenceCount"`
	Origin          struct {
		Epic       string `json:"epic"`
		Bead       string `json:"bead"`
		Commit     string `json:"commit"`
		Confidence string `json:"confidence"`
	} `json:"origin"`
	EscapeClass string          `json:"escapeClass"`
	FirstSeenAt string          `json:"firstSeenAt"`
	LastSeenAt  string          `json:"lastSeenAt"`
	ResolvedAt  string          `json:"resolvedAt"`
	Evidence    json.RawMessage `json:"evidence"`
}

func (h hubDefectView) doc(withEvidence bool) defectDoc {
	d := defectDoc{
		DefectID: h.DefectID, Fingerprint: h.Fingerprint, SourceKind: h.SourceKind, Service: h.Service,
		Severity: h.Severity, Status: h.Status, Title: h.Title, BeadID: h.BeadID, SoakID: h.SoakID,
		DeploySHA: h.DeploySHA, FixPRNumber: h.FixPRNumber, FixDeploySHA: h.FixDeploySHA, FixAttempts: h.FixAttempts,
		RecurrenceCount: h.RecurrenceCount, OccurrenceCount: h.OccurrenceCount,
		Origin:      defectOriginDoc{Epic: h.Origin.Epic, Bead: h.Origin.Bead, Commit: h.Origin.Commit, Confidence: h.Origin.Confidence},
		EscapeClass: h.EscapeClass, FirstSeenAt: h.FirstSeenAt, LastSeenAt: h.LastSeenAt, ResolvedAt: h.ResolvedAt,
	}
	if withEvidence {
		d.Evidence = validEvidence(string(h.Evidence))
	}
	return d
}

// validEvidence returns raw when it is a non-empty JSON object, else nothing.
func validEvidence(raw string) json.RawMessage {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" || raw == "null" || !json.Valid([]byte(raw)) {
		return nil
	}
	return json.RawMessage(raw)
}

type hubBreakerView struct {
	StormPaused    bool   `json:"stormPaused"`
	StormPausedAt  string `json:"stormPausedAt"`
	Halted         bool   `json:"halted"`
	HaltReason     string `json:"haltReason"`
	AutoDrains     int    `json:"autoDrains"`
	MaxOpenDefects int    `json:"maxOpenDefects"`
}

func (b hubBreakerView) doc() defectBreakerDoc { return defectBreakerDoc(b) }

// ---- command ----

func runDefectSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var (
		asJSON     = opts.json
		hubRepo    string
		local      bool
		status     string
		originEpic string
		limit      = defectDefaultLimit
		source     string
		file       string
	)
	fs := newSubcommandFlags(defectSubcommand)
	fs.BoolVar(&asJSON, "json", opts.json, "print the "+defectSchema+" JSON document")
	fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id")
	fs.BoolVar(&local, "local", false, "read this repository's standalone defect store (list and show only)")
	fs.StringVar(&status, "status", "", "list only defects in this status")
	fs.StringVar(&originEpic, "origin-epic", "", "list only defects that escaped from this epic")
	fs.IntVar(&limit, "limit", defectDefaultLimit, "most defects to list")
	fs.StringVar(&source, "source", "", "defect webhook source to ingest as")
	fs.StringVar(&file, "file", "-", "JSON document to send (- reads stdin)")
	if code, ok := parseSubcommand(fs, argv, defectUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() == 0 {
		return refuseUsage(stderr, "defect needs a verb (list, show, ingest, retro or resume)", defectUsage)
	}
	verb, args := fs.Arg(0), fs.Args()[1:]
	allowed, known := defectVerbFlags[verb]
	if !known {
		return refuseUsage(stderr, fmt.Sprintf("unknown defect verb %q (want list, show, ingest, retro or resume)", verb), defectUsage)
	}
	for _, name := range defectAllVerbFlags {
		if fs.Changed(name) && !slices.Contains(allowed, name) {
			return refuseUsage(stderr, fmt.Sprintf("--%s does not apply to `defect %s`", name, verb), defectUsage)
		}
	}
	wantArgs := 0
	if verb == defectVerbShow || verb == defectVerbRetro {
		wantArgs = 1
	}
	if len(args) != wantArgs {
		return refuseUsage(stderr, fmt.Sprintf("`defect %s` takes %d positional argument(s), got %d", verb, wantArgs, len(args)), defectUsage)
	}
	if msg := defectTargetError(verb, hubRepo, local); msg != "" {
		return refuseUsage(stderr, msg, defectUsage)
	}
	if limit < 1 || limit > defectMaxLimit {
		return refuseUsage(stderr, fmt.Sprintf("--limit must be an integer in 1..%d", defectMaxLimit), defectUsage)
	}
	if status != "" && !validDefectStatusFilter(status) {
		return refuseUsage(stderr, fmt.Sprintf("unknown defect status %q", status), defectUsage)
	}
	cmd := defectCommand{
		verb: verb, hubRepo: hubRepo, local: local, asJSON: asJSON, opts: opts, stdout: stdout, stderr: stderr,
		status: status, originEpic: originEpic, limit: limit, source: source, file: file,
	}
	if len(args) == 1 {
		cmd.defectID = args[0]
	}
	return cmd.run()
}

// defectTargetError is the usage refusal for a verb's target flags, or "".
func defectTargetError(verb, hubRepo string, local bool) string {
	switch {
	case local && hubRepo != "":
		return "--hub-repo and --local are mutually exclusive"
	case local && verb != defectVerbList && verb != defectVerbShow:
		return fmt.Sprintf("`defect %s` acts on a hub; pass --hub-repo R (--local serves list and show only)", verb)
	case verb == defectVerbIngest:
		return ""
	case !local && strings.TrimSpace(hubRepo) == "":
		if verb != defectVerbList && verb != defectVerbShow {
			return fmt.Sprintf("`defect %s` needs --hub-repo R", verb)
		}
		return fmt.Sprintf("`defect %s` needs --hub-repo R or --local", verb)
	}
	return ""
}

func validDefectStatusFilter(s string) bool {
	switch defects.DefectStatus(s) {
	case defects.DefectOpen, defects.DefectRemediating, defects.DefectFixed, defects.DefectSoaking,
		defects.DefectResolved, defects.DefectUnreproducible, defects.DefectOscillating, defects.DefectSuppressed:
		return true
	}
	return false
}

// defectCommand is one parsed `defect` invocation.
type defectCommand struct {
	verb, hubRepo, defectID string
	local, asJSON           bool
	opts                    options
	stdout, stderr          io.Writer
	status, originEpic      string
	limit                   int
	source, file            string
}

func (c defectCommand) header() defectHeader {
	h := defectHeader{Schema: defectSchema, Command: c.verb, Target: defectTargetHub, HubRepo: c.hubRepo}
	if c.local {
		h.Target = defectTargetLocal
	}
	return h
}

func (c defectCommand) run() int {
	switch {
	case c.local && c.verb == defectVerbList:
		return c.localList()
	case c.local:
		return c.localShow()
	}
	switch c.verb {
	case defectVerbList:
		return c.hubList()
	case defectVerbShow:
		return c.hubShow()
	case defectVerbIngest:
		return c.hubIngest()
	case defectVerbRetro:
		return c.hubRetro()
	default:
		return c.hubResume()
	}
}

func (c defectCommand) emit(doc any, text string) int {
	emitTo(c.stdout, c.stderr, doc, term.ScrubTerminalText(text), c.asJSON)
	return exitOK
}

// ---- hub verbs ----

func (c defectCommand) hubList() int {
	q := url.Values{}
	if c.status != "" {
		q.Set("status", c.status)
	}
	if c.originEpic != "" {
		q.Set("originEpic", c.originEpic)
	}
	q.Set("limit", fmt.Sprint(c.limit))
	raw, code, ok := callHubAction(defectSubcommand+" "+c.verb, serverAction{method: http.MethodGet, path: repoPath(c.hubRepo, "defects") + "?" + q.Encode()}, c.asJSON, c.stdout, c.stderr)
	if !ok {
		return code
	}
	var reply struct {
		Status  hubBreakerView  `json:"status"`
		Defects []hubDefectView `json:"defects"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable(defectSubcommand+" "+c.verb, c.stderr)
	}
	breaker := reply.Status.doc()
	doc := defectListDoc{defectHeader: c.header(), Breaker: &breaker, Defects: make([]defectDoc, 0, len(reply.Defects))}
	for _, d := range reply.Defects {
		doc.Defects = append(doc.Defects, d.doc(false))
	}
	return c.emit(doc, renderDefectList(doc))
}

func (c defectCommand) hubShow() int {
	raw, code, ok := callHubAction(defectSubcommand+" "+c.verb, serverAction{method: http.MethodGet, path: repoPath(c.hubRepo, "defects", c.defectID)}, c.asJSON, c.stdout, c.stderr)
	if !ok {
		return code
	}
	var reply struct {
		Defect hubDefectView `json:"defect"`
		Events []struct {
			EventID     string `json:"eventId"`
			Source      string `json:"source"`
			SourceKind  string `json:"sourceKind"`
			Fingerprint string `json:"fingerprint"`
			DeploySHA   string `json:"deploySha"`
			SoakID      string `json:"soakId"`
			Severity    string `json:"severity"`
			OccurredAt  string `json:"occurredAt"`
			IngestedAt  string `json:"ingestedAt"`
		} `json:"events"`
		Retros []struct {
			RetroID       string `json:"retroId"`
			DefectID      string `json:"defectId"`
			OriginEpic    string `json:"originEpic"`
			EscapeStage   string `json:"escapeStage"`
			EscapeClass   string `json:"escapeClass"`
			Summary       string `json:"summary"`
			SiblingsFound int    `json:"siblingsFound"`
			SiblingsFiled int    `json:"siblingsFiled"`
			Tier2Eligible bool   `json:"tier2Eligible"`
			Tier2BeadID   string `json:"tier2BeadId"`
			CreatedAt     string `json:"createdAt"`
		} `json:"retros"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable(defectSubcommand+" "+c.verb, c.stderr)
	}
	doc := defectShowDoc{defectHeader: c.header(), Defect: reply.Defect.doc(true),
		Events: make([]defectEventDoc, 0, len(reply.Events)), Retros: make([]defectRetroDoc, 0, len(reply.Retros))}
	for _, e := range reply.Events {
		doc.Events = append(doc.Events, defectEventDoc(e))
	}
	for _, r := range reply.Retros {
		doc.Retros = append(doc.Retros, defectRetroDoc(r))
	}
	return c.emit(doc, renderDefectShow(doc))
}

func (c defectCommand) hubIngest() int {
	if strings.TrimSpace(c.source) == "" {
		return refuseUsage(c.stderr, "`defect ingest` needs --source S", defectUsage)
	}
	body, err := readJSONInput(c.file, defects.MaxBodyBytes)
	if err != nil {
		return refuseUsage(c.stderr, fmt.Sprintf("defect ingest: %v", err), defectUsage)
	}
	act := serverAction{method: http.MethodPost, path: "/api/v1/defects/ingest/" + url.PathEscape(c.source), body: body}
	raw, code, ok := callHubAction(defectSubcommand+" "+c.verb, act, c.asJSON, c.stdout, c.stderr)
	if !ok {
		return code
	}
	var reply struct {
		Source     string `json:"source"`
		HubRepoID  string `json:"hubRepoId"`
		Received   int    `json:"received"`
		Recorded   int    `json:"recorded"`
		Correlated int    `json:"correlated"`
		Wakes      int    `json:"wakes"`
		Defects    []struct {
			DefectID    string `json:"defectId"`
			Fingerprint string `json:"fingerprint"`
			Status      string `json:"status"`
			BeadID      string `json:"beadId"`
			Correlated  bool   `json:"correlated"`
		} `json:"defects"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable(defectSubcommand+" "+c.verb, c.stderr)
	}
	h := c.header()
	h.HubRepo = reply.HubRepoID
	doc := defectIngestDoc{defectHeader: h, Source: reply.Source, Received: reply.Received, Recorded: reply.Recorded,
		Correlated: reply.Correlated, Wakes: reply.Wakes, Defects: make([]defectIngestItemDoc, 0, len(reply.Defects))}
	for _, d := range reply.Defects {
		doc.Defects = append(doc.Defects, defectIngestItemDoc(d))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ingested %d event(s) from %s into %s: %d defect(s) recorded, %d correlated with a soak, %d wake(s)",
		doc.Received, doc.Source, doc.HubRepo, doc.Recorded, doc.Correlated, doc.Wakes)
	for _, d := range doc.Defects {
		fmt.Fprintf(&b, "\n%s %s", d.DefectID, d.Status)
		if d.BeadID != "" {
			fmt.Fprintf(&b, " (bead %s)", d.BeadID)
		}
	}
	if c.hubRepo != "" && reply.HubRepoID != c.hubRepo {
		scrubbedPrintf(c.stderr, "%s: defect ingest: source %q feeds hub repository %q, not %q\n", config.Program, c.source, reply.HubRepoID, c.hubRepo)
		c.emit(doc, b.String())
		return exitHubRefused
	}
	return c.emit(doc, b.String())
}

func (c defectCommand) hubRetro() int {
	body, err := readJSONInput(c.file, defects.MaxRetroBytes)
	if err != nil {
		return refuseUsage(c.stderr, fmt.Sprintf("defect retro: %v", err), defectUsage)
	}
	act := serverAction{method: http.MethodPost, path: repoPath(c.hubRepo, "defects", c.defectID, "retro"), body: body}
	raw, code, ok := callHubAction(defectSubcommand+" "+c.verb, act, c.asJSON, c.stdout, c.stderr)
	if !ok {
		return code
	}
	var reply struct {
		RetroID       string   `json:"retroId"`
		DefectID      string   `json:"defectId"`
		SiblingsFound int      `json:"siblingsFound"`
		SiblingsFiled int      `json:"siblingsFiled"`
		SiblingBeads  []string `json:"siblingBeads"`
		Tier2Eligible bool     `json:"tier2Eligible"`
		Tier2Reason   string   `json:"tier2Reason"`
		Tier2BeadID   string   `json:"tier2BeadId"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable(defectSubcommand+" "+c.verb, c.stderr)
	}
	doc := defectRetroResultDoc{defectHeader: c.header(), RetroID: reply.RetroID, DefectID: reply.DefectID,
		SiblingsFound: reply.SiblingsFound, SiblingsFiled: reply.SiblingsFiled, SiblingBeads: reply.SiblingBeads,
		Tier2Eligible: reply.Tier2Eligible, Tier2Reason: reply.Tier2Reason, Tier2BeadID: reply.Tier2BeadID}
	if doc.SiblingBeads == nil {
		doc.SiblingBeads = []string{}
	}
	text := fmt.Sprintf("retro %s for %s: %d sibling(s) found, %d filed", doc.RetroID, doc.DefectID, doc.SiblingsFound, doc.SiblingsFiled)
	if doc.Tier2BeadID != "" {
		text += fmt.Sprintf("; tier-2 guardrail bead %s", doc.Tier2BeadID)
	} else if doc.Tier2Eligible {
		text += "; tier-2 eligible"
	}
	return c.emit(doc, text)
}

func (c defectCommand) hubResume() int {
	raw, code, ok := callHubAction(defectSubcommand+" "+c.verb, serverAction{method: http.MethodPost, path: repoPath(c.hubRepo, "defects", "resume")}, c.asJSON, c.stdout, c.stderr)
	if !ok {
		return code
	}
	var reply struct {
		Status hubBreakerView `json:"status"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable(defectSubcommand+" "+c.verb, c.stderr)
	}
	doc := defectResumeDoc{defectHeader: c.header(), Breaker: reply.Status.doc()}
	return c.emit(doc, fmt.Sprintf("resumed defects for %s: storm paused %t, halted %t", c.hubRepo, doc.Breaker.StormPaused, doc.Breaker.Halted))
}

// ---- local verbs ----

// openLocalDefects opens this repository's standalone defect store. A store
// that was never created reads as empty (nil store): reading never creates it.
func (c defectCommand) openLocalDefects(ctx context.Context) (hubstore.Store, string, error) {
	root, err := discoverRepo(c.opts.repo)
	if err != nil {
		return nil, "", err
	}
	layout, err := config.ResolveLayout(root)
	if err != nil {
		return nil, "", err
	}
	path := config.DefectsStorePath(layout)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, layout.RepoKey, nil
	} else if err != nil {
		return nil, "", err
	}
	store, err := hubstore.OpenDefectsSQLite(ctx, path)
	if err != nil {
		return nil, "", fmt.Errorf("opening the defect store: %w", err)
	}
	return store, layout.RepoKey, nil
}

func (c defectCommand) localList() int {
	ctx := context.Background()
	store, key, err := c.openLocalDefects(ctx)
	if err != nil {
		return admissionError(c.stderr, fmt.Errorf("defect list: %w", err))
	}
	h := c.header()
	h.HubRepo = key
	doc := defectListDoc{defectHeader: h, Defects: []defectDoc{}}
	if store != nil {
		defer func() { _ = store.Close() }()
		list, err := store.ListDefects(ctx, hubstore.DefectFilter{HubRepoID: key, Status: c.status, OriginEpic: c.originEpic, Limit: c.limit})
		if err != nil {
			return admissionError(c.stderr, fmt.Errorf("defect list: %w", err))
		}
		for _, d := range list {
			doc.Defects = append(doc.Defects, storeDefectDoc(d, false))
		}
	}
	return c.emit(doc, renderDefectList(doc))
}

func (c defectCommand) localShow() int {
	ctx := context.Background()
	store, key, err := c.openLocalDefects(ctx)
	if err != nil {
		return admissionError(c.stderr, fmt.Errorf("defect show: %w", err))
	}
	notFound := func() int {
		scrubbedPrintf(c.stderr, "%s: defect show: no such defect: %s\n", config.Program, c.defectID)
		return exitHubRefused
	}
	if store == nil {
		return notFound()
	}
	defer func() { _ = store.Close() }()
	d, err := store.GetDefect(ctx, c.defectID)
	if errors.Is(err, hubstore.ErrNotFound) || (err == nil && d.HubRepoID != key) {
		return notFound()
	}
	if err != nil {
		return admissionError(c.stderr, fmt.Errorf("defect show: %w", err))
	}
	events, err := store.ListDefectEvents(ctx, d.DefectID, defectLocalEventLimit)
	if err != nil {
		return admissionError(c.stderr, fmt.Errorf("defect show: %w", err))
	}
	retros, err := store.ListDefectRetros(ctx, key, "", defectLocalRetroScan)
	if err != nil {
		return admissionError(c.stderr, fmt.Errorf("defect show: %w", err))
	}
	h := c.header()
	h.HubRepo = key
	doc := defectShowDoc{defectHeader: h, Defect: storeDefectDoc(d, true), Events: []defectEventDoc{}, Retros: []defectRetroDoc{}}
	for _, e := range events {
		doc.Events = append(doc.Events, defectEventDoc{
			EventID: e.EventID, Source: e.Source, SourceKind: e.SourceKind, Fingerprint: e.Fingerprint, DeploySHA: e.DeploySHA,
			SoakID: e.SoakID, Severity: e.Severity, OccurredAt: rfc3339(e.OccurredAt), IngestedAt: rfc3339(e.IngestedAt),
		})
	}
	for _, r := range retros {
		if r.DefectID != d.DefectID {
			continue
		}
		doc.Retros = append(doc.Retros, defectRetroDoc{
			RetroID: r.RetroID, DefectID: r.DefectID, OriginEpic: r.OriginEpic, EscapeStage: r.EscapeStage,
			EscapeClass: r.EscapeClass, Summary: r.Summary, SiblingsFound: r.SiblingsFound, SiblingsFiled: r.SiblingsFiled,
			Tier2Eligible: r.Tier2Eligible, Tier2BeadID: r.Tier2BeadID, CreatedAt: rfc3339(r.CreatedAt),
		})
	}
	return c.emit(doc, renderDefectShow(doc))
}

func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func storeDefectDoc(d hubstore.Defect, withEvidence bool) defectDoc {
	doc := defectDoc{
		DefectID: d.DefectID, Fingerprint: d.Fingerprint, SourceKind: d.SourceKind, Service: d.Service,
		Severity: d.Severity, Status: d.Status, Title: d.Title, BeadID: d.BeadID, SoakID: d.SoakID,
		DeploySHA: d.DeploySHA, FixPRNumber: d.FixPRNumber, FixDeploySHA: d.FixDeploySHA, FixAttempts: d.FixAttempts,
		RecurrenceCount: d.RecurrenceCount, OccurrenceCount: d.OccurrenceCount,
		Origin:      defectOriginDoc{Epic: d.OriginEpic, Bead: d.OriginBead, Commit: d.OriginCommit, Confidence: d.OriginConfidence},
		EscapeClass: d.EscapeClass, FirstSeenAt: rfc3339(d.FirstSeenAt), LastSeenAt: rfc3339(d.LastSeenAt),
	}
	if d.ResolvedAt != nil {
		doc.ResolvedAt = rfc3339(*d.ResolvedAt)
	}
	if withEvidence {
		doc.Evidence = validEvidence(d.EvidenceJSON)
	}
	return doc
}

// ---- rendering ----

func renderDefectList(doc defectListDoc) string {
	var b strings.Builder
	where := doc.Target
	if doc.HubRepo != "" {
		where = doc.HubRepo
	}
	fmt.Fprintf(&b, "%d defect(s) in %s", len(doc.Defects), where)
	if br := doc.Breaker; br != nil {
		fmt.Fprintf(&b, " (storm paused %t, halted %t", br.StormPaused, br.Halted)
		if br.HaltReason != "" {
			fmt.Fprintf(&b, ": %s", br.HaltReason)
		}
		b.WriteString(")")
	}
	for _, d := range doc.Defects {
		fmt.Fprintf(&b, "\n%s [%s] %s: %s", d.DefectID, d.Severity, d.Status, d.Title)
		if d.BeadID != "" {
			fmt.Fprintf(&b, " (bead %s)", d.BeadID)
		}
	}
	return b.String()
}

func renderDefectShow(doc defectShowDoc) string {
	d := doc.Defect
	var b strings.Builder
	fmt.Fprintf(&b, "%s [%s] %s: %s", d.DefectID, d.Severity, d.Status, d.Title)
	fmt.Fprintf(&b, "\n  source: %s %s, fingerprint %s", d.SourceKind, d.Service, d.Fingerprint)
	fmt.Fprintf(&b, "\n  occurrences: %d (recurrences %d, fix attempts %d)", d.OccurrenceCount, d.RecurrenceCount, d.FixAttempts)
	if d.BeadID != "" {
		fmt.Fprintf(&b, "\n  bead: %s", d.BeadID)
	}
	if d.DeploySHA != "" {
		fmt.Fprintf(&b, "\n  deploy: %s (soak %s)", d.DeploySHA, d.SoakID)
	}
	if o := d.Origin; o.Epic != "" || o.Bead != "" || o.Commit != "" {
		fmt.Fprintf(&b, "\n  origin: epic %s bead %s commit %s (%s)", o.Epic, o.Bead, o.Commit, o.Confidence)
	}
	fmt.Fprintf(&b, "\n  seen: %s .. %s", d.FirstSeenAt, d.LastSeenAt)
	fmt.Fprintf(&b, "\n  %d event(s), %d retro(s)", len(doc.Events), len(doc.Retros))
	for _, r := range doc.Retros {
		fmt.Fprintf(&b, "\n  retro %s: %s (%s)", r.RetroID, r.Summary, r.EscapeStage)
	}
	return b.String()
}

// ---- shared hub plumbing ----

// callHubAction sends act through the supervisor action client. On a refusal
// or failure it has reported it (the hub's error document goes to stdout with
// --json) and returns the exit code with ok false.
func callHubAction(label string, act serverAction, asJSON bool, stdout, stderr io.Writer) (raw []byte, code int, ok bool) {
	fail := func(format string, args ...any) (_ []byte, _ int, _ bool) {
		scrubbedPrintf(stderr, "%s: %s: %s\n", config.Program, label, fmt.Sprintf(format, args...))
		return nil, exitHubRefused, false
	}
	hub, err := newSupervisorActionClient(stderr)
	if err != nil {
		return fail("%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorActionTimeout)
	defer cancel()
	raw, err = hub.call(ctx, act)
	var refused *hubActionError
	if errors.As(err, &refused) {
		if asJSON {
			printCompactJSON(stdout, refused.body)
		}
		return fail("%v", err)
	}
	if err != nil {
		return fail("%v", err)
	}
	return raw, exitOK, true
}

// hubUnreadable reports a hub reply that is not the document it promised.
func hubUnreadable(label string, stderr io.Writer) int {
	scrubbedPrintf(stderr, "%s: %s: the hub replied with an unreadable document\n", config.Program, label)
	return exitHubRefused
}

// readJSONInput reads one JSON document of at most limit bytes from path ("-"
// is stdin). Reading is bounded, so an unbounded stream cannot exhaust memory.
func readJSONInput(path string, limit int) (json.RawMessage, error) {
	var r io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("input is over %d bytes", limit)
	}
	if !json.Valid(data) {
		return nil, errors.New("input is not valid JSON")
	}
	return json.RawMessage(data), nil
}

func defectUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, "usage: "+config.Program+` [options] defect list   (--hub-repo R | --local) [--status S] [--origin-epic E] [--limit N] [--json]
       `+config.Program+` [options] defect show   (--hub-repo R | --local) [--json] DEFECT_ID
       `+config.Program+` [options] defect ingest --source S [--hub-repo R] [--file PATH|-] [--json]
       `+config.Program+` [options] defect retro  --hub-repo R [--file PATH|-] [--json] DEFECT_ID
       `+config.Program+` [options] defect resume --hub-repo R [--json]

Inspect and act on escaped defects (JSON schema `+defectSchema+`). Every verb but a --local
list or show is a client of the hub's defect API ([server] address and admin token).

  list    list a repository's defects and, on a hub, its circuit-breaker state
  show    one defect with its recent events and escape retros
  ingest  post one vendor webhook payload (JSON, from --file or stdin) as --source
  retro   file a lotan.defect.retro/v1 escape retro (JSON, from --file or stdin)
  resume  clear a hub repository's storm pause and failed-rollback halt (human only)

options:
  --hub-repo R    hub repository id
  --local         read this repository's standalone defect store (list and show)
  --status S      list only defects in status S
  --origin-epic E list only defects that escaped from epic E
  --limit N       most defects to list (1..500, default 100)
  --source S      defect webhook source to ingest as
  --file PATH     JSON document to send (- reads stdin; default -)
  --json          print the JSON document

Exit status: 0 done, 1 the hub refused or could not serve the request, 2 a usage error.
`)
}
