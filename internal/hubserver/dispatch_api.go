package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/selection"
)

// trackerProbeTimeout bounds the tracker health probe of one repository.
const trackerProbeTimeout = 5 * time.Second

// maxMaxPriority is the lowest priority a drain ceiling may admit (bd
// priorities are 0..4).
const maxMaxPriority = 4

// openTracker opens the tracker of a stored repo.
func (s *Server) openTracker(repo hubstore.Repo) (beads.Client, error) {
	if s.opts.Trackers == nil {
		return nil, errors.New("no tracker access is configured on this hub")
	}
	return s.opts.Trackers(repo)
}

// repoOr404 reads the repo named by the {repoId} path value, or writes the
// error response and returns false.
func (s *Server) repoOr404(w http.ResponseWriter, r *http.Request) (hubstore.Store, hubstore.Repo, bool) {
	st := s.tokenStore(w)
	if st == nil {
		return nil, hubstore.Repo{}, false
	}
	repo, err := st.GetRepo(r.Context(), r.PathValue("repoId"))
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		writeError(w, http.StatusNotFound, "repo-not-found", "no such hub repository: "+r.PathValue("repoId"))
		return nil, hubstore.Repo{}, false
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return nil, hubstore.Repo{}, false
	}
	return st, repo, true
}

func repoInfo(r hubstore.Repo) *hubpb.HubRepoInfo {
	return &hubpb.HubRepoInfo{
		HubRepoId: r.HubRepoID, RepoName: r.RepoName, DoltHost: r.DoltHost, DoltPort: int32(min(max(r.DoltPort, 0), 65535)), //nolint:gosec // clamped
		DoltDatabase: r.DoltDatabase, DoltPrefix: r.DoltPrefix, GitRemoteUrl: r.GitRemoteURL, DefaultBranch: r.DefaultBranch,
		ConfigOverride: r.ConfigOverride, UpdatedAt: formatTime(r.UpdatedAt),
	}
}

// trackerHealth probes repo's tracker, or returns nil when the hub has no
// tracker access.
func (s *Server) trackerHealth(ctx context.Context, repo hubstore.Repo) *hubpb.TrackerView {
	if s.opts.Trackers == nil {
		return nil
	}
	tr, err := s.opts.Trackers(repo)
	if err == nil {
		ctx, cancel := context.WithTimeout(ctx, trackerProbeTimeout)
		defer cancel()
		if p, ok := tr.(interface{ Probe(context.Context) error }); ok {
			err = p.Probe(ctx)
		}
	}
	if err != nil {
		return &hubpb.TrackerView{Ok: false, Error: err.Error()}
	}
	return &hubpb.TrackerView{Ok: true}
}

