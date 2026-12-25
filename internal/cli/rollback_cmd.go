// The `rollback` subcommand: inspect and drive the two rollbacks Lotan keeps,
// the host's pre-upgrade snapshot (internal/update: snapshots, the bad-version
// hold.json) with --host, and a hub repository's deploy soaks and
// rollback_command with --hub-repo.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/update"
)

const (
	rollbackSubcommand = "rollback"
	// rollbackSchema identifies every `rollback` JSON document.
	rollbackSchema = "lotan.rollback/v1"

	rollbackVerbStatus    = "status"
	rollbackVerbList      = "list"
	rollbackVerbApply     = "apply"
	rollbackVerbClearHold = "clear-hold"

	rollbackTargetHost = "host"
	rollbackTargetHub  = "hub"

	// rollbackSoakScan is how many recent soaks an adapter lookup reads: the
	// hub's maximum, because the adapter filter is applied client-side.
	rollbackSoakScan = defectMaxLimit
	// soakRolledBack is a hub soak status that needs no further rollback.
	soakRolledBack = "rolled_back"
)

// rollbackHost is the test seam over the host snapshot restore, which replaces
// the running binary.
var rollbackHost = update.Rollback

// rollbackVerbFlags is, per verb, the verb-specific flags it accepts.
var rollbackVerbFlags = map[string][]string{
	rollbackVerbStatus:    {"adapter"},
	rollbackVerbList:      {"adapter", "limit"},
	rollbackVerbApply:     {"adapter", "snapshot", "soak-id", "previous-sha", "reason"},
	rollbackVerbClearHold: {"reason"},
}

var rollbackAllVerbFlags = []string{"adapter", "limit", "snapshot", "soak-id", "previous-sha", "reason"}

// rollbackHostOnlyFlags and rollbackHubOnlyFlags are the flags one target
// refuses.
var (
	rollbackHostOnlyFlags = []string{"snapshot"}
	rollbackHubOnlyFlags  = []string{"adapter", "soak-id", "previous-sha"}
)

type rollbackHeader struct {
	Schema  string `json:"schema"`
	Command string `json:"command"`
	// Target is "host" (this machine's snapshots and hold) or "hub".
	Target  string `json:"target"`
	HubRepo string `json:"hub_repo,omitempty"`
	Adapter string `json:"adapter,omitempty"`
}

type rollbackSnapshotDoc struct {
	SnapshotID string `json:"snapshot_id"`
	Version    string `json:"version"`
	CreatedAt  string `json:"created_at"`
	ExePath    string `json:"exe_path"`
	ServerPath string `json:"server_path,omitempty"`
}

type rollbackHoldDoc struct {
	BlockedVersion  string `json:"blocked_version"`
	RestoredVersion string `json:"restored_version,omitempty"`
	SnapshotID      string `json:"snapshot_id,omitempty"`
	Reason          string `json:"reason,omitempty"`
	FailedRollback  bool   `json:"failed_rollback"`
	DefectBead      string `json:"defect_bead,omitempty"`
	SetAt           string `json:"set_at"`
}

type rollbackSoakDoc struct {
	SoakID         string `json:"soak_id"`
	Adapter        string `json:"adapter"`
	DeployBeadID   string `json:"deploy_bead_id"`
	DeploySHA      string `json:"deploy_sha"`
	PreviousSHA    string `json:"previous_sha"`
	Status         string `json:"status"`
	ErrorCount     int    `json:"error_count"`
	ErrorThreshold int    `json:"error_threshold"`
	StartedAt      string `json:"started_at"`
	SoakEndsAt     string `json:"soak_ends_at"`
	CompletedAt    string `json:"completed_at,omitempty"`
	RollbackReason string `json:"rollback_reason"`
}

type hubSoakView struct {
	SoakID         string `json:"soakId"`
	Adapter        string `json:"adapter"`
	DeployBeadID   string `json:"deployBeadId"`
	DeploySHA      string `json:"deploySha"`
	PreviousSHA    string `json:"previousSha"`
	Status         string `json:"status"`
	ErrorCount     int    `json:"errorCount"`
	ErrorThreshold int    `json:"errorThreshold"`
	StartedAt      string `json:"startedAt"`
	SoakEndsAt     string `json:"soakEndsAt"`
	CompletedAt    string `json:"completedAt"`
	RollbackReason string `json:"rollbackReason"`
}

