package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/term"
)

// hubDrainTimeout bounds one drain API call.
const hubDrainTimeout = 30 * time.Second

// registerHubTokenFile adds --hub-token-file to a drain verb's flags.
func registerHubTokenFile(fs *pflag.FlagSet, path *string) {
	fs.StringVar(path, "hub-token-file", "",
		"worker mode: file holding lotan-server's admin token (default $"+hubAdminTokenEnv+", else [server] admin_token_file, else [server] token_file)")
}

// hubDrains is `lotan drain` in a hub-worker repository ([server] mode =
// "worker"): the drain list is lotan-server's, shared by every worker of the
// repository, and each verb is one call to its /api/v1/repos/{repoId}/drains
// API.
type hubDrains struct {
	base   string
	repoID string
	token  string
	actor  string
	client *http.Client
	asJSON bool
	stdout io.Writer
	stderr io.Writer
}

// hubDrainsFor is the hub drain proxy when cfg's repository runs in worker
// mode. handled is false for a standalone repository, whose drain list stays
// local; when handled and the proxy is nil, code is final.
func hubDrainsFor(cfg config.Config, opts options, tokenFlag string, stdout, stderr io.Writer) (h *hubDrains, code int, handled bool) {
	server := serverFor(cfg)
	if server.Mode != config.ServerModeWorker {
		return nil, exitOK, false
	}
	repoID, err := hubRepoIDFor(cfg)
	if err != nil {
		return nil, admissionError(stderr, err), true
	}
	token, err := readHubToken(hubAdminTokenFile(server, tokenFlag))
	if err != nil {
		return nil, admissionError(stderr, fmt.Errorf("hub token: %w", err)), true
	}
	return &hubDrains{
		base: "http://" + server.Address, repoID: repoID, token: token,
		actor:  supervisorDeclaredActor(stderr, isSupervisorRuntime(), ""),
		client: &http.Client{Timeout: hubDrainTimeout}, asJSON: opts.json, stdout: stdout, stderr: stderr,
	}, exitOK, true
}

// hubRepoIDFor is the canonical hub_repo_id of cfg's repository: the one the
// hub last resolved for this loop, else the one it would compute — the
// lowercased owner/repo of the git remote, else the tracker's
// host:port/database.
func hubRepoIDFor(cfg config.Config) (string, error) {
	if id, err := hubclient.LoadHubRepoID(cfg.StateDir); err != nil {
		return "", err
	} else if id != "" {
		return id, nil
	}
	if id := hubdispatch.CanonicalRepoID(hubclient.RepoName(context.Background(), cfg.RepoRoot), "", 0, ""); id != "" {
		return id, nil
	}
	identity, err := config.ReadTrackerIdentity(cfg.RepoRoot)
	if err != nil {
		return "", err
	}
	if identity.Shape == config.TrackerShapeServer {
		if id := hubdispatch.CanonicalRepoID("", identity.ServerHost, identity.ServerPort, identity.ServerDatabase); id != "" {
			return id, nil
		}
	}
	return "", errors.New("cannot name this repository to lotan-server: it has no git remote and no server-shape tracker")
}

// drainsPath is the drains API path, with the escaped tail segments added.
func (h *hubDrains) drainsPath(tail ...string) string {
	p := "/api/v1/repos/" + url.PathEscape(h.repoID) + "/drains"
	for _, seg := range tail {
		p += "/" + url.PathEscape(seg)
	}
	return p
}

// call sends one request (body nil for none) and decodes a JSON response
// into out (nil to leave it to the caller), returning the 2xx status and the
// raw document. The error is already worded for an operator.
func (h *hubDrains) call(method, path string, body proto.Message, out proto.Message) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := protojson.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(context.Background(), hubDrainTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, h.base+path, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	if h.actor != "" {
		req.Header.Set(hubserver.HeaderLotanActor, h.actor)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("lotan-server at %s is unreachable: %w", strings.TrimPrefix(h.base, "http://"), err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return 0, nil, err
	}
	if resp.StatusCode/100 != 2 {
		return 0, nil, hubDrainError(resp.StatusCode, data)
	}
	if out != nil {
		if err := decodeHubDrainDoc(data, out); err != nil {
			return 0, nil, err
		}
	}
	return resp.StatusCode, data, nil
}

// decodeHubDrainDoc decodes a drain API response document into out.
func decodeHubDrainDoc(data []byte, out proto.Message) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, out); err != nil {
		return fmt.Errorf("lotan-server answered an unreadable drain document: %w", err)
	}
	return nil
}