// handleHubRepoList serves GET /api/v1/repos: the hub-managed repositories
// keyed by hub_repo_id with the health of their Dolt trackers and their
// blanket deploy authorization status, filtered to
// the repositories the caller's token allows.
func (s *Server) handleHubRepoList(w http.ResponseWriter, r *http.Request) {
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	repos, err := st.ListRepos(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	repos = slices.DeleteFunc(repos, func(repo hubstore.Repo) bool { return !allowsRepo(r, repo.RepoName) })
	out := &hubpb.HubRepoList{Repos: make([]*hubpb.HubRepoInfo, len(repos))}
	var wg sync.WaitGroup
	for i, repo := range repos {
		out.Repos[i] = repoInfo(repo)
		wg.Add(1)
		go func() {
			defer wg.Done()
			out.Repos[i].Tracker = s.trackerHealth(r.Context(), repo)
		}()
		out.Repos[i].DeployAuth = s.repoDeployAuth(r.Context(), st, repo.HubRepoID)
	}
	wg.Wait()
	writeProto(w, http.StatusOK, out)
}

var progressJSON = protojson.UnmarshalOptions{DiscardUnknown: true}

// drainEntries converts repo's stored drains (all of them, in rank order)
// into entries in dispatch order, attaching live progress read from the
// tracker when it is reachable. Dispatch order is drainstatus.Measure's: the
// drain bead's own priority read fresh, ties in rank order, as the
// dispatcher tiers drains. When the tracker cannot be measured the entries
// keep rank order. Each entry's Rank is its 0-based place in that order, so
// a measured entry's Progress.Rank (1-based) is always Rank+1.
func (s *Server) drainEntries(repo hubstore.Repo, stored []hubstore.Drain) []*hubpb.HubDrainEntry {
	progress := map[string]*hubpb.DrainView{}
	order := make([]string, 0, len(stored))
	if len(stored) > 0 {
		if tr, err := s.openTracker(repo); err == nil {
			entries := make([]drains.Entry, 0, len(stored))
			for _, d := range stored {
				entries = append(entries, drains.Entry{ID: d.BeadID, Kind: drains.Kind(d.Kind), MaxPriority: d.MaxPriority, Note: d.Note, Allowed: d.Allowed, Closeout: d.Closeout})
			}
			if report, err := drainstatus.Measure(entries, "hub", tr); err == nil {
				for _, e := range report.Entries {
					order = append(order, e.ID)
					var v hubpb.DrainView
					if b, err := json.Marshal(e); err == nil && progressJSON.Unmarshal(b, &v) == nil {
						progress[e.ID] = &v
					}
				}
			} else {
				s.log.Debug("hub drain progress", "repo", repo.HubRepoID, "err", err)
			}
		}
	}
	byID := make(map[string]hubstore.Drain, len(stored))
	for _, d := range stored {
		if v, measured := progress[d.BeadID]; measured {
			// The tracker measure knows nothing of the hub's closeout hold;
			// mirror the stored state so the entry and its progress agree.
			v.HoldCloseout, v.HoldReason = d.HoldCloseout, d.HoldReason
		} else {
			order = append(order, d.BeadID)
		}
		byID[d.BeadID] = d
	}
	out := make([]*hubpb.HubDrainEntry, 0, len(stored))
	for _, id := range order {
		d, ok := byID[id]
		if !ok {
			continue
		}
		delete(byID, id)
		e := &hubpb.HubDrainEntry{
			HubRepoId: d.HubRepoID, BeadId: d.BeadID, Kind: d.Kind, Rank: int32(min(len(out), 1<<30)), //nolint:gosec // clamped
			MaxPriority: optInt32(d.MaxPriority), Note: d.Note, SetBy: d.SetBy, SetAt: formatTime(d.SetAt),
			Allowed: slices.Clone(d.Allowed), CloseoutFails: int32(min(max(d.CloseoutFails, 0), 1<<30)), //nolint:gosec // clamped
			Progress: progress[d.BeadID], HoldCloseout: d.HoldCloseout, HoldReason: d.HoldReason, HeldBy: d.HeldBy,
		}
		if d.Closeout != nil {
			var c hubpb.DrainCloseout
			if b, err := json.Marshal(drainstatus.NewCloseout(*d.Closeout)); err == nil && progressJSON.Unmarshal(b, &c) == nil {
				e.Closeout = &c
			}
		}
		out = append(out, e)
	}
	return out
}

// drainEntry is beadID's entry among all of repo's drains (drainEntries), so
// its Rank is its place in the dispatch order.
func (s *Server) drainEntry(repo hubstore.Repo, all []hubstore.Drain, beadID string) *hubpb.HubDrainEntry {
	for _, e := range s.drainEntries(repo, all) {
		if e.GetBeadId() == beadID {
			return e
		}
	}
	return &hubpb.HubDrainEntry{HubRepoId: repo.HubRepoID, BeadId: beadID}
}

func optInt32(p *int) *int32 {
	if p == nil {
		return nil
	}
	v := int32(min(max(*p, 0), maxMaxPriority)) //nolint:gosec // clamped
	return &v
}

// handleHubDrainList serves GET /api/v1/repos/{repoId}/drains.
func (s *Server) handleHubDrainList(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	stored, err := st.ListDrains(r.Context(), repo.HubRepoID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeProto(w, http.StatusOK, &hubpb.HubDrainList{
		HubRepoId: repo.HubRepoID, Drains: s.drainEntries(repo, stored), DeployAuth: s.repoDeployAuth(r.Context(), st, repo.HubRepoID),
	})
}

// trackerOr503 opens repo's tracker or writes the error response.
func (s *Server) trackerOr503(w http.ResponseWriter, repo hubstore.Repo) beads.Client {
	tr, err := s.openTracker(repo)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return nil
	}
	return tr
}

// trackerFailure writes the response for a failed tracker read.
func trackerFailure(w http.ResponseWriter, id string, err error) {
	if errors.Is(err, beads.ErrNotFound) {
		writeError(w, http.StatusNotFound, "bead-not-found", fmt.Sprintf("no such bead: %s", id))
		return
	}
	writeError(w, http.StatusBadGateway, "tracker-error", fmt.Sprintf("%s: %v", id, err))
}

// handleHubDrainAdd serves POST /api/v1/repos/{repoId}/drains. It admits a
// bead or epic as the repo's last drain with the standalone rules: a closed or
// blocked bead is refused, so is a duplicate, a ceiling on a plain bead and a
// bead already under an epic drain (if_absent turns the duplicate and covered
// cases into a 200 skip). A bead carrying needs-spec, needs-human or a
// never_unattended guardrail label is refused 409 guardrail-blocked. Every
// outcome is recorded in hub_action_audit (drain.add).
func (s *Server) handleHubDrainAdd(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionDrainAdd)
	if !ok {
		return
	}
	var body hubpb.HubDrainAddRequest
	if !decodeBody(w, r, &body) {
		return
	}
	id := strings.TrimSpace(body.GetBeadId())
	switch {
	case id == "":
		writeError(w, http.StatusBadRequest, "bad-request", "bead_id is required")
		return
	case len(body.GetNote()) > maxActionReasonBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxActionReasonBytes))
		return
	case body.MaxPriority != nil && (body.GetMaxPriority() < 0 || body.GetMaxPriority() > maxMaxPriority):
		writeError(w, http.StatusBadRequest, "bad-request", "max_priority must be 0..4")
		return
	case len(body.GetHoldReason()) > maxActionReasonBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("hold_reason over %d bytes", maxActionReasonBytes))
		return
	case !body.GetHoldCloseout() && strings.TrimSpace(body.GetHoldReason()) != "":
		writeError(w, http.StatusBadRequest, "bad-request", "hold_reason needs hold_closeout")
		return
	}
	note := redact.Secrets(strings.TrimSpace(body.GetNote()))
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionDrainAdd, Target: id, Reason: note}
	if body.GetHoldCloseout() && !isAdmin(r) {
		// Parking a drain is an admin's decision, like an override merge: a
		// supervisor (or an OIDC operator) may add the drain, never held.
		s.deny(w, r, ev, http.StatusForbidden, "forbidden", "only an admin may add a drain with hold_closeout")
		return
	}
	tr := s.trackerOr503(w, repo)
	if tr == nil {
		return
	}
	rec, err := tr.Show(id)
	if err != nil {
		status, code := trackerStatus(err)
		s.fail(w, r, ev, status, code, fmt.Sprintf("%s: %v", id, err))
		return
	}
	if rec.ID != "" {
		id = rec.ID
		ev.Target = id
	}
	if reason, refused := selection.UnfocusableStatuses[strings.ToLower(strings.TrimSpace(rec.Status))]; refused {
		s.deny(w, r, ev, http.StatusConflict, "refused", fmt.Sprintf("%s is %s", id, reason))
		return
	}
	if why := s.guardrailViolation(repo, rec.Labels); why != "" {
		s.deny(w, r, ev, http.StatusConflict, "guardrail-blocked", fmt.Sprintf("%s %s", id, why))
		return
	}
	existing, err := st.ListDrains(r.Context(), repo.HubRepoID)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	skip := func(code, msg string) {
		if body.GetIfAbsent() {
			ev.Detail = map[string]any{"skipped": code}
			s.succeed(w, r, ev, http.StatusOK, protoJSON(&hubpb.HubDrainList{HubRepoId: repo.HubRepoID, Drains: s.drainEntries(repo, existing)}))
			return
		}
		s.deny(w, r, ev, http.StatusConflict, code, msg)
	}
	if slices.ContainsFunc(existing, func(d hubstore.Drain) bool { return d.BeadID == id }) {
		skip("already-drained", id+" is already an active drain")
		return
	}
	kind := string(drains.KindBead)
	if selection.IsEpic(selection.ParseBead(rec)) {
		kind = string(drains.KindEpic)
	} else {
		if body.MaxPriority != nil {
			writeError(w, http.StatusBadRequest, "bad-request", "a priority ceiling applies to epic drains only")
			return
		}
		if under, err := underEpicDrain(tr, rec, existing); err != nil {
			status, code := trackerStatus(err)
			s.fail(w, r, ev, status, code, fmt.Sprintf("%s: %v", id, err))
			return
		} else if under != "" {
			skip("under-active-drain", fmt.Sprintf("%s is already covered by the drain of epic %s", id, under))
			return
		}
	}
	d := hubstore.Drain{
		HubRepoID: repo.HubRepoID, BeadID: id, Kind: kind, Note: note, SetBy: actor(r),
		SetAt: s.auth.now(),
	}
	if body.GetHoldCloseout() {
		d.HoldCloseout, d.HoldReason, d.HeldBy = true, redact.Secrets(strings.TrimSpace(body.GetHoldReason())), actor(r)
	}
	if body.MaxPriority != nil {
		p := int(body.GetMaxPriority())
		d.MaxPriority = &p
	}
	d.Rank = hubstore.NextDrainRank(existing)
	ev.Detail = map[string]any{"kind": kind, "rank": d.Rank, "holdCloseout": d.HoldCloseout}
	if err := st.PutDrain(r.Context(), d); err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if isHuman(r) {
		// A person re-draining a bead lifts their earlier removal's
		// suppression of supervisor re-admission.
		if err := ClearUnblockSuppression(r.Context(), st, repo.HubRepoID, id); err != nil {
			s.log.Warn("unblock suppression was not cleared", "repo", repo.HubRepoID, "bead", id, "err", err)
		}
	}
	s.wakeDispatch()
	s.succeed(w, r, ev, http.StatusCreated, protoJSON(s.drainEntry(repo, append(existing, d), d.BeadID)))
}

