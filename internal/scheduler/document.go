package scheduler

// TickReportDocument is THE --json shape of a tick report: its struct
// declaration order IS the key order, and encoding/json renders it as such.
// It is also what the conductor nests under "report" in a domain's
// reports.jsonl stream, so the stream and --json carry one shape. The key set
// and order are pinned by document_test.go.
//
// Nested Go maps keep encoding/json's sorted keys.
type TickReportDocument struct {
	HomeTab                string              `json:"home_tab"`
	SlavesTab              string              `json:"slaves_tab"`
	Domain                 string              `json:"domain"`
	Owns                   string              `json:"owns"`
	BillingMode            string              `json:"billing_mode"`
	Foreign                int                 `json:"foreign"`
	Unattributed           int                 `json:"unattributed"`
	ForeignPanes           []map[string]any    `json:"foreign_panes"`
	ForeignRuns            []map[string]any    `json:"foreign_runs"`
	UnattributedRuns       []map[string]any    `json:"unattributed_runs"`
	MaxPanes               int                 `json:"max_panes"`
	Active                 int                 `json:"active"`
	FreeSlots              int                 `json:"free_slots"`
	ReadyCandidates        int                 `json:"ready_candidates"`
	Actions                []map[string]any    `json:"actions"`
	Questions              []map[string]string `json:"questions"`
	Blocked                []map[string]any    `json:"blocked"`
	Exhausted              []map[string]any    `json:"exhausted"`
	HumanGated             []map[string]any    `json:"human_gated"`
	Stalled                []map[string]any    `json:"stalled"`
	StuckHandoffs          []map[string]any    `json:"stuck_handoffs"`
	Runs                   []map[string]any    `json:"runs"`
	Focuses                []map[string]any    `json:"focuses"`
	Pauses                 []map[string]any    `json:"pauses"`
	Rejections             []map[string]string `json:"rejections"`
	OpenPullRequests       []map[string]any    `json:"open_pull_requests"`
	PromptsSupervisor      string              `json:"prompts_supervisor"`
	PromptsSupervisorSkill string              `json:"prompts_supervisor_skill"`
	Errors                 []string            `json:"errors"`
	NeedsInput             bool                `json:"needs_input"`
	IsBlocked              bool                `json:"is_blocked"`
	IsExhausted            bool                `json:"is_exhausted"`
	IsStalled              bool                `json:"is_stalled"`
}

// Document renders the report as its typed --json document. Every list is
// coalesced to non-nil (see nonNil), so a bare TickReport prints [] rather
// than null; no drain prints [].
func (r *TickReport) Document() TickReportDocument {
	return TickReportDocument{
		HomeTab:                r.HomeTab,
		SlavesTab:              r.SlavesTab,
		Domain:                 r.Domain,
		Owns:                   r.Owns,
		BillingMode:            r.BillingMode,
		Foreign:                r.Foreign,
		Unattributed:           r.Unattributed,
		ForeignPanes:           nonNil(r.ForeignPanes),
		ForeignRuns:            nonNil(r.ForeignRuns),
		UnattributedRuns:       nonNil(r.UnattributedRuns),
		MaxPanes:               r.MaxPanes,
		Active:                 r.Active,
		FreeSlots:              r.FreeSlots,
		ReadyCandidates:        r.ReadyCandidates,
		Actions:                actionDicts(r.Actions),
		Questions:              nonNil(r.Questions),
		Blocked:                nonNil(r.Blocked),
		Exhausted:              nonNil(r.Exhausted),
		HumanGated:             nonNil(humanGatedDicts(r.HumanGated)),
		Stalled:                nonNil(r.Stalled),
		StuckHandoffs:          nonNil(r.StuckHandoffs),
		Runs:                   nonNil(r.Runs),
		Focuses:                nonNil(r.Focuses),
		Pauses:                 nonNil(r.Pauses),
		Rejections:             nonNil(r.Rejections),
		OpenPullRequests:       nonNil(r.OpenPullRequests),
		PromptsSupervisor:      r.PromptsSupervisor,
		PromptsSupervisorSkill: r.PromptsSupervisorSkill,
		Errors:                 nonNil(r.Errors),
		NeedsInput:             len(r.Questions) > 0,
		IsBlocked:              len(r.Blocked) > 0,
		IsExhausted:            len(r.Exhausted) > 0,
		IsStalled:              len(r.Stalled) > 0,
	}
}

// humanGatedDicts maps the report's human-gated parks to their JSON entries.
func humanGatedDicts(parks []HumanGatedPark) []map[string]any {
	out := make([]map[string]any, 0, len(parks))
	for _, p := range parks {
		out = append(out, HumanGatedSummary(p))
	}
	return out
}