func (s hubSoakView) doc() rollbackSoakDoc { return rollbackSoakDoc(s) }

type rollbackHostStatusDoc struct {
	rollbackHeader
	Held           bool                 `json:"held"`
	Hold           *rollbackHoldDoc     `json:"hold,omitempty"`
	LatestSnapshot *rollbackSnapshotDoc `json:"latest_snapshot,omitempty"`
	Snapshots      int                  `json:"snapshots"`
}

type rollbackHubStatusDoc struct {
	rollbackHeader
	DeployHold  bool             `json:"deploy_hold"`
	ReleaseHold bool             `json:"release_hold"`
	HoldReason  string           `json:"hold_reason,omitempty"`
	LatestSoak  *rollbackSoakDoc `json:"latest_soak,omitempty"`
	Soaks       int              `json:"soaks"`
}

type rollbackHostListDoc struct {
	rollbackHeader
	Snapshots []rollbackSnapshotDoc `json:"snapshots"`
}

type rollbackHubListDoc struct {
	rollbackHeader
	Soaks []rollbackSoakDoc `json:"soaks"`
}

type rollbackHostApplyDoc struct {
	rollbackHeader
	update.RollbackResult
	// ServiceWarnings are the warnings of the best-effort refresh of the installed OS services.
	ServiceWarnings []string `json:"service_warnings,omitempty"`
}

type rollbackHubApplyDoc struct {
	rollbackHeader
	Soak           rollbackSoakDoc `json:"soak"`
	RolledBack     bool            `json:"rolled_back"`
	RollbackExit   int             `json:"rollback_exit_code"`
	VerifyExitCode *int            `json:"verify_exit_code,omitempty"`
}

type rollbackClearHoldDoc struct {
	rollbackHeader
	Cleared bool `json:"cleared"`
	// Hold is the host hold that was cleared.
	Hold *rollbackHoldDoc `json:"hold,omitempty"`
	// DeployHold and ReleaseHold are a hub repository's holds after the clear.
	DeployHold  *bool `json:"deploy_hold,omitempty"`
	ReleaseHold *bool `json:"release_hold,omitempty"`
}

func runRollbackSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var (
		asJSON      = opts.json
		host        bool
		hubRepo     string
		adapter     string
		snapshot    string
		soakID      string
		previousSHA string
		reason      string
		limit       = defectDefaultLimit
	)
	fs := newSubcommandFlags(rollbackSubcommand)
	fs.BoolVar(&asJSON, "json", opts.json, "print the "+rollbackSchema+" JSON document")
	fs.BoolVar(&host, "host", false, "act on this machine's rollback snapshots and hold")
	fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id")
	fs.StringVar(&adapter, "adapter", "", "deploy adapter the rollback concerns")
	fs.StringVar(&snapshot, "snapshot", "", "host snapshot id to restore (default: the newest)")
	fs.StringVar(&soakID, "soak-id", "", "deploy soak to roll back (default: the newest not rolled back)")
	fs.StringVar(&previousSHA, "previous-sha", "", "commit to roll back to when the soak recorded none")
	fs.StringVar(&reason, "reason", "", "why")
	fs.IntVar(&limit, "limit", defectDefaultLimit, "most entries to list")
	if code, ok := parseSubcommand(fs, argv, rollbackUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() != 1 {
		return refuseUsage(stderr, "rollback takes one verb (status, list, apply or clear-hold)", rollbackUsage)
	}
	verb := fs.Arg(0)
	allowed, known := rollbackVerbFlags[verb]
	if !known {
		return refuseUsage(stderr, fmt.Sprintf("unknown rollback verb %q (want status, list, apply or clear-hold)", verb), rollbackUsage)
	}
	for _, name := range rollbackAllVerbFlags {
		if fs.Changed(name) && !slices.Contains(allowed, name) {
			return refuseUsage(stderr, fmt.Sprintf("--%s does not apply to `rollback %s`", name, verb), rollbackUsage)
		}
	}
	if host && fs.Changed("hub-repo") {
		return refuseUsage(stderr, fmt.Sprintf("`rollback %s` needs exactly one of --host or --hub-repo R", verb), rollbackUsage)
	}
	if host == (strings.TrimSpace(hubRepo) != "") {
		return refuseUsage(stderr, fmt.Sprintf("`rollback %s` needs exactly one of --host or --hub-repo R", verb), rollbackUsage)
	}
	if host && verb == rollbackVerbClearHold && fs.Changed("reason") {
		return refuseUsage(stderr, "--reason does not apply with --host", rollbackUsage)
	}
	refused := rollbackHubOnlyFlags
	if !host {
		refused = rollbackHostOnlyFlags
	}
	for _, name := range refused {
		if fs.Changed(name) {
			target := "--hub-repo"
			if host {
				target = "--host"
			}
			return refuseUsage(stderr, fmt.Sprintf("--%s does not apply with %s", name, target), rollbackUsage)
		}
	}
	if adapter != "" && soakID != "" {
		return refuseUsage(stderr, "--adapter and --soak-id are mutually exclusive", rollbackUsage)
	}
	if limit < 1 || limit > defectMaxLimit {
		return refuseUsage(stderr, fmt.Sprintf("--limit must be an integer in 1..%d", defectMaxLimit), rollbackUsage)
	}
	c := rollbackCommand{
		verb: verb, host: host, hubRepo: hubRepo, adapter: adapter, snapshot: snapshot, soakID: soakID,
		previousSHA: previousSHA, reason: reason, limit: limit, asJSON: asJSON, stdout: stdout, stderr: stderr,
	}
	if host {
		return c.runHost()
	}
	return c.runHub()
}