// protoJSON is m as protojson, for succeed's JSON body.
func protoJSON(m proto.Message) json.RawMessage {
	b, err := jsonOut.Marshal(m)
	if err != nil {
		return json.RawMessage("{}")
	}
	return b
}

// underEpicDrain returns the epic drain rec descends from, or "".
func underEpicDrain(tr beads.Client, rec beads.Record, existing []hubstore.Drain) (string, error) {
	epics := map[string]bool{}
	for _, d := range existing {
		if d.Kind == string(drains.KindEpic) {
			epics[d.BeadID] = true
		}
	}
	if len(epics) == 0 {
		return "", nil
	}
	seen := map[string]bool{rec.ID: true}
	for parent := rec.Parent; parent != ""; {
		if epics[parent] {
			return parent, nil
		}
		if seen[parent] {
			return "", fmt.Errorf("parent cycle at %s", parent)
		}
		seen[parent] = true
		p, err := tr.Show(parent)
		if err != nil {
			return "", fmt.Errorf("show parent %s: %w", parent, err)
		}
		parent = p.Parent
	}
	return "", nil
}

// wakeDispatch asks the dispatcher for an immediate tick.
func (s *Server) wakeDispatch() {
	if s.opts.Dispatcher != nil {
		s.opts.Dispatcher.Wake()
	}
}