// hubDrainError words a refused drain API call. A 403 is the common
// misconfiguration — a per-worker token cannot manage drains — and says how
// to pass the admin token.
func hubDrainError(status int, body []byte) error {
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &e)
	detail := strings.TrimSpace(e.Message)
	if detail == "" {
		detail = strings.TrimSpace(e.Error)
	}
	if status == http.StatusForbidden {
		return fmt.Errorf("lotan-server refused this token (HTTP 403): managing the hub's drains needs its admin token, "+
			"not this worker's own; pass the admin token file with --hub-token-file PATH, $%s or [server] admin_token_file", hubAdminTokenEnv)
	}
	if status == http.StatusUnauthorized {
		return fmt.Errorf("lotan-server refused the credentials (HTTP 401); pass its admin token file with --hub-token-file PATH or $%s", hubAdminTokenEnv)
	}
	if detail == "" {
		detail = http.StatusText(status)
	}
	return fmt.Errorf("lotan-server refused the drain request (HTTP %d): %s", status, detail)
}

func (h *hubDrains) fail(err error) int {
	scrubbedPrintf(h.stderr, "%s: drain: %v\n", config.Program, err)
	return exitError
}

// emitJSON writes a proto message as the --json document.
func (h *hubDrains) emitJSON(m proto.Message) {
	data, err := (protojson.MarshalOptions{Multiline: true, EmitUnpopulated: true}).Marshal(m)
	if err != nil {
		_, _ = fmt.Fprintf(h.stderr, "could not render JSON output: %v\n", err)
		return
	}
	_, _ = fmt.Fprintf(h.stdout, "%s\n", data)
}

// deployAuthPath is the repository's deploy-auth API path.
func (h *hubDrains) deployAuthPath() string {
	return "/api/v1/repos/" + url.PathEscape(h.repoID) + "/deploy-auth"
}