type rollbackCommand struct {
	verb, hubRepo, adapter, snapshot, soakID, previousSHA, reason string
	host, asJSON                                                  bool
	limit                                                         int
	stdout, stderr                                                io.Writer
}

func (c rollbackCommand) header() rollbackHeader {
	h := rollbackHeader{Schema: rollbackSchema, Command: c.verb, Target: rollbackTargetHub, HubRepo: c.hubRepo, Adapter: c.adapter}
	if c.host {
		h.Target = rollbackTargetHost
	}
	return h
}

func (c rollbackCommand) emit(doc any, text string) int {
	emitTo(c.stdout, c.stderr, doc, term.ScrubTerminalText(text), c.asJSON)
	return exitOK
}

func (c rollbackCommand) label() string { return rollbackSubcommand + " " + c.verb }

func (c rollbackCommand) fail(err error) int {
	return admissionError(c.stderr, fmt.Errorf("%s: %w", c.label(), err))
}

// ---- host ----

func snapshotDocOf(m update.SnapshotManifest) rollbackSnapshotDoc {
	return rollbackSnapshotDoc{SnapshotID: m.SnapshotID, Version: m.Version, CreatedAt: m.CreatedAt, ExePath: m.ExePath, ServerPath: m.ServerPath}
}

func holdDocOf(h update.RollbackHold) *rollbackHoldDoc {
	return &rollbackHoldDoc{
		BlockedVersion: h.BlockedVersion, RestoredVersion: h.RestoredVersion, SnapshotID: h.SnapshotID, Reason: h.Reason,
		FailedRollback: h.FailedRollback, DefectBead: h.DefectBead, SetAt: h.SetAt,
	}
}

func renderHold(h *rollbackHoldDoc) string {
	line := fmt.Sprintf("hold: version %s is blocked", h.BlockedVersion)
	if h.FailedRollback {
		line = fmt.Sprintf("hold: the last rollback FAILED (blocked %s); every update is refused", h.BlockedVersion)
	}
	if h.RestoredVersion != "" {
		line += fmt.Sprintf(", restored %s", h.RestoredVersion)
	}
	if h.Reason != "" {
		line += ": " + h.Reason
	}
	return line
}

func (c rollbackCommand) runHost() int {
	switch c.verb {
	case rollbackVerbStatus:
		return c.hostStatus()
	case rollbackVerbList:
		return c.hostList()
	case rollbackVerbApply:
		return c.hostApply()
	default:
		return c.hostClearHold()
	}
}