// handleHubDrainRemove serves DELETE /api/v1/repos/{repoId}/drains/{beadId},
// audited as drain.remove. A person's removal is remembered in
// unblock-suppress so the supervisor's unblock flow never re-admits the bead
// on its own (until it closes or a person drains it again). A drain whose
// closeout an admin holds is the admin's to remove: anyone else is refused
// 403, so a supervisor cannot clear a hold by removing and re-adding it.
func (s *Server) handleHubDrainRemove(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	bead := r.PathValue("beadId")
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionDrainRemove, Target: bead}
	if !isAdmin(r) {
		existing, err := st.ListDrains(r.Context(), repo.HubRepoID)
		if err != nil {
			s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		if slices.ContainsFunc(existing, func(d hubstore.Drain) bool { return d.BeadID == bead && d.HoldCloseout }) {
			s.deny(w, r, ev, http.StatusForbidden, "forbidden", "only an admin may remove a held drain")
			return
		}
	}
	err := st.RemoveDrain(r.Context(), repo.HubRepoID, bead)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.deny(w, r, ev, http.StatusNotFound, "not-drained", bead+" is not an active drain of "+repo.HubRepoID)
		return
	case err != nil:
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if isHuman(r) {
		if err := RecordUnblockSuppression(r.Context(), st, repo.HubRepoID, bead, actor(r), s.auth.now()); err != nil {
			s.log.Warn("unblock suppression was not recorded", "repo", repo.HubRepoID, "bead", bead, "err", err)
			ev.Detail = map[string]any{"suppressionRecorded": false}
		} else {
			ev.Detail = map[string]any{"suppressionRecorded": true}
		}
	}
	ev.Outcome = AuditOK
	s.auditBestEffort(r, ev)
	w.WriteHeader(http.StatusNoContent)
}