// deployAuth is one call to the deploy-auth API (GET, PUT with a
// HubDeployAuthGrantRequest or DELETE with a HubDeployAuthRevokeRequest); the
// hub answers the repository's evaluated status for each.
func (h *hubDrains) deployAuth(method string, body proto.Message) (*hubpb.HubDeployAuthStatus, error) {
	var status hubpb.HubDeployAuthStatus
	if _, _, err := h.call(method, h.deployAuthPath(), body, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// hubDeployAuthLine is the `drain status` summary line of the hub's deploy
// authorization, "" unless a grant is active or the repository is deploy-held.
func hubDeployAuthLine(s *hubpb.HubDeployAuthStatus) string {
	if !s.GetActive() && !s.GetDeployHold() {
		return ""
	}
	g := s.GetGrant()
	return drainstatus.LineFor(s.GetActive(), s.GetDeployHold(), s.GetHoldReason(), g.GetGrantId(), g.GetExpiresAt(), g.GetNoExpiry(), g.GetNote()) + "\n"
}

// add is `drain add`. lotan-server answers 201 with the admitted
// HubDrainEntry, or — with if_absent, when the bead is already drained or
// covered by an epic drain — 200 with the unchanged HubDrainList.
func (h *hubDrains) add(id, note string, maxPriority *int, ifAbsent bool) int {
	req := &hubpb.HubDrainAddRequest{BeadId: id, Note: note, IfAbsent: ifAbsent}
	if maxPriority != nil {
		p := int32(*maxPriority) //nolint:gosec // 0-4, validated by the flag
		req.MaxPriority = &p
	}
	status, data, err := h.call(http.MethodPost, h.drainsPath(), req, nil)
	if err != nil {
		return h.fail(err)
	}
	if status != http.StatusCreated {
		var list hubpb.HubDrainList
		if err := decodeHubDrainDoc(data, &list); err != nil {
			return h.fail(err)
		}
		return h.skipped(id, &list)
	}
	var entry hubpb.HubDrainEntry
	if err := decodeHubDrainDoc(data, &entry); err != nil {
		return h.fail(err)
	}
	if h.asJSON {
		h.emitJSON(&entry)
		return exitOK
	}
	scrubbedPrintf(h.stdout, "added hub drain %s on %s\n", firstNonEmpty(entry.GetBeadId(), id), h.repoID)
	return exitOK
}

// skipped reports an --if-absent add the hub skipped: with --json, a
// {"skipped":true,...} document carrying the hub's unchanged drain list.
func (h *hubDrains) skipped(id string, list *hubpb.HubDrainList) int {
	if !h.asJSON {
		scrubbedPrintf(h.stdout, "skipped hub drain %s on %s: already an active drain or covered by one\n", id, h.repoID)
		return exitOK
	}
	drainsDoc, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(list)
	if err != nil {
		return h.fail(err)
	}
	emitTo(h.stdout, h.stderr, struct {
		Skipped   bool            `json:"skipped"`
		BeadID    string          `json:"bead_id"`
		HubRepoID string          `json:"hub_repo_id"`
		Drains    json.RawMessage `json:"drains"`
	}{true, id, h.repoID, drainsDoc}, "", true)
	return exitOK
}

// remove is `drain remove`. The hub's DELETE takes no body and keeps no
// removal note, so a --note is reported as not recorded rather than dropped
// silently.
func (h *hubDrains) remove(id, note string) int {
	if strings.TrimSpace(note) != "" {
		scrubbedPrintf(h.stderr, "%s: drain: lotan-server keeps no removal note; --note is not recorded\n", config.Program)
	}
	if _, _, err := h.call(http.MethodDelete, h.drainsPath(id), nil, nil); err != nil {
		return h.fail(err)
	}
	if h.asJSON {
		emitTo(h.stdout, h.stderr, map[string]string{"removed": id, "hub_repo_id": h.repoID}, "", true)
		return exitOK
	}
	scrubbedPrintf(h.stdout, "removed hub drain %s on %s\n", id, h.repoID)
	return exitOK
}

func (h *hubDrains) allow(ids []string, note string) int {
	for _, id := range ids {
		if _, _, err := h.call(http.MethodPost, h.drainsPath(id, "allow"), &hubpb.HubDrainAllowRequest{Note: note}, nil); err != nil {
			return h.fail(fmt.Errorf("%s: %w", id, err))
		}
		if !h.asJSON {
			scrubbedPrintf(h.stdout, "allowed %s for unattended work on %s\n", id, h.repoID)
		}
	}
	if h.asJSON {
		emitTo(h.stdout, h.stderr, map[string]any{"allowed": ids, "hub_repo_id": h.repoID}, "", true)
	}
	return exitOK
}

// list is `drain list` (status false) or `drain status [ID]` (status true,
// with each drain's measured progress).
func (h *hubDrains) list(only string, status bool) int {
	var list hubpb.HubDrainList
	if _, _, err := h.call(http.MethodGet, h.drainsPath(), nil, &list); err != nil {
		return h.fail(err)
	}
	allDrains := list.GetDrains()
	if only != "" {
		var kept []*hubpb.HubDrainEntry
		for _, d := range allDrains {
			if d.GetBeadId() == only {
				kept = append(kept, d)
			}
		}
		if len(kept) == 0 {
			scrubbedPrintf(h.stderr, "%s is not a hub drain on %s\n", only, h.repoID)
			return exitError
		}
		list.Drains = kept
	}
	if h.asJSON {
		h.emitJSON(&list)
		return exitOK
	}
	authLine := ""
	if status {
		authLine = hubDeployAuthLine(list.GetDeployAuth())
	}
	if len(list.GetDrains()) == 0 {
		scrubbedPrintf(h.stdout, "no hub drain is active on %s\n", h.repoID)
		_, _ = io.WriteString(h.stdout, term.ScrubTerminalText(authLine))
		return exitOK
	}
	lines := make([]string, 0, len(list.GetDrains()))
	for _, d := range list.GetDrains() {
		ceiling := "none"
		if d.MaxPriority != nil {
			ceiling = fmt.Sprintf("P%d", d.GetMaxPriority())
		}
		line := fmt.Sprintf("%s [%s] ceiling %s %s", d.GetBeadId(), d.GetKind(), ceiling, d.GetNote())
		p := d.GetProgress()
		if status && p != nil {
			line = fmt.Sprintf("%s [%s] P%d %d/%d closed, %d workable, %d blocked, %d need a person",
				d.GetBeadId(), d.GetKind(), p.GetPriority(), p.GetClosed(), p.GetTotal(), p.GetWorkable(), len(p.GetBlocked()), len(p.GetNeedsHuman()))
		}
		lines = append(lines, strings.TrimRight(line, " "))
		if !status {
			continue
		}
		if c := hubDrainCloseout(d); c != nil {
			lines = append(lines, "  "+c.Line())
		}
		if p == nil {
			continue
		}
		if len(p.GetWaitingOn()) > 0 {
			waiting := make([]string, len(p.GetWaitingOn()))
			for i, w := range p.GetWaitingOn() {
				waiting[i] = drainstatus.Blocker{ID: w.GetId(), Status: w.GetStatus(), Priority: int(w.GetPriority()), Title: w.GetTitle()}.Waiting()
			}
			lines = append(lines, "  waiting on: "+strings.Join(waiting, ", "))
		}
		for _, detail := range []struct {
			label string
			ids   []string
		}{
			{"blocked", p.GetBlocked()},
			{"needs-human", p.GetNeedsHuman()},
			{"no-auto", p.GetNoAuto()},
			{"post-merge", p.GetPostMerge()},
		} {
			if len(detail.ids) > 0 {
				lines = append(lines, fmt.Sprintf("  %s: %s", detail.label, strings.Join(detail.ids, ", ")))
			}
		}
		if p.GetWedgedReason() != "" {
			lines = append(lines, "  wedged: "+p.GetWedgedReason())
		} else if p.GetWedged() {
			lines = append(lines, "  wedged: yes")
		}
	}
	_, _ = fmt.Fprintln(h.stdout, term.ScrubTerminalText(strings.Join(lines, "\n")))
	if status {
		if idleLine := drainstatus.FleetIdleLine(h.idleWaitReasons(allDrains)); idleLine != "" {
			_, _ = io.WriteString(h.stdout, term.ScrubTerminalText(idleLine))
		}
	}
	_, _ = io.WriteString(h.stdout, term.ScrubTerminalText(authLine))
	return exitOK
}

// idleWaitReasons computes fleet-idle waiting reasons for hub drain status.
// When unfinished drains have 0 workable beads and no closeout is actively
// progressing, it queries existing Hub endpoints best-effort for active worker
// runs, pending questions, and needs-you escalations, falling back gracefully
// to each drain's Progress fields on auth or network errors.
func (h *hubDrains) idleWaitReasons(drains []*hubpb.HubDrainEntry) []string {
	entries := make([]drainstatus.Entry, len(drains))
	for i, d := range drains {
		if d.GetProgress() == nil {
			return nil
		}
		entries[i] = hubDrainEntryToStatus(d)
	}
	if !drainstatus.FleetIdleCandidate(entries) {
		return nil
	}
	activeInProgress, clientsReadable, extra := h.queryHubIdleDecisions()
	if !clientsReadable && !allUnfinishedWedged(entries) {
		return nil
	}
	return drainstatus.IdleWaitReasons(entries, activeInProgress, extra)
}

func allUnfinishedWedged(entries []drainstatus.Entry) bool {
	for _, e := range entries {
		if !e.Done && !e.Wedged {
			return false
		}
	}
	return true
}

func hubDrainEntryToStatus(d *hubpb.HubDrainEntry) drainstatus.Entry {
	e := drainstatus.Entry{
		ID:       d.GetBeadId(),
		Kind:     d.GetKind(),
		Closeout: hubDrainCloseout(d),
	}
	if p := d.GetProgress(); p != nil {
		e.Total = int(p.GetTotal())
		e.Closed = int(p.GetClosed())
		e.Workable = int(p.GetWorkable())
		e.Blocked = p.GetBlocked()
		e.NeedsHuman = p.GetNeedsHuman()
		e.NoAuto = p.GetNoAuto()
		e.PostMerge = p.GetPostMerge()
		e.Wedged = p.GetWedged()
		e.WedgedReason = p.GetWedgedReason()
		e.Done = p.GetDone()
	}
	return e
}

func (h *hubDrains) queryHubIdleDecisions() (activeInProgress, clientsReadable bool, decisions []string) {
	var clients hubpb.ClientList
	if _, _, err := h.call(http.MethodGet, "/api/v1/clients", nil, &clients); err == nil {
		clientsReadable = true
		for _, c := range clients.GetClients() {
			if c.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE || !hubClientMatchesRepo(c, h.repoID) {
				continue
			}
			var state hubpb.RepoState
			if _, _, err := h.call(http.MethodGet, "/api/v1/clients/"+url.PathEscape(c.GetClientId())+"/state", nil, &state); err != nil {
				clientsReadable = false
				continue
			}
			fleet := state.GetBoard().GetFleet()
			questionRuns := map[string]bool{}
			for _, q := range fleet.GetQuestions() {
				if run := strings.TrimSpace(q.GetRun()); run != "" {
					questionRuns[run] = true
				}
				if text := strings.TrimSpace(q.GetQuestion()); text != "" {
					if run := strings.TrimSpace(q.GetRun()); run != "" {
						decisions = append(decisions, fmt.Sprintf("%s: %s", run, text))
					} else {
						decisions = append(decisions, text)
					}
				}
			}
			for _, rv := range fleet.GetInProgress() {
				if !rv.GetNeedsInput() && !questionRuns[strings.TrimSpace(rv.GetRun())] {
					activeInProgress = true
				}
			}
		}
	}
	if activeInProgress {
		return true, clientsReadable, nil
	}
	var supervisors hubpb.SupervisorList
	if _, _, err := h.call(http.MethodGet, "/api/v1/supervisors", nil, &supervisors); err == nil {
		for _, sv := range supervisors.GetSupervisors() {
			if sv.GetStatus() == hubpb.SupervisorStatus_SUPERVISOR_STATUS_STALE || sv.GetSupervisorId() == "" {
				continue
			}
			var rt hubpb.SupervisorRuntimeState
			if _, _, err := h.call(http.MethodGet, "/api/v1/supervisors/"+url.PathEscape(sv.GetSupervisorId())+"/runtime", nil, &rt); err != nil {
				continue
			}
			for _, e := range rt.GetEscalations() {
				if !hubEscalationNeedsOwner(e) || !hubEscalationMatchesRepo(e, h.repoID) {
					continue
				}
				if reason := formatHubEscalationReason(e); reason != "" {
					decisions = append(decisions, reason)
				}
			}
		}
	}
	return false, clientsReadable, decisions
}

func hubClientMatchesRepo(c *hubpb.ClientInfo, repoID string) bool {
	if repoID == "" {
		return false
	}
	if id := strings.TrimSpace(c.GetHubRepoId()); id != "" {
		return strings.EqualFold(id, repoID)
	}
	if name := strings.TrimSpace(c.GetRepoName()); name != "" {
		return strings.EqualFold(name, repoID)
	}
	return strings.EqualFold(strings.TrimSpace(c.GetRepoKey()), repoID)
}

func hubEscalationNeedsOwner(e *hubpb.SupervisorEscalation) bool {
	if e.GetNeedsYou() {
		return true
	}
	switch e.GetDisposition() {
	case "", "needs_decision":
		return supervisorflows.IsOwnerDecisionKind(e.GetFlow(), e.GetKind(), e.GetSuggestedAction())
	default:
		return false
	}
}

func hubEscalationMatchesRepo(e *hubpb.SupervisorEscalation, repoID string) bool {
	if repoID == "" {
		return false
	}
	if repo := strings.TrimSpace(e.GetRepo()); repo != "" {
		return strings.EqualFold(repo, repoID)
	}
	return strings.EqualFold(strings.TrimSpace(e.GetClientId()), "hub:"+repoID)
}

func formatHubEscalationReason(e *hubpb.SupervisorEscalation) string {
	bead := firstNonEmpty(strings.TrimSpace(e.GetBeadId()), strings.TrimSpace(e.GetTarget()))
	summary := strings.TrimSpace(e.GetSummary())
	switch {
	case summary != "" && bead != "" && !strings.Contains(summary, bead):
		return fmt.Sprintf("%s: %s", bead, summary)
	case summary != "":
		return summary
	default:
		return bead
	}
}

// hubDrainCloseout maps a HubDrainEntry's closeout (falling back to its
// progress closeout) onto drainstatus.Closeout for consistent Line rendering.
func hubDrainCloseout(d *hubpb.HubDrainEntry) *drainstatus.Closeout {
	c := d.GetCloseout()
	if c == nil || c.GetStage() == "" {
		c = d.GetProgress().GetCloseout()
	}
	if c == nil || c.GetStage() == "" {
		return nil
	}
	return &drainstatus.Closeout{
		Stage:           c.GetStage(),
		PRNumber:        int(c.GetPrNumber()),
		PRURL:           c.GetPrUrl(),
		PRCI:            c.GetPrCi(),
		MergeSHA:        c.GetMergeSha(),
		ReleaseMode:     c.GetReleaseMode(),
		ReleasePRMerge:  c.GetReleasePrMerge(),
		ReleasePRNumber: int(c.GetReleasePrNumber()),
		ReleasePRURL:    c.GetReleasePrUrl(),
		ReleaseRunID:    c.GetReleaseRunId(),
		ReleaseRunURL:   c.GetReleaseRunUrl(),
		ReleaseTag:      c.GetReleaseTag(),
		Detail:          c.GetDetail(),
		UpdatedAt:       c.GetUpdatedAt(),
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