func (c rollbackCommand) hostStatus() int {
	hold, held, err := update.ReadHold()
	if err != nil {
		return c.fail(err)
	}
	snaps, err := update.ListSnapshots()
	if err != nil {
		return c.fail(err)
	}
	doc := rollbackHostStatusDoc{rollbackHeader: c.header(), Held: held, Snapshots: len(snaps)}
	var text []string
	if held {
		doc.Hold = holdDocOf(hold)
		text = append(text, renderHold(doc.Hold))
	} else {
		text = append(text, "hold: none")
	}
	if len(snaps) > 0 {
		s := snapshotDocOf(snaps[0])
		doc.LatestSnapshot = &s
		text = append(text, fmt.Sprintf("latest snapshot: %s (version %s)", s.SnapshotID, s.Version))
	}
	text = append(text, fmt.Sprintf("%d snapshot(s)", len(snaps)))
	return c.emit(doc, strings.Join(text, "\n"))
}

func (c rollbackCommand) hostList() int {
	snaps, err := update.ListSnapshots()
	if err != nil {
		return c.fail(err)
	}
	doc := rollbackHostListDoc{rollbackHeader: c.header(), Snapshots: []rollbackSnapshotDoc{}}
	lines := []string{fmt.Sprintf("%d snapshot(s)", len(snaps))}
	if len(snaps) > c.limit {
		lines[0] = fmt.Sprintf("showing %d of %d snapshot(s)", c.limit, len(snaps))
	}
	for i, m := range snaps {
		if i >= c.limit {
			break
		}
		s := snapshotDocOf(m)
		doc.Snapshots = append(doc.Snapshots, s)
		lines = append(lines, fmt.Sprintf("%s version %s created %s", s.SnapshotID, s.Version, s.CreatedAt))
	}
	return c.emit(doc, strings.Join(lines, "\n"))
}

// hostApply restores a pre-upgrade snapshot. The running version is the one
// the operator is rolling back from, so it is the version the hold pins.
func (c rollbackCommand) hostApply() int {
	req := update.RollbackRequest{SnapshotID: c.snapshot, Reason: c.reason}
	if v, err := update.ParseVersion(version); err == nil {
		req.BlockedVersion = v.String()
	}
	res, err := rollbackHost(context.Background(), req)
	doc := rollbackHostApplyDoc{rollbackHeader: c.header(), RollbackResult: res}
	if err != nil {
		if doc.Error == "" {
			doc.Error = err.Error()
		}
		if c.asJSON {
			c.emit(doc, "")
		}
		return c.reportFailure(err)
	}
	text := fmt.Sprintf("restored %s from snapshot %s at %s", res.RestoredVersion, res.SnapshotID, res.Exe)
	if res.BlockedVersion != "" && res.HoldWritten {
		text += fmt.Sprintf("\nhold: %s is blocked until `%s rollback clear-hold --host`", res.BlockedVersion, config.Program)
	}
	// The restore is done and kept whatever happens here: the restored binary's units are
	// re-rendered from this process, which has the session environment the child lacked.
	if res.Exe != "" {
		doc.ServiceWarnings = refreshServicesAfterUpdate(res.Exe)
		for _, w := range doc.ServiceWarnings {
			text += "\nwarning: " + w
		}
	}
	return c.emit(doc, text)
}

// reportFailure prints a failed rollback's error and returns the exit status
// of an operation that did not complete.
func (c rollbackCommand) reportFailure(err error) int {
	scrubbedPrintf(c.stderr, "%s: %s: %v\n", config.Program, c.label(), err)
	return exitHubRefused
}

func (c rollbackCommand) hostClearHold() int {
	hold, held, err := update.ReadHold()
	if err != nil {
		return c.fail(err)
	}
	cleared, err := update.ClearHold()
	if err != nil {
		return c.fail(err)
	}
	doc := rollbackClearHoldDoc{rollbackHeader: c.header(), Cleared: cleared}
	if held {
		doc.Hold = holdDocOf(hold)
	}
	text := "no rollback hold was set"
	if cleared {
		text = "cleared the rollback hold on " + hold.BlockedVersion
	}
	return c.emit(doc, text)
}