// handleHubDrainHold serves PUT /api/v1/repos/{repoId}/drains/{beadId}/hold
// (admin only: humanOnlyRoute keeps supervisors and workers out, the role
// table OIDC viewers and operators): it parks or releases the closeout of
// an active drain. A held drain keeps building its children while the hub
// suppresses acceptance, eval nudges, merge and closeout. Audited as
// drain.hold or drain.unhold; a release wakes the dispatcher.
func (s *Server) handleHubDrainHold(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionDrainHold)
	if !ok {
		return
	}
	var body hubpb.HubDrainHoldRequest
	if !decodeBody(w, r, &body) {
		return
	}
	reason := redact.Secrets(strings.TrimSpace(body.GetReason()))
	if len(body.GetReason()) > maxActionReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxActionReasonBytes))
		return
	}
	bead := r.PathValue("beadId")
	action := actionDrainHold
	if !body.GetHoldCloseout() {
		action = actionDrainUnhold
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: action, Target: bead, Reason: reason}
	if !isAdmin(r) {
		s.deny(w, r, ev, http.StatusForbidden, "forbidden", "only an admin may hold or release a drain")
		return
	}
	err := st.SetDrainHold(r.Context(), repo.HubRepoID, bead, body.GetHoldCloseout(), reason, actor(r))
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.deny(w, r, ev, http.StatusNotFound, "not-drained", bead+" is not an active drain of "+repo.HubRepoID)
		return
	case err != nil:
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	existing, err := st.ListDrains(r.Context(), repo.HubRepoID)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	s.wakeDispatch()
	s.succeed(w, r, ev, http.StatusOK, protoJSON(s.drainEntry(repo, existing, bead)))
}

// UnblockSuppressFlowName is the hub_flow_state flow (state_key =
// hub_repo_id) of operator-removal suppression memory: the beads a person
// removed from the repository's drains, which the supervisor's unblock flow
// must not re-admit.
const UnblockSuppressFlowName = "unblock-suppress"

// UnblockSuppression records who removed a bead's drain and when.
type UnblockSuppression struct {
	RemovedBy string    `json:"removed_by"`
	RemovedAt time.Time `json:"removed_at"`
}

// unblockSuppressMu serializes the read-modify-write of unblock-suppress.
var unblockSuppressMu sync.Mutex

// flowStateStore is the hub_flow_state surface.
type flowStateStore interface {
	GetFlowState(ctx context.Context, flowName, stateKey string) (hubstore.FlowState, error)
	PutFlowState(ctx context.Context, fs hubstore.FlowState) error
	DeleteFlowState(ctx context.Context, flowName, stateKey string) error
}

// UnblockSuppressions returns hubRepoID's suppressed beads by id (empty when
// none).
func UnblockSuppressions(ctx context.Context, st flowStateStore, hubRepoID string) (map[string]UnblockSuppression, error) {
	out := map[string]UnblockSuppression{}
	fs, err := st.GetFlowState(ctx, UnblockSuppressFlowName, hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		return out, nil
	case err != nil:
		return nil, err
	}
	if err := json.Unmarshal([]byte(fs.StateJSON), &out); err != nil {
		return nil, fmt.Errorf("unblock-suppress of %s: %w", hubRepoID, err)
	}
	return out, nil
}

// RecordUnblockSuppression remembers that removedBy removed beadID's drain.
func RecordUnblockSuppression(ctx context.Context, st flowStateStore, hubRepoID, beadID, removedBy string, at time.Time) error {
	return editUnblockSuppressions(ctx, st, hubRepoID, func(m map[string]UnblockSuppression) {
		m[beadID] = UnblockSuppression{RemovedBy: removedBy, RemovedAt: at.UTC()}
	})
}

// ClearUnblockSuppression forgets beadID's suppression (a person drained it
// again, or it closed).
func ClearUnblockSuppression(ctx context.Context, st flowStateStore, hubRepoID, beadID string) error {
	return editUnblockSuppressions(ctx, st, hubRepoID, func(m map[string]UnblockSuppression) { delete(m, beadID) })
}

func editUnblockSuppressions(ctx context.Context, st flowStateStore, hubRepoID string, edit func(map[string]UnblockSuppression)) error {
	unblockSuppressMu.Lock()
	defer unblockSuppressMu.Unlock()
	m, err := UnblockSuppressions(ctx, st, hubRepoID)
	if err != nil {
		return err
	}
	before := len(m)
	edit(m)
	switch {
	case len(m) == 0 && before == 0:
		return nil
	case len(m) == 0:
		return st.DeleteFlowState(ctx, UnblockSuppressFlowName, hubRepoID)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return st.PutFlowState(ctx, hubstore.FlowState{FlowName: UnblockSuppressFlowName, StateKey: hubRepoID, StateJSON: string(b)})
}

// isHuman reports whether the request's principal is a person.
func isHuman(r *http.Request) bool {
	p, ok := PrincipalFrom(r.Context())
	return ok && p.human()
}

// handleHubDrainAllow serves POST /api/v1/repos/{repoId}/drains/{beadId}/allow:
// it clears the no-auto bead {beadId} for unattended work under the one drain
// that is, or contains, it; the allowance ends with that drain.
func (s *Server) handleHubDrainAllow(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	var body hubpb.HubDrainAllowRequest
	if r.ContentLength != 0 && !decodeBody(w, r, &body) {
		return
	}
	if len(body.GetNote()) > maxActionReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxActionReasonBytes))
		return
	}
	bead := r.PathValue("beadId")
	existing, err := st.ListDrains(r.Context(), repo.HubRepoID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	var owner *hubstore.Drain
	for i, d := range existing {
		if d.BeadID == bead {
			owner = &existing[i]
			break
		}
	}
	if owner == nil && slices.ContainsFunc(existing, func(d hubstore.Drain) bool { return d.Kind == string(drains.KindEpic) }) {
		tr := s.trackerOr503(w, repo)
		if tr == nil {
			return
		}
		unfinished, err := tr.Unfinished()
		if err != nil {
			trackerFailure(w, bead, err)
			return
		}
		children := beads.IndexChildren(unfinished)
		for i, d := range existing {
			if d.Kind == string(drains.KindEpic) && slices.ContainsFunc(children.Subtree(d.BeadID), func(rec beads.Record) bool { return rec.ID == bead }) {
				owner = &existing[i]
				break
			}
		}
	}
	if owner == nil {
		writeError(w, http.StatusNotFound, "not-in-drain", bead+" is not inside any active drain of "+repo.HubRepoID)
		return
	}
	allowed := slices.Clone(owner.Allowed)
	if !slices.Contains(allowed, bead) {
		allowed = append(allowed, bead)
		slices.Sort(allowed)
	}
	if err := st.SetDrainAllowed(r.Context(), repo.HubRepoID, owner.BeadID, allowed); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	s.wakeDispatch()
	owner.Allowed = allowed
	writeProto(w, http.StatusOK, s.drainEntry(repo, existing, owner.BeadID))
}

func leaseInfo(l hubstore.Lease) *hubpb.LeaseInfo {
	return &hubpb.LeaseInfo{
		LeaseId: l.LeaseID, HubRepoId: l.HubRepoID, BeadId: l.BeadID, WorkerClientId: l.WorkerClientID,
		WorkerSessionId: l.WorkerSessionID, FencingToken: l.FencingToken, State: string(l.State), Workflow: l.Workflow,
		TargetBranch: l.TargetBranch, DrainEpic: l.DrainEpic, ClaimedAt: formatTime(l.ClaimedAt),
		ExpiresAt: formatTime(l.ExpiresAt), UpdatedAt: formatTime(l.UpdatedAt), ReleaseReason: l.ReleaseReason,
	}
}

// leaseStates are the states a ?state= filter accepts.
var leaseStates = []hubstore.LeaseState{
	hubstore.LeasePendingAck, hubstore.LeaseActive, hubstore.LeaseCompleting,
	hubstore.LeaseReleased, hubstore.LeaseExpired, hubstore.LeaseAborted,
}