// ---- hub ----

func (c rollbackCommand) hubCall(act serverAction) ([]byte, int, bool) {
	return callHubAction(c.label(), act, c.asJSON, c.stdout, c.stderr)
}

func (c rollbackCommand) runHub() int {
	switch c.verb {
	case rollbackVerbStatus:
		return c.hubStatus()
	case rollbackVerbList:
		return c.hubList()
	case rollbackVerbApply:
		return c.hubApply()
	default:
		return c.hubClearHold()
	}
}

// hubSoaks reads the repository's recent soaks (newest first), narrowed to
// the adapter when one is named, at most limit of them. The hub cannot filter
// by adapter, so a named adapter reads the hub's maximum page and the limit
// is applied after the filter.
func (c rollbackCommand) hubSoaks(limit int) ([]rollbackSoakDoc, int, bool) {
	fetch := limit
	if c.adapter != "" {
		fetch = max(limit, defectMaxLimit)
	}
	raw, code, ok := c.hubCall(serverAction{method: http.MethodGet, path: fmt.Sprintf("%s?limit=%d", repoPath(c.hubRepo, "soaks"), fetch)})
	if !ok {
		return nil, code, false
	}
	var reply struct {
		Soaks []hubSoakView `json:"soaks"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, hubUnreadable(c.label(), c.stderr), false
	}
	out := []rollbackSoakDoc{}
	for _, s := range reply.Soaks {
		if len(out) >= limit {
			break
		}
		if c.adapter == "" || s.Adapter == c.adapter {
			out = append(out, s.doc())
		}
	}
	return out, exitOK, true
}

func renderSoak(s rollbackSoakDoc) string {
	line := fmt.Sprintf("%s adapter %s deploy %s: %s", s.SoakID, s.Adapter, s.DeploySHA, s.Status)
	if s.RollbackReason != "" {
		line += " (" + s.RollbackReason + ")"
	}
	return line
}

func (c rollbackCommand) hubStatus() int {
	soaks, code, ok := c.hubSoaks(rollbackSoakScan)
	if !ok {
		return code
	}
	raw, code, ok := c.hubCall(serverAction{method: http.MethodGet, path: repoPath(c.hubRepo, "release-train")})
	if !ok {
		return code
	}
	var train struct {
		DeployHold  bool   `json:"deployHold"`
		ReleaseHold bool   `json:"releaseHold"`
		HoldReason  string `json:"holdReason"`
	}
	if err := json.Unmarshal(raw, &train); err != nil {
		return hubUnreadable(c.label(), c.stderr)
	}
	doc := rollbackHubStatusDoc{rollbackHeader: c.header(), DeployHold: train.DeployHold, ReleaseHold: train.ReleaseHold,
		HoldReason: train.HoldReason, Soaks: len(soaks)}
	text := fmt.Sprintf("%s: deploy hold %t, release hold %t", c.hubRepo, train.DeployHold, train.ReleaseHold)
	if train.HoldReason != "" {
		text += " (" + train.HoldReason + ")"
	}
	if len(soaks) > 0 {
		doc.LatestSoak = &soaks[0]
		text += "\nlatest soak: " + renderSoak(soaks[0])
	}
	return c.emit(doc, text)
}

func (c rollbackCommand) hubList() int {
	soaks, code, ok := c.hubSoaks(c.limit)
	if !ok {
		return code
	}
	lines := []string{fmt.Sprintf("%d soak(s) in %s", len(soaks), c.hubRepo)}
	for _, s := range soaks {
		lines = append(lines, renderSoak(s))
	}
	return c.emit(rollbackHubListDoc{rollbackHeader: c.header(), Soaks: soaks}, strings.Join(lines, "\n"))
}

// hubApply rolls a repository's runtime back to a soak's previous commit with
// the trusted adapter's rollback_command (POST /rollback). With --adapter it
// picks that adapter's newest soak that is not already rolled back.
func (c rollbackCommand) hubApply() int {
	soakID := c.soakID
	if c.adapter != "" {
		soaks, code, ok := c.hubSoaks(rollbackSoakScan)
		if !ok {
			return code
		}
		i := slices.IndexFunc(soaks, func(s rollbackSoakDoc) bool { return s.Status != soakRolledBack })
		if i < 0 {
			scrubbedPrintf(c.stderr, "%s: %s: no deploy soak of adapter %q to roll back\n", config.Program, c.label(), c.adapter)
			return exitHubRefused
		}
		soakID = soaks[i].SoakID
	}
	body := map[string]string{}
	for k, v := range map[string]string{"soakId": soakID, "previousSha": c.previousSHA, "reason": c.reason} {
		if v != "" {
			body[k] = v
		}
	}
	raw, code, ok := c.hubCall(serverAction{method: http.MethodPost, path: repoPath(c.hubRepo, "rollback"), body: body})
	if !ok {
		return code
	}
	var reply struct {
		Soak     hubSoakView `json:"soak"`
		Rollback struct {
			ExitCode int `json:"exitCode"`
		} `json:"rollback"`
		Verify *struct {
			ExitCode int `json:"exitCode"`
		} `json:"verify"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable(c.label(), c.stderr)
	}
	doc := rollbackHubApplyDoc{rollbackHeader: c.header(), Soak: reply.Soak.doc(),
		RolledBack: reply.Soak.Status == soakRolledBack, RollbackExit: reply.Rollback.ExitCode}
	if reply.Verify != nil {
		doc.VerifyExitCode = &reply.Verify.ExitCode
	}
	return c.emit(doc, "rolled back: "+renderSoak(doc.Soak))
}

// hubClearHold lifts a repository's deploy and release holds, which a rollback
// sets; it is the release-train holds route (human only).
func (c rollbackCommand) hubClearHold() int {
	body := map[string]any{"deployHold": false, "releaseHold": false}
	if c.reason != "" {
		body["reason"] = c.reason
	}
	raw, code, ok := c.hubCall(serverAction{method: http.MethodPost, path: repoPath(c.hubRepo, "release-train", "holds"), body: body})
	if !ok {
		return code
	}
	var reply struct {
		DeployHold  bool `json:"deployHold"`
		ReleaseHold bool `json:"releaseHold"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return hubUnreadable(c.label(), c.stderr)
	}
	doc := rollbackClearHoldDoc{rollbackHeader: c.header(), Cleared: !reply.DeployHold && !reply.ReleaseHold,
		DeployHold: &reply.DeployHold, ReleaseHold: &reply.ReleaseHold}
	return c.emit(doc, fmt.Sprintf("%s: deploy hold %t, release hold %t", c.hubRepo, reply.DeployHold, reply.ReleaseHold))
}

func rollbackUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, "usage: "+config.Program+` [options] rollback status     (--host | --hub-repo R [--adapter A]) [--json]
       `+config.Program+` [options] rollback list       (--host | --hub-repo R [--adapter A]) [--limit N] [--json]
       `+config.Program+` [options] rollback apply      --host [--snapshot ID] [--reason TEXT] [--json]
       `+config.Program+` [options] rollback apply      --hub-repo R [--adapter A | --soak-id ID] [--previous-sha SHA] [--reason TEXT] [--json]
       `+config.Program+` [options] rollback clear-hold (--host | --hub-repo R [--reason TEXT]) [--json]

Inspect and drive rollbacks (JSON schema `+rollbackSchema+`).

  --host      this machine: the pre-upgrade snapshots 'update' captures and the
              bad-version hold.json a rollback writes
  --hub-repo  a hub repository: its deploy soaks and the trusted adapter's
              rollback_command (the hub's rollback API; main is never reverted)

  status      the hold and latest snapshot (--host), or the holds and latest soak (--hub-repo)
  list        the snapshots (--host) or soaks (--hub-repo), newest first
  apply       restore a host snapshot (and hold the bad version), or roll a hub
              repository back to a soak's previous commit
  clear-hold  remove the host hold.json, or lift a hub repository's deploy and release holds

Exit status: 0 done, 1 the rollback did not complete or the hub refused it, 2 a usage or I/O error.
`)
}