// handleLeaseList serves GET /api/v1/leases?hub_repo_id=&state=. state is a
// comma-separated list (or repeated); unset means the live states
// (pending_ack, active, completing) and "all" every state. Rows are limited to
// the repositories the caller's token allows.
func (s *Server) handleLeaseList(w http.ResponseWriter, r *http.Request) {
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	q := r.URL.Query()
	f := hubstore.LeaseFilter{HubRepoID: q.Get("hub_repo_id")}
	all := false
	for _, v := range q["state"] {
		for _, name := range strings.Split(v, ",") {
			name = strings.TrimSpace(name)
			switch {
			case name == "":
			case name == "all":
				all = true
			case slices.Contains(leaseStates, hubstore.LeaseState(name)):
				f.States = append(f.States, hubstore.LeaseState(name))
			default:
				writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown lease state %q", name))
				return
			}
		}
	}
	switch {
	case all:
		f.States = nil
	case len(f.States) == 0:
		f.States = leaseStates[:3]
	}
	leases, err := st.ListLeases(r.Context(), f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	allowed := hubRepoScope(r, st)
	out := &hubpb.LeaseList{Leases: make([]*hubpb.LeaseInfo, 0, len(leases))}
	for _, l := range leases {
		if allowed(l.HubRepoID) {
			out.Leases = append(out.Leases, leaseInfo(l))
		}
	}
	writeProto(w, http.StatusOK, out)
}

// handleLeaseAbort serves POST /api/v1/leases/{leaseId}/abort: the hub
// releases the lease's bead for re-dispatch and orders its worker to kill the
// run. Aborts are capped per bead by the rolling 24h lease_abort budget
// (409 budget-exceeded; only an admin's override passes it) and audited
// (lease.abort).
func (s *Server) handleLeaseAbort(w http.ResponseWriter, r *http.Request) {
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	if s.opts.Dispatcher == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "this hub does not dispatch leases")
		return
	}
	var body hubpb.LeaseAbortRequest
	if r.ContentLength != 0 && !decodeBody(w, r, &body) {
		return
	}
	if len(body.GetReason()) > maxActionReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxActionReasonBytes))
		return
	}
	reason := redact.Secrets(body.GetReason())
	id := r.PathValue("leaseId")
	ev := AuditEvent{Action: actionLeaseAbort, Target: id, Reason: reason}
	l, err := st.GetLease(r.Context(), id)
	switch {
	case errors.Is(err, hubstore.ErrLeaseNotFound):
		writeError(w, http.StatusNotFound, "lease-not-found", "no such lease: "+id)
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	ev.Repo = l.HubRepoID
	repo, err := st.GetRepo(r.Context(), l.HubRepoID)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if !allowsRepo(r, repo.RepoName) {
		s.deny(w, r, ev, http.StatusForbidden, "forbidden", fmt.Sprintf("token is not authorized for lease %q", id))
		return
	}
	ev.Detail = map[string]any{"bead": l.BeadID, "override": body.GetOverride()}
	if !s.enforceBudget(w, r, st, ev, l.HubRepoID, hubstore.BudgetActionLeaseAbort, l.BeadID, body.GetOverride()) {
		return
	}
	err = s.opts.Dispatcher.AbortLease(r.Context(), id, reason)
	switch {
	case errors.Is(err, hubstore.ErrLeaseNotFound):
		s.fail(w, r, ev, http.StatusNotFound, "lease-not-found", "no such lease: "+id)
		return
	case errors.Is(err, hubdispatch.ErrLeaseNotLive):
		s.deny(w, r, ev, http.StatusConflict, "lease-not-live", err.Error())
		return
	case err != nil:
		s.fail(w, r, ev, http.StatusBadGateway, "tracker-error", err.Error())
		return
	}
	s.recordBudget(r, st, hubstore.BudgetEntry{
		ScopeKey: l.HubRepoID, HubRepoID: l.HubRepoID, Action: hubstore.BudgetActionLeaseAbort, TargetKey: l.BeadID,
	})
	if after, gerr := st.GetLease(r.Context(), id); gerr == nil {
		l = after
	}
	s.succeed(w, r, ev, http.StatusOK, protoJSON(leaseInfo(l)))
}
