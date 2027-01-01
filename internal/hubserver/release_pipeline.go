package hubserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasetrain"
)

// Audit action names for release-pipeline endpoints.
const (
	actionReleasePlanCreate      = "release_plan.create"
	actionReleasePlanPromote     = "release_plan.promote"
	actionReleasePlanFreeze      = "release_plan.freeze"
	actionReleaseQualRecord      = "release_qual.record"
	actionReleaseQualWaive       = "release_qual.waive"
	actionReleasePromoSoak       = "release_promo.soak"
	actionReleasePromoSoakFailed = "release_promo.soak_failed"
)

// Hard ceilings enforced by the release-pipeline HTTP APIs.
const (
	maxReleaseLayer1DurationMS = int64(20 * time.Minute / time.Millisecond)
	maxReleaseLayer2DurationMS = int64(15 * time.Minute / time.Millisecond)
	maxReleaseRCCycles         = 2
	maxReleaseReasonBytes      = 1024
	maxReleasePlanIDBytes      = 128
	batchSoloScoreThreshold    = 50
	batchPatchScoreCeiling     = 20

	codeReleasePipelineDisabled = "release-pipeline-disabled"
)

func (s *Server) releasePipelineEnabled(repo hubstore.Repo) bool {
	return s.opts.ReleasePipelineEnabled != nil && s.opts.ReleasePipelineEnabled(repo)
}

func (s *Server) releasePipelineRequireAttestation(repo hubstore.Repo) bool {
	if !s.releasePipelineEnabled(repo) {
		return false
	}
	if s.opts.ReleasePipelineRequireAttestation == nil {
		return true
	}
	return s.opts.ReleasePipelineRequireAttestation(repo)
}

// normalizeFullCommitSHA trims and lowercases a full-length ASCII hex commit
// SHA (40-char SHA-1 or 64-char SHA-256). Abbreviated SHAs are rejected so
// case or prefix aliases cannot bypass waiver guards or split qualification rows.
func normalizeFullCommitSHA(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 40 && len(s) != 64 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return s, true
}

func (s *Server) requireReleasePipelineEnabled(w http.ResponseWriter, r *http.Request, repo hubstore.Repo, ev AuditEvent) bool {
	if s.releasePipelineEnabled(repo) {
		return true
	}
	s.deny(w, r, ev, http.StatusConflict, codeReleasePipelineDisabled, fmt.Sprintf("release pipeline is not enabled for %s", repo.HubRepoID))
	return false
}

func validateReleaseID(field, id string) error {
	if len(id) > maxReleasePlanIDBytes {
		return fmt.Errorf("%s over %d bytes", field, maxReleasePlanIDBytes)
	}
	if id == "." || id == ".." {
		return fmt.Errorf("%s must not be a dot path segment", field)
	}
	for _, r := range id {
		if r == 0 || unicode.IsControl(r) || r == '/' || r == '\\' {
			return fmt.Errorf("%s must not contain control characters, NUL, or path separators", field)
		}
	}
	return nil
}

func validateReleasePlanID(id string) error {
	return validateReleaseID("planId", id)
}

// ReleaseSoakFailureResult is the outcome returned by an optional host-side
// soak-failure callback (for example rollback adapter execution and caused-by
// fix bead creation).
type ReleaseSoakFailureResult struct {
	// Status overrides the promotion's status on failure when non-empty
	// (rolled_back, rollback_failed or frozen).
	Status    string
	FixBeadID string
}

// ReleaseSoakFailureFunc handles host-side rollback and fix-bead actions when
// a Ring 1 promotion soak reports failed, without hubserver importing
// hubsupervisor or hubforge.
type ReleaseSoakFailureFunc func(ctx context.Context, repo hubstore.Repo, promo hubstore.ReleasePromotion, reason string) (ReleaseSoakFailureResult, error)

var (
	releasePlanStates = []string{
		hubstore.ReleasePlanDraft,
		hubstore.ReleasePlanAwaitingPlanApproval,
		hubstore.ReleasePlanActive,
		hubstore.ReleasePlanQualifying,
		hubstore.ReleasePlanAwaitingPromotionApproval,
		hubstore.ReleasePlanPromoting,
		hubstore.ReleasePlanSoaking,
		hubstore.ReleasePlanReleased,
		hubstore.ReleasePlanFrozen,
		hubstore.ReleasePlanNeedsHuman,
		hubstore.ReleasePlanCancelled,
	}
	releasePlanArchetypes = []string{
		hubstore.ReleaseArchetypeVersionedArtifact,
		hubstore.ReleaseArchetypeStagedMonorepo,
		hubstore.ReleaseArchetypeContinuousGitOps,
	}
	releaseQualStatuses = []string{
		hubstore.ReleaseQualQueued,
		hubstore.ReleaseQualRunning,
		hubstore.ReleaseQualPassed,
		hubstore.ReleaseQualFailed,
		hubstore.ReleaseQualWaived,
		hubstore.ReleaseQualSuperseded,
	}
	releaseLayerCheckStatuses = []string{
		hubstore.ReleaseCheckPending,
		hubstore.ReleaseCheckRunning,
		hubstore.ReleaseCheckPassed,
		hubstore.ReleaseCheckFailed,
		hubstore.ReleaseCheckSkipped,
	}
	releaseGoldenCheckStatuses = []string{
		hubstore.ReleaseCheckPending,
		hubstore.ReleaseCheckPassed,
		hubstore.ReleaseCheckFailed,
		hubstore.ReleaseCheckSkipped,
	}
	releasePromoRings = []string{
		hubstore.ReleaseRing0RC,
		hubstore.ReleaseRing0Staging,
		hubstore.ReleaseRing1ProdSoak,
		hubstore.ReleaseRing2Fleet,
	}
	releasePromoStatuses = []string{
		hubstore.ReleasePromoPending,
		hubstore.ReleasePromoDeploying,
		hubstore.ReleasePromoSoaking,
		hubstore.ReleasePromoHealthy,
		hubstore.ReleasePromoRolledBack,
		hubstore.ReleasePromoRollbackFailed,
		hubstore.ReleasePromoFrozen,
	}
	// nonTerminalPlanStates are the release-plan states that may gate merges
	// or claim migration versions.
	nonTerminalPlanStates = []string{
		hubstore.ReleasePlanDraft,
		hubstore.ReleasePlanAwaitingPlanApproval,
		hubstore.ReleasePlanActive,
		hubstore.ReleasePlanQualifying,
		hubstore.ReleasePlanAwaitingPromotionApproval,
		hubstore.ReleasePlanPromoting,
		hubstore.ReleasePlanSoaking,
		hubstore.ReleasePlanFrozen,
		hubstore.ReleasePlanNeedsHuman,
	}
	activeGatePlanStates = map[string]bool{
		hubstore.ReleasePlanActive:                    true,
		hubstore.ReleasePlanQualifying:                true,
		hubstore.ReleasePlanAwaitingPromotionApproval: true,
		hubstore.ReleasePlanPromoting:                 true,
		hubstore.ReleasePlanSoaking:                   true,
		hubstore.ReleasePlanFrozen:                    true,
		hubstore.ReleasePlanNeedsHuman:                true,
	}
)

// releasePlanQualifiable reports whether a release plan is in a state that
// qualification recording may update or transition.
func releasePlanQualifiable(state string) bool {
	switch state {
	case hubstore.ReleasePlanActive,
		hubstore.ReleasePlanQualifying,
		hubstore.ReleasePlanAwaitingPromotionApproval,
		hubstore.ReleasePlanNeedsHuman:
		return true
	default:
		return false
	}
}

// ---- views ----

type releasePlanView struct {
	PlanID                  string   `json:"planId"`
	HubRepoID               string   `json:"hubRepoId"`
	Archetype               string   `json:"archetype"`
	Component               string   `json:"component"`
	TrainKind               string   `json:"trainKind"`
	State                   string   `json:"state"`
	TargetVersion           string   `json:"targetVersion"`
	RiskScore               int      `json:"riskScore"`
	RiskReasons             []string `json:"riskReasons"`
	Items                   []string `json:"items"`
	MigrationVersions       []int    `json:"migrationVersions"`
	CollisionError          string   `json:"collisionError,omitempty"`
	RequiresPlanApproval    bool     `json:"requiresPlanApproval"`
	RequiresPromoteApproval bool     `json:"requiresPromoteApproval"`
	RequiresStaging         bool     `json:"requiresStaging"`
	PlanApprovalID          string   `json:"planApprovalId,omitempty"`
	PromoteApprovalID       string   `json:"promoteApprovalId,omitempty"`
	RCTag                   string   `json:"rcTag,omitempty"`
	RCHeadSHA               string   `json:"rcHeadSha,omitempty"`
	RCCyclesUsed            int      `json:"rcCyclesUsed"`
	MaxRCCycles             int      `json:"maxRcCycles"`
	FreezeReason            string   `json:"freezeReason,omitempty"`
	WaitingReason           string   `json:"waitingReason,omitempty"`
	CreatedBy               string   `json:"createdBy"`
	CreatedAt               string   `json:"createdAt"`
	UpdatedAt               string   `json:"updatedAt"`
	Warnings                []string `json:"warnings,omitempty"`
}

type releasePlanDetailView struct {
	releasePlanView
	Qualifications []releaseQualificationView `json:"qualifications"`
}

type releasePlanCreateResponse struct {
	releasePlanView
	Collisions  []releaseplan.MigrationCollision  `json:"collisions,omitempty"`
	RebaseOrder []releaseplan.MigrationAssignment `json:"rebaseOrder,omitempty"`
}

type releaseQualificationView struct {
	QualID            string          `json:"qualId"`
	HubRepoID         string          `json:"hubRepoId"`
	PlanID            string          `json:"planId,omitempty"`
	HeadSHA           string          `json:"headSha"`
	RCTag             string          `json:"rcTag,omitempty"`
	Component         string          `json:"component"`
	Cycle             int             `json:"cycle"`
	Status            string          `json:"status"`
	Layer1Status      string          `json:"layer1Status"`
	Layer1DurationMS  int64           `json:"layer1DurationMs"`
	Layer2Status      string          `json:"layer2Status"`
	Layer2DurationMS  int64           `json:"layer2DurationMs"`
	StagingStatus     string          `json:"stagingStatus"`
	GoldenTierAStatus string          `json:"goldenTierAStatus"`
	GoldenTierBStatus string          `json:"goldenTierBStatus"`
	GoldenCostUSD     float64         `json:"goldenCostUsd"`
	Attestation       json.RawMessage `json:"attestation"`
	FiledBeads        []string        `json:"filedBeads"`
	WaivedBy          string          `json:"waivedBy,omitempty"`
	WaiverRole        string          `json:"waiverRole,omitempty"`
	WaiverReason      string          `json:"waiverReason,omitempty"`
	StartedAt         string          `json:"startedAt"`
	CompletedAt       string          `json:"completedAt,omitempty"`
	UpdatedAt         string          `json:"updatedAt"`
	Warnings          []string        `json:"warnings,omitempty"`
}

type releasePromotionView struct {
	PromoID       string `json:"promoId"`
	HubRepoID     string `json:"hubRepoId"`
	PlanID        string `json:"planId,omitempty"`
	ReleaseTag    string `json:"releaseTag"`
	Component     string `json:"component"`
	CommitSHA     string `json:"commitSha"`
	Ring          string `json:"ring"`
	Status        string `json:"status"`
	SoakID        string `json:"soakId,omitempty"`
	OriginEpic    string `json:"originEpic,omitempty"`
	FixBeadID     string `json:"fixBeadId,omitempty"`
	FailureReason string `json:"failureReason,omitempty"`
	StartedAt     string `json:"startedAt"`
	CompletedAt   string `json:"completedAt,omitempty"`
	UpdatedAt     string `json:"updatedAt"`
}

func decodeStringSlice(raw string) []string {
	var out []string
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if out == nil {
		return []string{}
	}
	return out
}

func decodeIntSlice(raw string) []int {
	var out []int
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if out == nil {
		return []int{}
	}
	return out
}

func mustJSON(v any, fallback string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fallback
	}
	return string(b)
}

func newReleasePlanView(p hubstore.ReleasePlan) releasePlanView {
	return releasePlanView{
		PlanID:                  p.PlanID,
		HubRepoID:               p.HubRepoID,
		Archetype:               p.Archetype,
		Component:               p.Component,
		TrainKind:               p.TrainKind,
		State:                   p.State,
		TargetVersion:           p.TargetVersion,
		RiskScore:               p.RiskScore,
		RiskReasons:             decodeStringSlice(p.RiskReasonsJSON),
		Items:                   decodeStringSlice(p.ItemsJSON),
		MigrationVersions:       decodeIntSlice(p.MigrationVersionsJSON),
		CollisionError:          p.CollisionError,
		RequiresPlanApproval:    p.RequiresPlanApproval,
		RequiresPromoteApproval: p.RequiresPromoteApproval,
		RequiresStaging:         p.RequiresStaging,
		PlanApprovalID:          p.PlanApprovalID,
		PromoteApprovalID:       p.PromoteApprovalID,
		RCTag:                   p.RCTag,
		RCHeadSHA:               p.RCHeadSHA,
		RCCyclesUsed:            p.RCCyclesUsed,
		MaxRCCycles:             p.MaxRCCycles,
		FreezeReason:            p.FreezeReason,
		WaitingReason:           p.WaitingReason,
		CreatedBy:               p.CreatedBy,
		CreatedAt:               formatTime(p.CreatedAt),
		UpdatedAt:               formatTime(p.UpdatedAt),
	}
}

func newReleaseQualificationView(q hubstore.ReleaseQualification) releaseQualificationView {
	v := releaseQualificationView{
		QualID:            q.QualID,
		HubRepoID:         q.HubRepoID,
		PlanID:            q.PlanID,
		HeadSHA:           q.HeadSHA,
		RCTag:             q.RCTag,
		Component:         q.Component,
		Cycle:             q.Cycle,
		Status:            q.Status,
		Layer1Status:      q.Layer1Status,
		Layer1DurationMS:  q.Layer1DurationMS,
		Layer2Status:      q.Layer2Status,
		Layer2DurationMS:  q.Layer2DurationMS,
		StagingStatus:     q.StagingStatus,
		GoldenTierAStatus: q.GoldenTierAStatus,
		GoldenTierBStatus: q.GoldenTierBStatus,
		GoldenCostUSD:     q.GoldenCostUSD,
		Attestation:       rawJSON(q.AttestationJSON),
		FiledBeads:        decodeStringSlice(q.FiledBeadsJSON),
		WaivedBy:          q.WaivedBy,
		WaiverRole:        q.WaiverRole,
		WaiverReason:      q.WaiverReason,
		StartedAt:         formatTime(q.StartedAt),
		UpdatedAt:         formatTime(q.UpdatedAt),
	}
	if q.CompletedAt != nil {
		v.CompletedAt = formatTime(*q.CompletedAt)
	}
	return v
}

func newReleasePromotionView(p hubstore.ReleasePromotion) releasePromotionView {
	v := releasePromotionView{
		PromoID:       p.PromoID,
		HubRepoID:     p.HubRepoID,
		PlanID:        p.PlanID,
		ReleaseTag:    p.ReleaseTag,
		Component:     p.Component,
		CommitSHA:     p.CommitSHA,
		Ring:          p.Ring,
		Status:        p.Status,
		SoakID:        p.SoakID,
		OriginEpic:    p.OriginEpic,
		FixBeadID:     p.FixBeadID,
		FailureReason: p.FailureReason,
		StartedAt:     formatTime(p.StartedAt),
		UpdatedAt:     formatTime(p.UpdatedAt),
	}
	if p.CompletedAt != nil {
		v.CompletedAt = formatTime(*p.CompletedAt)
	}
	return v
}

// ---- release plans ----

// handleReleasePlanList serves GET /api/v1/repos/{repoId}/release-plans.
func (s *Server) handleReleasePlanList(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, "release_plan.list")
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, ok := boundedQueryInt(w, r, "limit", maxListLimit)
	if !ok {
		return
	}
	f := hubstore.ReleasePlanFilter{
		HubRepoID: repo.HubRepoID,
		Component: strings.TrimSpace(q.Get("component")),
		Limit:     int(limit),
	}
	for _, raw := range q["state"] {
		for _, state := range strings.Split(raw, ",") {
			state = strings.TrimSpace(state)
			if state == "" {
				continue
			}
			if !slices.Contains(releasePlanStates, state) {
				writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown release plan state %q", state))
				return
			}
			f.States = append(f.States, state)
		}
	}
	rows, err := st.ListReleasePlans(r.Context(), f)
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	out := struct {
		Plans []releasePlanView `json:"plans"`
	}{Plans: make([]releasePlanView, 0, len(rows))}
	for _, row := range rows {
		out.Plans = append(out.Plans, newReleasePlanView(row))
	}
	writeJSON(w, http.StatusOK, out)
}

type releasePlanRiskPathsRequest struct {
	SoloPrefixes   []string `json:"soloPrefixes"`
	SoloTokens     []string `json:"soloTokens"`
	MigrationFiles []string `json:"migrationFiles"`
	ProtoFiles     []string `json:"protoFiles"`
}

type releasePlanCandidateRequest struct {
	Ref                   string                      `json:"ref"`
	Title                 string                      `json:"title"`
	HeadRef               string                      `json:"headRef"`
	Labels                []string                    `json:"labels"`
	BeadType              string                      `json:"beadType"`
	BeadLabels            []string                    `json:"beadLabels"`
	ChangedFiles          []string                    `json:"changedFiles"`
	DiffLines             int                         `json:"diffLines"`
	PriorEscapes          int                         `json:"priorEscapes"`
	TargetRepos           []string                    `json:"targetRepos"`
	CompanionRepo         string                      `json:"companionRepo"`
	CompanionEpic         string                      `json:"companionEpic"`
	MigrationsContent     string                      `json:"migrationsContent"`
	MainMigrationVersions []int                       `json:"mainMigrationVersions"`
	BaseMigrationVersions []int                       `json:"baseMigrationVersions"`
	RiskPaths             releasePlanRiskPathsRequest `json:"riskPaths"`
	// StagingRequiredFor overrides the plan-level list for this candidate;
	// absent (nil) inherits it.
	StagingRequiredFor []string `json:"stagingRequiredFor"`
}

type releasePlanCreateRequest struct {
	PlanID        string                        `json:"planId"`
	Archetype     string                        `json:"archetype"`
	Component     string                        `json:"component"`
	TargetVersion string                        `json:"targetVersion"`
	MaxRCCycles   int                           `json:"maxRcCycles"`
	Items         []string                      `json:"items"`
	Candidates    []releasePlanCandidateRequest `json:"candidates"`

	// Single-candidate convenience fields (used when Candidates is empty).
	Title                 string                      `json:"title"`
	HeadRef               string                      `json:"headRef"`
	Labels                []string                    `json:"labels"`
	BeadType              string                      `json:"beadType"`
	BeadLabels            []string                    `json:"beadLabels"`
	ChangedFiles          []string                    `json:"changedFiles"`
	DiffLines             int                         `json:"diffLines"`
	PriorEscapes          int                         `json:"priorEscapes"`
	TargetRepos           []string                    `json:"targetRepos"`
	CompanionRepo         string                      `json:"companionRepo"`
	CompanionEpic         string                      `json:"companionEpic"`
	MigrationsContent     string                      `json:"migrationsContent"`
	MainMigrationVersions []int                       `json:"mainMigrationVersions"`
	RiskPaths             releasePlanRiskPathsRequest `json:"riskPaths"`

	// StagingRequiredFor is the repository's [release.pipeline]
	// staging_required_for list as the client resolved it. Absent or null
	// keeps the built-in default triggers; [] never requires staging.
	StagingRequiredFor []string `json:"stagingRequiredFor"`
}

func (c releasePlanCandidateRequest) toCandidate(fallbackMain []int, fallbackPaths releaseplan.RiskPaths, fallbackStaging []string) releaseplan.Candidate {
	mainVers := c.MainMigrationVersions
	if len(mainVers) == 0 {
		mainVers = fallbackMain
	}
	rp := releaseplan.RiskPaths{
		SoloPrefixes:   append(slices.Clone(fallbackPaths.SoloPrefixes), c.RiskPaths.SoloPrefixes...),
		SoloTokens:     append(slices.Clone(fallbackPaths.SoloTokens), c.RiskPaths.SoloTokens...),
		MigrationFiles: append(slices.Clone(fallbackPaths.MigrationFiles), c.RiskPaths.MigrationFiles...),
		ProtoFiles:     append(slices.Clone(fallbackPaths.ProtoFiles), c.RiskPaths.ProtoFiles...),
	}
	staging := c.StagingRequiredFor
	if staging == nil {
		staging = fallbackStaging
	}
	return releaseplan.Candidate{
		Title:                 c.Title,
		HeadRef:               c.HeadRef,
		Labels:                c.Labels,
		BeadType:              c.BeadType,
		BeadLabels:            c.BeadLabels,
		ChangedFiles:          c.ChangedFiles,
		DiffLines:             c.DiffLines,
		PriorEscapes:          c.PriorEscapes,
		TargetRepos:           c.TargetRepos,
		CompanionRepo:         c.CompanionRepo,
		CompanionEpic:         c.CompanionEpic,
		MigrationsContent:     []byte(c.MigrationsContent),
		MainMigrationVersions: mainVers,
		RiskPaths:             rp,
		StagingRequiredFor:    staging,
	}
}

func scorePlanRequest(body releasePlanCreateRequest) (releaseplan.RiskProfile, []releaseplan.MigrationCollision, []releaseplan.MigrationAssignment) {
	topPaths := releaseplan.RiskPaths{
		SoloPrefixes:   body.RiskPaths.SoloPrefixes,
		SoloTokens:     body.RiskPaths.SoloTokens,
		MigrationFiles: body.RiskPaths.MigrationFiles,
		ProtoFiles:     body.RiskPaths.ProtoFiles,
	}
	if len(body.Candidates) == 0 {
		c := releaseplan.Candidate{
			Title:                 body.Title,
			HeadRef:               body.HeadRef,
			Labels:                body.Labels,
			BeadType:              body.BeadType,
			BeadLabels:            body.BeadLabels,
			ChangedFiles:          body.ChangedFiles,
			DiffLines:             body.DiffLines,
			PriorEscapes:          body.PriorEscapes,
			TargetRepos:           body.TargetRepos,
			CompanionRepo:         body.CompanionRepo,
			CompanionEpic:         body.CompanionEpic,
			MigrationsContent:     []byte(body.MigrationsContent),
			MainMigrationVersions: body.MainMigrationVersions,
			RiskPaths:             topPaths,
			StagingRequiredFor:    body.StagingRequiredFor,
		}
		profile := releaseplan.ScoreCandidate(c)
		var collisions []releaseplan.MigrationCollision
		var rebase []releaseplan.MigrationAssignment
		if len(c.MigrationsContent) > 0 {
			if vers, err := releaseplan.DetectMigrationVersions(c.MigrationsContent); err == nil {
				mc := []releaseplan.MigrationCandidate{{Ref: cmp.Or(body.HeadRef, "candidate"), Versions: vers}}
				collisions = releaseplan.CheckMigrationCollisions(body.MainMigrationVersions, mc)
				if len(collisions) > 0 {
					rebase = releaseplan.MigrationRebaseOrder(body.MainMigrationVersions, mc)
				}
			}
		}
		return profile, collisions, rebase
	}

	agg := releaseplan.RiskProfile{Reasons: []string{}, SoloTriggers: []string{}}
	allPatch := true
	seenVersions := map[int]bool{}
	var migCandidates []releaseplan.MigrationCandidate
	var allFiles []string
	for i, candReq := range body.Candidates {
		c := candReq.toCandidate(body.MainMigrationVersions, topPaths, body.StagingRequiredFor)
		allFiles = append(allFiles, c.ChangedFiles...)
		p := releaseplan.ScoreCandidate(c)
		agg.Score += p.Score
		agg.Reasons = append(agg.Reasons, p.Reasons...)
		agg.SoloTriggers = append(agg.SoloTriggers, p.SoloTriggers...)
		if p.RequiresStaging {
			agg.RequiresStaging = true
		}
		if p.CollisionBlocked {
			agg.CollisionBlocked = true
		}
		if p.TrainKind != releaseplan.TrainPatch {
			allPatch = false
		}
		for _, v := range p.MigrationVersions {
			if !seenVersions[v] {
				seenVersions[v] = true
				agg.MigrationVersions = append(agg.MigrationVersions, v)
			}
		}
		if len(c.MigrationsContent) > 0 {
			if vers, err := releaseplan.DetectMigrationVersions(c.MigrationsContent); err == nil {
				ref := cmp.Or(strings.TrimSpace(candReq.Ref), strings.TrimSpace(candReq.HeadRef), fmt.Sprintf("candidate-%d", i+1))
				migCandidates = append(migCandidates, releaseplan.MigrationCandidate{
					Ref:          ref,
					Versions:     vers,
					BaseVersions: candReq.BaseMigrationVersions,
				})
			}
		}
	}
	slices.Sort(agg.MigrationVersions)
	var collisions []releaseplan.MigrationCollision
	var rebase []releaseplan.MigrationAssignment
	if len(migCandidates) > 0 {
		collisions = releaseplan.CheckMigrationCollisions(body.MainMigrationVersions, migCandidates)
		if len(collisions) > 0 {
			agg.CollisionBlocked = true
			rebase = releaseplan.MigrationRebaseOrder(body.MainMigrationVersions, migCandidates)
			if !slices.Contains(agg.SoloTriggers, releaseplan.TriggerCollision) {
				agg.SoloTriggers = append(agg.SoloTriggers, releaseplan.TriggerCollision)
			}
			for _, col := range collisions {
				msg := releaseplan.ReasonMigrationVersionCollision + ": " + col.Detail
				if !slices.Contains(agg.Reasons, msg) {
					agg.Reasons = append(agg.Reasons, msg)
				}
			}
		}
	}
	if len(agg.SoloTriggers) == 0 && agg.Score >= batchSoloScoreThreshold {
		agg.SoloTriggers = append(agg.SoloTriggers, releaseplan.TriggerScore)
	}
	switch {
	case len(agg.SoloTriggers) > 0:
		agg.TrainKind = releaseplan.TrainSolo
		agg.RequiresPlanApproval, agg.RequiresPromoteApproval = true, true
	case allPatch && agg.Score < batchPatchScoreCeiling:
		agg.TrainKind = releaseplan.TrainPatch
	default:
		agg.TrainKind = releaseplan.TrainBatchable
		agg.RequiresPlanApproval = true
	}
	// The batch may be solo (or hit a solo trigger) only in aggregate, so the
	// plan-level list is applied to the aggregate as well as per candidate.
	if releaseplan.StagingRequired(body.StagingRequiredFor, agg.TrainKind, agg.SoloTriggers, allFiles) {
		agg.RequiresStaging = true
	}
	return agg, collisions, rebase
}

// handleReleasePlanCreate serves POST /api/v1/repos/{repoId}/release-plans:
// computes the deterministic risk profile and migration collision check,
// persists the plan, and opens a release-plan-approve card for batchable/solo
// plans.
func (s *Server) handleReleasePlanCreate(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionReleasePlanCreate)
	if !ok {
		return
	}
	if !s.requireReleasePipelineEnabled(w, r, repo, AuditEvent{Repo: repo.HubRepoID, Action: actionReleasePlanCreate}) {
		return
	}
	var body releasePlanCreateRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.PlanID != "" {
		if err := validateReleasePlanID(body.PlanID); err != nil {
			writeError(w, http.StatusBadRequest, "bad-request", err.Error())
			return
		}
		if strings.TrimSpace(body.PlanID) == "" {
			writeError(w, http.StatusBadRequest, "bad-request", "planId must not be blank")
			return
		}
	}
	archetype := cmp.Or(strings.TrimSpace(body.Archetype), hubstore.ReleaseArchetypeVersionedArtifact)
	if !slices.Contains(releasePlanArchetypes, archetype) {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("archetype must be one of %s", strings.Join(releasePlanArchetypes, ", ")))
		return
	}
	maxCycles := body.MaxRCCycles
	if maxCycles == 0 {
		maxCycles = maxReleaseRCCycles
	}
	if maxCycles < 1 || maxCycles > maxReleaseRCCycles {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("maxRcCycles must be in 1..%d", maxReleaseRCCycles))
		return
	}
	profile, collisions, rebase := scorePlanRequest(body)

	// Check for migration version collisions against existing non-terminal
	// plans for this repository.
	if len(profile.MigrationVersions) > 0 {
		existing, err := st.ListReleasePlans(r.Context(), hubstore.ReleasePlanFilter{
			HubRepoID: repo.HubRepoID,
			States:    nonTerminalPlanStates,
		})
		if err != nil {
			s.writeInternal(w, err)
			return
		}
		for _, other := range existing {
			otherVers := decodeIntSlice(other.MigrationVersionsJSON)
			for _, v := range profile.MigrationVersions {
				if slices.Contains(otherVers, v) {
					detail := fmt.Sprintf("plan claims migration version %d already claimed by plan %s", v, other.PlanID)
					collisions = append(collisions, releaseplan.MigrationCollision{
						Code:     releaseplan.ReasonMigrationVersionCollision,
						Ref:      cmp.Or(strings.TrimSpace(body.PlanID), "candidate"),
						Version:  v,
						Conflict: other.PlanID,
						Detail:   detail,
					})
					profile.CollisionBlocked = true
					profile.TrainKind = releaseplan.TrainSolo
					profile.RequiresPlanApproval, profile.RequiresPromoteApproval = true, true
					if releaseplan.StagingRequired(body.StagingRequiredFor, releaseplan.TrainSolo, []string{releaseplan.TriggerCollision}, nil) {
						profile.RequiresStaging = true
					}
				}
			}
		}
	}

	var collisionErr string
	if len(collisions) > 0 {
		parts := make([]string, 0, len(collisions))
		for _, c := range collisions {
			parts = append(parts, c.Detail)
		}
		collisionErr = releaseplan.ReasonMigrationVersionCollision + ": " + strings.Join(parts, "; ")
	} else if profile.CollisionBlocked {
		collisionErr = releaseplan.ReasonMigrationVersionCollision + ": migration version sequence error"
	}

	items := slices.Clone(body.Items)
	if len(items) == 0 {
		for _, c := range body.Candidates {
			if ref := cmp.Or(strings.TrimSpace(c.Ref), strings.TrimSpace(c.HeadRef)); ref != "" {
				items = append(items, ref)
			}
		}
		if len(items) == 0 && strings.TrimSpace(body.HeadRef) != "" {
			items = append(items, strings.TrimSpace(body.HeadRef))
		}
	}

	now := s.auth.now()
	planID := strings.TrimSpace(body.PlanID)
	if planID == "" {
		planID = "plan-" + randomHex(8)
	}
	state := hubstore.ReleasePlanActive
	if profile.RequiresPlanApproval || collisionErr != "" {
		state = hubstore.ReleasePlanAwaitingPlanApproval
	}

	plan := hubstore.ReleasePlan{
		PlanID:                  planID,
		HubRepoID:               repo.HubRepoID,
		Archetype:               archetype,
		Component:               strings.TrimSpace(body.Component),
		TrainKind:               profile.TrainKind,
		State:                   state,
		TargetVersion:           strings.TrimSpace(body.TargetVersion),
		RiskScore:               profile.Score,
		RiskReasonsJSON:         mustJSON(orEmpty(profile.Reasons), "[]"),
		ItemsJSON:               mustJSON(orEmpty(items), "[]"),
		MigrationVersionsJSON:   mustJSON(profile.MigrationVersions, "[]"),
		CollisionError:          collisionErr,
		RequiresPlanApproval:    profile.RequiresPlanApproval,
		RequiresPromoteApproval: profile.RequiresPromoteApproval,
		RequiresStaging:         profile.RequiresStaging,
		MaxRCCycles:             maxCycles,
		CreatedBy:               actor(r),
		CreatedAt:               now,
		UpdatedAt:               now,
	}

	ev := AuditEvent{
		Repo:   repo.HubRepoID,
		Action: actionReleasePlanCreate,
		Target: planID,
		Detail: map[string]any{
			"trainKind":               plan.TrainKind,
			"state":                   plan.State,
			"riskScore":               plan.RiskScore,
			"collisionBlocked":        collisionErr != "",
			"requiresPlanApproval":    plan.RequiresPlanApproval,
			"requiresPromoteApproval": plan.RequiresPromoteApproval,
		},
	}

	own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(hubstore.ReleaseOwner) (bool, error) {
		return true, nil
	})
	if !ok {
		return
	}

	if !s.checkPlanRoute(w, r, ev, withOwner(releaseplan.Request{
		From: releaseplan.PlanNone, Event: releaseplan.EventCreate, To: state, Actor: routeActor(r),
		ApprovalRequired: profile.RequiresPlanApproval || collisionErr != "",
	}, own)) {
		return
	}
	if state == hubstore.ReleasePlanAwaitingPlanApproval {
		plan.PlanApprovalID = releaseplan.PlanApprovalID(repo.HubRepoID, planID)
	}

	created, err := st.PutReleasePlan(r.Context(), plan)
	switch {
	case errors.Is(err, hubstore.ErrReleasePlanExists):
		s.deny(w, r, ev, http.StatusConflict, "release-plan-exists", fmt.Sprintf("release plan %s already exists", planID))
		return
	case err != nil:
		s.failInternal(w, r, ev, err)
		return
	}

	var openedApproval bool
	if state == hubstore.ReleasePlanAwaitingPlanApproval {
		details := releaseplan.PlanApprovalDetails{
			Repo:          repo.HubRepoID,
			PlanID:        planID,
			TrainKind:     plan.TrainKind,
			RiskScore:     plan.RiskScore,
			RiskReasons:   profile.Reasons,
			Component:     plan.Component,
			TargetVersion: plan.TargetVersion,
			Items:         items,
		}
		_, err := st.PutApproval(r.Context(), hubstore.Approval{
			ApprovalID:  plan.PlanApprovalID,
			HubRepoID:   repo.HubRepoID,
			Kind:        releaseplan.PlanApproveKind,
			TargetRef:   planID,
			Summary:     fmt.Sprintf("Approve %s release plan %s (risk %d)", plan.TrainKind, planID, plan.RiskScore),
			DetailsJSON: mustJSON(details, "{}"),
			CreatedAt:   now,
		})
		if err != nil && !errors.Is(err, hubstore.ErrApprovalExists) {
			s.failInternal(w, r, ev, err)
			return
		}
		openedApproval = err == nil
	}

	applyOwnerConflictDetail(&ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	s.publish(ChangeReleasePipeline, repo.HubRepoID)
	if openedApproval {
		s.publish(ChangeApprovals, repo.HubRepoID)
	}
	view := newReleasePlanView(created)
	view.Warnings = own.warnings
	s.succeed(w, r, ev, http.StatusCreated, releasePlanCreateResponse{
		releasePlanView: view,
		Collisions:      collisions,
		RebaseOrder:     rebase,
	})
}

// handleReleasePlanGet serves GET /api/v1/repos/{repoId}/release-plans/{planId}.
func (s *Server) handleReleasePlanGet(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, "release_plan.get")
	if !ok {
		return
	}
	planID := r.PathValue("planId")
	plan, err := st.GetReleasePlan(r.Context(), planID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && plan.HubRepoID != repo.HubRepoID):
		writeError(w, http.StatusNotFound, "release-plan-not-found", "no such release plan: "+planID)
		return
	case err != nil:
		s.writeInternal(w, err)
		return
	}
	quals, err := st.ListReleaseQualifications(r.Context(), hubstore.ReleaseQualificationFilter{
		HubRepoID: repo.HubRepoID,
		PlanID:    plan.PlanID,
	})
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	qViews := make([]releaseQualificationView, 0, len(quals))
	for _, q := range quals {
		qViews = append(qViews, newReleaseQualificationView(q))
	}
	writeJSON(w, http.StatusOK, releasePlanDetailView{
		releasePlanView: newReleasePlanView(plan),
		Qualifications:  qViews,
	})
}

type releasePlanPromoteRequest struct {
	HeadSHA string `json:"headSha"`
	Note    string `json:"note"`
}

// handleReleasePlanPromote serves POST /api/v1/repos/{repoId}/release-plans/{planId}/promote
// (human only): promotes a qualified plan after verifying exact head_sha
// passing or admin-waived attestation.
func (s *Server) handleReleasePlanPromote(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionReleasePlanPromote)
	if !ok {
		return
	}
	planID := r.PathValue("planId")
	if !s.requireReleasePipelineEnabled(w, r, repo, AuditEvent{Repo: repo.HubRepoID, Action: actionReleasePlanPromote, Target: planID}) {
		return
	}
	var body releasePlanPromoteRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if len(body.Note) > maxReleaseReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxReleaseReasonBytes))
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionReleasePlanPromote, Target: planID, Reason: redact.Secrets(body.Note)}
	unlock := s.lockReleaseState(repo.HubRepoID)
	defer unlock()
	plan, err := st.GetReleasePlan(r.Context(), planID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && plan.HubRepoID != repo.HubRepoID):
		s.fail(w, r, ev, http.StatusNotFound, "release-plan-not-found", "no such release plan: "+planID)
		return
	case err != nil:
		s.failInternal(w, r, ev, err)
		return
	}
	// The table admits only plans past plan approval (or auto-admitted patch
	// plans) that are eligible for promotion once attested.
	if !s.checkPlanRoute(w, r, ev, releaseplan.Request{
		From: plan.State, Event: releaseplan.EventPromote, To: hubstore.ReleasePlanPromoting, Actor: routeActor(r),
		ApprovalRequired: plan.RequiresPromoteApproval,
	}) {
		return
	}
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	if rt.ReleaseHold {
		s.deny(w, r, ev, http.StatusConflict, "release-train-blocked", "release_hold is active for "+repo.HubRepoID)
		return
	}
	if plan.CollisionError != "" {
		s.deny(w, r, ev, http.StatusConflict, releasetrain.ReasonMigrationVersionCollision, plan.CollisionError)
		return
	}
	headSHA := strings.ToLower(cmp.Or(strings.TrimSpace(body.HeadSHA), strings.TrimSpace(plan.RCHeadSHA)))
	if headSHA == "" {
		s.deny(w, r, ev, http.StatusConflict, releasetrain.ReasonRCQualificationRequired, "release plan has no RC head_sha to promote")
		return
	}
	qual, err := st.LatestQualificationForSHA(r.Context(), repo.HubRepoID, headSHA, plan.Component)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.deny(w, r, ev, http.StatusConflict, releasetrain.ReasonRCQualificationRequired, fmt.Sprintf("no RC qualification recorded for %s", headSHA))
		return
	case err != nil:
		s.failInternal(w, r, ev, err)
		return
	case !releaseplan.AttestationSatisfied(storeQualToReleasePlan(qual), headSHA):
		s.deny(w, r, ev, http.StatusConflict, releasetrain.ReasonRCQualificationRequired, fmt.Sprintf("RC qualification for %s is %s, not satisfied", headSHA, qual.Status))
		return
	}

	own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(hubstore.ReleaseOwner) (bool, error) {
		return true, nil
	})
	if !ok {
		return
	}

	now := s.auth.now()
	expectedState := plan.State
	expectedApprID := releaseplan.PromoteApprovalID(repo.HubRepoID, plan.PlanID, headSHA)
	prevApprID := plan.PromoteApprovalID
	plan.State = hubstore.ReleasePlanPromoting
	plan.RCHeadSHA = headSHA
	keepPromoteCard := false
	if prevApprID != "" && prevApprID == expectedApprID {
		if card, aerr := st.GetApproval(r.Context(), prevApprID); aerr == nil &&
			(card.Status == hubstore.ApprovalPending || card.Status == hubstore.ApprovalApproved) {
			keepPromoteCard = true
		}
	}
	if !keepPromoteCard {
		plan.PromoteApprovalID = ""
	}
	plan.UpdatedAt = now
	if err := st.UpdateReleasePlanIfState(r.Context(), plan, expectedState); err != nil {
		if errors.Is(err, hubstore.ErrReleasePlanConflict) {
			s.deny(w, r, ev, http.StatusConflict, "invalid-plan-state", fmt.Sprintf("release plan %s changed state concurrently", planID))
			return
		}
		s.failInternal(w, r, ev, err)
		return
	}
	var resolvedApproval bool
	if prevApprID != "" {
		if keepPromoteCard {
			if rerr := st.ResolveApproval(r.Context(), hubstore.ApprovalDecision{
				ApprovalID: prevApprID,
				Status:     hubstore.ApprovalApproved,
				DecidedBy:  actor(r),
				Note:       redact.Secrets(body.Note),
				Now:        now,
			}); rerr == nil {
				resolvedApproval = true
			} else if errors.Is(rerr, hubstore.ErrApprovalNotPending) {
				if card, gerr := st.GetApproval(r.Context(), prevApprID); gerr != nil || card.Status != hubstore.ApprovalApproved {
					plan.PromoteApprovalID = ""
					_ = st.UpdateReleasePlanIfState(r.Context(), plan, hubstore.ReleasePlanPromoting)
				}
			}
		} else if prevApprID != expectedApprID {
			if werr := st.WithdrawApproval(r.Context(), prevApprID, actor(r), "plan promoted directly at "+shortSHA(headSHA), now); werr == nil {
				resolvedApproval = true
			}
		}
	}
	ev.Detail = map[string]any{"headSha": headSHA, "qualId": qual.QualID, "qualStatus": qual.Status}
	applyOwnerConflictDetail(&ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	s.publish(ChangeReleasePipeline, repo.HubRepoID)
	if resolvedApproval {
		s.publish(ChangeApprovals, repo.HubRepoID)
	}
	out := newReleasePlanView(plan)
	out.Warnings = own.warnings
	s.succeed(w, r, ev, http.StatusOK, out)
}

type releasePlanFreezeRequest struct {
	Reason string `json:"reason"`
}

// handleReleasePlanFreeze serves POST /api/v1/repos/{repoId}/release-plans/{planId}/freeze.
func (s *Server) handleReleasePlanFreeze(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionReleasePlanFreeze)
	if !ok {
		return
	}
	planID := r.PathValue("planId")
	if !s.requireReleasePipelineEnabled(w, r, repo, AuditEvent{Repo: repo.HubRepoID, Action: actionReleasePlanFreeze, Target: planID}) {
		return
	}
	var body releasePlanFreezeRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	reason := redact.Secrets(strings.TrimSpace(body.Reason))
	if len(reason) > maxReleaseReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxReleaseReasonBytes))
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionReleasePlanFreeze, Target: planID, Reason: reason}
	unlock := s.lockReleaseState(repo.HubRepoID)
	defer unlock()
	// Manual freeze stops a release and changes nothing deployed, so it is never
	// refused for a supervisor even while an admin owns the release. Audit
	// ownerName, wake the owner's side, and warn a non-owner admin as usual.
	var (
		own         ownerCheckResult
		frozenOwner *hubstore.ReleaseOwner
		ownerLoaded bool
		plan        hubstore.ReleasePlan
	)
	const maxFreezeAttempts = 5
	for attempt := 0; attempt < maxFreezeAttempts; attempt++ {
		var err error
		plan, err = st.GetReleasePlan(r.Context(), planID)
		switch {
		case errors.Is(err, hubstore.ErrNotFound) || (err == nil && plan.HubRepoID != repo.HubRepoID):
			s.fail(w, r, ev, http.StatusNotFound, "release-plan-not-found", "no such release plan: "+planID)
			return
		case err != nil:
			s.failInternal(w, r, ev, err)
			return
		}
		if !s.checkPlanRoute(w, r, ev, releaseplan.Request{
			From: plan.State, Event: releaseplan.EventFreeze, To: hubstore.ReleasePlanFrozen, Actor: routeActor(r),
		}) {
			return
		}
		if !ownerLoaded {
			ownerLoaded = true
			if owner, oerr := st.GetReleaseOwner(r.Context(), repo.HubRepoID); oerr == nil {
				if owner.OwnerRole == RoleAdmin {
					if isReleaseOwner(r.Context(), owner) {
						own = ownerCheckResult{isOwner: true}
					} else {
						frozenOwner = &owner
						if isAdmin(r) {
							own = ownerCheckResult{
								warnings:  []string{"release-owned-by:" + owner.OwnerName},
								conflict:  true,
								ownerName: owner.OwnerName,
							}
						} else {
							ev.Detail = map[string]any{"ownerName": owner.OwnerName}
						}
					}
				}
			} else if !errors.Is(oerr, hubstore.ErrNotFound) {
				s.log.Warn("release owner record unreadable during plan freeze; proceeding", "repo", repo.HubRepoID, "err", oerr)
				if isAdmin(r) {
					own = ownerCheckResult{warnings: []string{"release-owner-unreadable"}}
				}
			}
			applyOwnerConflictDetail(&ev, own)
		}
		expectedState := plan.State
		plan.State = hubstore.ReleasePlanFrozen
		plan.FreezeReason = reason
		plan.WaitingReason = ""
		plan.UpdatedAt = s.auth.now()
		err = st.UpdateReleasePlanIfState(r.Context(), plan, expectedState)
		if err == nil {
			break
		}
		if errors.Is(err, hubstore.ErrReleasePlanConflict) && attempt+1 < maxFreezeAttempts {
			continue
		}
		if errors.Is(err, hubstore.ErrReleasePlanConflict) {
			s.deny(w, r, ev, http.StatusConflict, "invalid-plan-state", fmt.Sprintf("release plan %s changed state concurrently", planID))
			return
		}
		s.failInternal(w, r, ev, err)
		return
	}
	applyOwnerConflictDetail(&ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	s.publish(ChangeReleasePipeline, repo.HubRepoID)
	unlock()
	if frozenOwner != nil {
		s.wakeReleasePlanFrozen(r.Context(), repo, plan, *frozenOwner, actor(r), reason)
	}
	out := newReleasePlanView(plan)
	out.Warnings = own.warnings
	s.succeed(w, r, ev, http.StatusOK, out)
}

// ---- release qualifications ----

// handleReleaseQualificationList serves GET /api/v1/repos/{repoId}/release-qualifications.
func (s *Server) handleReleaseQualificationList(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, "release_qual.list")
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, ok := boundedQueryInt(w, r, "limit", maxListLimit)
	if !ok {
		return
	}
	status := strings.TrimSpace(q.Get("status"))
	if status != "" && !slices.Contains(releaseQualStatuses, status) {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown qualification status %q", status))
		return
	}
	rows, err := st.ListReleaseQualifications(r.Context(), hubstore.ReleaseQualificationFilter{
		HubRepoID: repo.HubRepoID,
		PlanID:    strings.TrimSpace(q.Get("plan_id")),
		HeadSHA:   strings.ToLower(strings.TrimSpace(q.Get("head_sha"))),
		Component: strings.TrimSpace(q.Get("component")),
		Status:    status,
		Limit:     int(limit),
	})
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	out := struct {
		Qualifications []releaseQualificationView `json:"qualifications"`
	}{Qualifications: make([]releaseQualificationView, 0, len(rows))}
	for _, row := range rows {
		out.Qualifications = append(out.Qualifications, newReleaseQualificationView(row))
	}
	writeJSON(w, http.StatusOK, out)
}

type releaseQualRecordRequest struct {
	QualID            string          `json:"qualId"`
	PlanID            string          `json:"planId"`
	HeadSHA           string          `json:"headSha"`
	RCTag             string          `json:"rcTag"`
	Component         string          `json:"component"`
	Cycle             int             `json:"cycle"`
	Status            string          `json:"status"`
	Layer1Status      string          `json:"layer1Status"`
	Layer1DurationMS  int64           `json:"layer1DurationMs"`
	Layer2Status      string          `json:"layer2Status"`
	Layer2DurationMS  int64           `json:"layer2DurationMs"`
	StagingStatus     string          `json:"stagingStatus"`
	GoldenTierAStatus string          `json:"goldenTierAStatus"`
	GoldenTierBStatus string          `json:"goldenTierBStatus"`
	GoldenCostUSD     float64         `json:"goldenCostUsd"`
	Attestation       json.RawMessage `json:"attestation"`
	FiledBeads        []string        `json:"filedBeads"`
}

// handleReleaseQualificationRecord serves POST /api/v1/repos/{repoId}/release-qualifications:
// records or updates an RC qualification and lotan.release.readiness/v1
// attestation, enforces layer duration and cycle caps, supersedes older SHAs,
// and advances any linked release plan.
func (s *Server) handleReleaseQualificationRecord(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionReleaseQualRecord)
	if !ok {
		return
	}
	if !s.requireReleasePipelineEnabled(w, r, repo, AuditEvent{Repo: repo.HubRepoID, Action: actionReleaseQualRecord}) {
		return
	}
	var body releaseQualRecordRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	qualID := strings.TrimSpace(body.QualID)
	if body.QualID != "" {
		if qualID == "" {
			writeError(w, http.StatusBadRequest, "bad-request", "qualId must not be blank")
			return
		}
		if err := validateReleaseID("qualId", qualID); err != nil {
			writeError(w, http.StatusBadRequest, "bad-request", err.Error())
			return
		}
	}

	attJSON := "{}"
	if len(strings.TrimSpace(string(body.Attestation))) > 0 {
		att, err := releaseplan.ParseReadiness(body.Attestation)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad-request", err.Error())
			return
		}
		attJSON = strings.TrimSpace(string(body.Attestation))
		body.HeadSHA = cmp.Or(strings.TrimSpace(body.HeadSHA), att.HeadSHA)
		if !strings.EqualFold(body.HeadSHA, att.HeadSHA) {
			writeError(w, http.StatusBadRequest, "bad-request", "headSha does not match attestation.head_sha")
			return
		}
		body.RCTag = cmp.Or(strings.TrimSpace(body.RCTag), att.RCTag)
		body.PlanID = cmp.Or(strings.TrimSpace(body.PlanID), att.PlanID)
		body.Component = cmp.Or(strings.TrimSpace(body.Component), att.Component)
		if body.Cycle == 0 {
			body.Cycle = att.Cycle
		}
		body.Status = cmp.Or(strings.TrimSpace(body.Status), att.Verdict)
		body.Layer1Status = cmp.Or(strings.TrimSpace(body.Layer1Status), att.Layer1)
		if body.Layer1DurationMS == 0 {
			body.Layer1DurationMS = att.Layer1DurationMS
		}
		body.Layer2Status = cmp.Or(strings.TrimSpace(body.Layer2Status), att.Layer2)
		if body.Layer2DurationMS == 0 {
			body.Layer2DurationMS = att.Layer2DurationMS
		}
		body.StagingStatus = cmp.Or(strings.TrimSpace(body.StagingStatus), att.Staging)
		body.GoldenTierAStatus = cmp.Or(strings.TrimSpace(body.GoldenTierAStatus), att.GoldenTierA)
		body.GoldenTierBStatus = cmp.Or(strings.TrimSpace(body.GoldenTierBStatus), att.GoldenTierB)
		if body.GoldenCostUSD == 0 {
			body.GoldenCostUSD = att.GoldenCostUSD
		}
	}

	rawHeadSHA := strings.TrimSpace(body.HeadSHA)
	if rawHeadSHA == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "headSha is required")
		return
	}
	headSHA, ok := normalizeFullCommitSHA(rawHeadSHA)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad-request", "headSha must be a 40- or 64-character hex commit SHA")
		return
	}
	status := cmp.Or(strings.TrimSpace(body.Status), hubstore.ReleaseQualRunning)
	if status == hubstore.ReleaseQualWaived {
		writeError(w, http.StatusBadRequest, "bad-request", "waived status must be recorded via POST /release-qualifications/{qualId}/waive")
		return
	}
	if status == hubstore.ReleaseQualSuperseded {
		writeError(w, http.StatusBadRequest, "bad-request", "superseded status is set by the server only")
		return
	}
	if !slices.Contains(releaseQualStatuses, status) {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown qualification status %q", status))
		return
	}
	layer1Status := strings.TrimSpace(body.Layer1Status)
	layer2Status := strings.TrimSpace(body.Layer2Status)
	stagingStatus := strings.TrimSpace(body.StagingStatus)
	goldenTierAStatus := strings.TrimSpace(body.GoldenTierAStatus)
	goldenTierBStatus := strings.TrimSpace(body.GoldenTierBStatus)
	for _, check := range []struct {
		field   string
		value   string
		allowed []string
	}{
		{"layer1Status", layer1Status, releaseLayerCheckStatuses},
		{"layer2Status", layer2Status, releaseLayerCheckStatuses},
		{"stagingStatus", stagingStatus, releaseLayerCheckStatuses},
		{"goldenTierAStatus", goldenTierAStatus, releaseGoldenCheckStatuses},
		{"goldenTierBStatus", goldenTierBStatus, releaseGoldenCheckStatuses},
	} {
		if check.value != "" && !slices.Contains(check.allowed, check.value) {
			writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown %s %q", check.field, check.value))
			return
		}
	}
	if body.Layer1DurationMS < 0 || body.Layer1DurationMS > maxReleaseLayer1DurationMS {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("layer1DurationMs must be in 0..%d (20m cap)", maxReleaseLayer1DurationMS))
		return
	}
	if body.Layer2DurationMS < 0 || body.Layer2DurationMS > maxReleaseLayer2DurationMS {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("layer2DurationMs must be in 0..%d (15m cap)", maxReleaseLayer2DurationMS))
		return
	}
	cycle := body.Cycle
	if cycle == 0 {
		cycle = 1
	}
	maxCycles := maxReleaseRCCycles
	var linkedPlan *hubstore.ReleasePlan
	if planID := strings.TrimSpace(body.PlanID); planID != "" {
		p, err := st.GetReleasePlan(r.Context(), planID)
		switch {
		case errors.Is(err, hubstore.ErrNotFound) || (err == nil && p.HubRepoID != repo.HubRepoID):
			writeError(w, http.StatusNotFound, "release-plan-not-found", "no such release plan: "+planID)
			return
		case err != nil:
			s.writeInternal(w, err)
			return
		}
		if p.MaxRCCycles > 0 && p.MaxRCCycles < maxCycles {
			maxCycles = p.MaxRCCycles
		}
		linkedPlan = &p
	}
	if cycle < 1 || cycle > maxCycles {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("cycle must be in 1..%d", maxCycles))
		return
	}

	now := s.auth.now()
	var completedAt *time.Time
	if status == hubstore.ReleaseQualPassed || status == hubstore.ReleaseQualFailed {
		completedAt = &now
	}
	component := strings.TrimSpace(body.Component)
	ev := AuditEvent{
		Repo:   repo.HubRepoID,
		Action: actionReleaseQualRecord,
		Target: headSHA,
		Detail: map[string]any{
			"planId":    strings.TrimSpace(body.PlanID),
			"rcTag":     strings.TrimSpace(body.RCTag),
			"component": component,
			"cycle":     cycle,
			"status":    status,
		},
	}

	unlock := s.lockReleaseState("qual:" + repo.HubRepoID)
	defer unlock()

	// Preserve human waivers: a waived qualification row may only be modified by an admin.
	if !isAdmin(r) {
		if qualID != "" {
			if existing, gerr := st.GetReleaseQualification(r.Context(), qualID); gerr == nil && existing.HubRepoID == repo.HubRepoID &&
				(existing.Status == hubstore.ReleaseQualWaived || existing.WaivedBy != "") {
				s.deny(w, r, ev, http.StatusForbidden, "qualification-waived", "waived qualification can only be changed by an admin")
				return
			} else if gerr != nil && !errors.Is(gerr, hubstore.ErrNotFound) {
				s.failInternal(w, r, ev, gerr)
				return
			}
		}
		existingRows, lerr := st.ListReleaseQualifications(r.Context(), hubstore.ReleaseQualificationFilter{
			HubRepoID: repo.HubRepoID,
			HeadSHA:   headSHA,
			Component: component,
		})
		if lerr != nil {
			s.failInternal(w, r, ev, lerr)
			return
		}
		for _, existing := range existingRows {
			if existing.Component == component && existing.Cycle == cycle &&
				(existing.Status == hubstore.ReleaseQualWaived || existing.WaivedBy != "") {
				s.deny(w, r, ev, http.StatusForbidden, "qualification-waived", "waived qualification can only be changed by an admin")
				return
			}
		}
	}

	if _, err := st.SupersedeOldQualifications(r.Context(), repo.HubRepoID, component, headSHA, now); err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	qual := hubstore.ReleaseQualification{
		QualID:            qualID,
		HubRepoID:         repo.HubRepoID,
		PlanID:            strings.TrimSpace(body.PlanID),
		HeadSHA:           headSHA,
		RCTag:             strings.TrimSpace(body.RCTag),
		Component:         component,
		Cycle:             cycle,
		Status:            status,
		Layer1Status:      layer1Status,
		Layer1DurationMS:  body.Layer1DurationMS,
		Layer2Status:      layer2Status,
		Layer2DurationMS:  body.Layer2DurationMS,
		StagingStatus:     stagingStatus,
		GoldenTierAStatus: goldenTierAStatus,
		GoldenTierBStatus: goldenTierBStatus,
		GoldenCostUSD:     body.GoldenCostUSD,
		AttestationJSON:   attJSON,
		FiledBeadsJSON:    mustJSON(orEmpty(body.FiledBeads), "[]"),
		StartedAt:         now,
		CompletedAt:       completedAt,
		UpdatedAt:         now,
	}
	var (
		saved hubstore.ReleaseQualification
		err   error
	)
	if isAdmin(r) {
		saved, err = st.UpsertReleaseQualificationAdmin(r.Context(), qual)
	} else {
		saved, err = st.UpsertReleaseQualification(r.Context(), qual)
	}
	if err != nil {
		if errors.Is(err, hubstore.ErrReleaseQualConflict) || isUniqueConstraintError(err) {
			s.fail(w, r, ev, http.StatusConflict, "qualification-conflict", "qualification could not be recorded")
			return
		}
		s.failInternal(w, r, ev, err)
		return
	}
	if !isAdmin(r) && (saved.Status == hubstore.ReleaseQualWaived || saved.WaivedBy != "") {
		s.deny(w, r, ev, http.StatusForbidden, "qualification-waived", "waived qualification can only be changed by an admin")
		return
	}
	// An admin waiver holds for its exact head until an admin changes it: a
	// later non-admin row for the same head is recorded but does not shadow the
	// waiver, so it moves no plan.
	waiverHeld := false
	if !isAdmin(r) {
		switch eff, lerr := st.LatestQualificationForSHA(r.Context(), repo.HubRepoID, saved.HeadSHA, saved.Component); {
		case lerr == nil && eff.QualID != saved.QualID && releaseplan.AdminWaived(storeQualToReleasePlan(eff)):
			waiverHeld = true
			if d, ok := ev.Detail.(map[string]any); ok {
				d["waiverHeldBy"] = eff.QualID
			}
		case lerr != nil && !errors.Is(lerr, hubstore.ErrNotFound):
			s.failInternal(w, r, ev, lerr)
			return
		}
	}
	unlock()

	var openedPromoteApproval bool
	if linkedPlan != nil && !waiverHeld {
		openedPromoteApproval = s.applyQualificationToPlan(r.Context(), st, repo.HubRepoID, *linkedPlan, saved, now)
	}

	ev.Target = saved.QualID
	s.publish(ChangeReleasePipeline, repo.HubRepoID)
	if openedPromoteApproval {
		s.publish(ChangeApprovals, repo.HubRepoID)
	}
	s.succeed(w, r, ev, http.StatusCreated, newReleaseQualificationView(saved))
}

func releaseStagingSatisfied(plan hubstore.ReleasePlan, qual hubstore.ReleaseQualification) bool {
	return !plan.RequiresStaging || qual.Status == hubstore.ReleaseQualWaived || qual.StagingStatus == hubstore.ReleaseCheckPassed
}

func (s *Server) applyQualificationToPlan(ctx context.Context, st hubstore.Store, hubRepoID string, plan hubstore.ReleasePlan, saved hubstore.ReleaseQualification, now time.Time) bool {
	if saved.Component != plan.Component {
		return false
	}
	for attempt := 0; attempt < 2; attempt++ {
		if !releasePlanQualifiable(plan.State) {
			return false
		}
		expectedState := plan.State
		next := plan
		next.RCHeadSHA = saved.HeadSHA
		if saved.RCTag != "" {
			next.RCTag = saved.RCTag
		}
		if saved.Cycle > next.RCCyclesUsed {
			next.RCCyclesUsed = saved.Cycle
		}
		next.UpdatedAt = now

		var promoteApproval *hubstore.Approval
		event := releaseplan.EventQualificationRunning
		switch saved.Status {
		case hubstore.ReleaseQualPassed:
			event = releaseplan.EventQualificationPassed
			owner, oerr := releaseAdminOwner(ctx, st, hubRepoID)
			if oerr == nil && owner == nil && strings.HasPrefix(next.WaitingReason, waitingReleaseOwnerPrefix) {
				next.WaitingReason = ""
			}
			if next.RequiresPromoteApproval {
				apprID := releaseplan.PromoteApprovalID(hubRepoID, next.PlanID, saved.HeadSHA)
				reopenForNewHead := next.State == hubstore.ReleasePlanAwaitingPromotionApproval &&
					(planHeadChanged(plan, next) || next.PromoteApprovalID != apprID)
				if next.State == hubstore.ReleasePlanActive || next.State == hubstore.ReleasePlanQualifying ||
					next.State == hubstore.ReleasePlanNeedsHuman || reopenForNewHead {
					next.State = hubstore.ReleasePlanAwaitingPromotionApproval
					next.PromoteApprovalID = apprID
					details := releaseplan.PromoteApprovalDetails{
						Repo:          hubRepoID,
						PlanID:        next.PlanID,
						HeadSHA:       saved.HeadSHA,
						TrainKind:     next.TrainKind,
						RCTag:         saved.RCTag,
						Component:     next.Component,
						TargetVersion: next.TargetVersion,
					}
					promoteApproval = &hubstore.Approval{
						ApprovalID:  apprID,
						HubRepoID:   hubRepoID,
						Kind:        releaseplan.PromoteKind,
						TargetRef:   next.PlanID,
						Summary:     fmt.Sprintf("Promote %s release plan %s at %s", next.TrainKind, next.PlanID, shortSHA(saved.HeadSHA)),
						DetailsJSON: mustJSON(details, "{}"),
						CreatedAt:   now,
					}
				}
				if oerr == nil && owner != nil {
					next.WaitingReason = waitingReleaseOwnerReason(owner.OwnerName)
				}
			} else if next.State == hubstore.ReleasePlanActive || next.State == hubstore.ReleasePlanQualifying {
				if !releaseStagingSatisfied(next, saved) {
					if next.State == hubstore.ReleasePlanActive {
						next.State = hubstore.ReleasePlanQualifying
						event = releaseplan.EventQualificationRunning
					}
					if oerr == nil && owner != nil {
						next.WaitingReason = waitingReleaseOwnerReason(owner.OwnerName)
					}
				} else if oerr != nil {
					s.log.Warn("release owner check failed during qualification record; suppressing auto-advance", "repo", hubRepoID, "plan", next.PlanID, "err", oerr)
				} else if owner != nil {
					next.WaitingReason = waitingReleaseOwnerReason(owner.OwnerName)
				} else {
					next.State = hubstore.ReleasePlanPromoting
					event = releaseplan.EventAutoPromote
				}
			}
		case hubstore.ReleaseQualFailed:
			event = releaseplan.EventQualificationFailed
			if saved.Cycle >= next.MaxRCCycles {
				next.State = hubstore.ReleasePlanNeedsHuman
				event = releaseplan.EventQualificationExhausted
			} else if next.State == hubstore.ReleasePlanQualifying {
				next.State = hubstore.ReleasePlanActive
			}
		case hubstore.ReleaseQualQueued, hubstore.ReleaseQualRunning:
			if next.State == hubstore.ReleasePlanActive {
				next.State = hubstore.ReleasePlanQualifying
			}
		}

		// Recording evidence is the caller's act; moving the plan is the hub's
		// automatic follow-up, so the hub is the actor of the plan transition.
		if _, terr := releaseplan.CheckPlan(releaseplan.Request{
			From: expectedState, Event: event, To: next.State, Actor: releaseplan.ActorHub,
			ApprovalRequired: next.RequiresPromoteApproval, PromoteApprovalRequired: next.RequiresPromoteApproval,
			HeadChanged: planHeadChanged(plan, next),
		}); terr != nil {
			s.log.Info("skipping linked release plan update after qualification", "plan", plan.PlanID, "reason", terr.Error())
			return false
		}
		err := st.UpdateReleasePlanIfState(ctx, next, expectedState)
		if err == nil {
			if promoteApproval != nil {
				if _, perr := st.PutApproval(ctx, *promoteApproval); perr == nil {
					return true
				} else if !errors.Is(perr, hubstore.ErrApprovalExists) {
					s.log.Warn("failed to open release-promote approval card", "plan", next.PlanID, "err", perr)
				}
			}
			return false
		}
		if !errors.Is(err, hubstore.ErrReleasePlanConflict) {
			s.log.Warn("failed to update linked release plan after qualification", "plan", next.PlanID, "err", err)
			return false
		}
		if attempt == 0 {
			refreshed, gerr := st.GetReleasePlan(ctx, plan.PlanID)
			if gerr != nil {
				s.log.Warn("failed to reload linked release plan after state conflict", "plan", plan.PlanID, "err", gerr)
				return false
			}
			if !releasePlanQualifiable(refreshed.State) {
				s.log.Info("skipping linked release plan update after qualification; plan transitioned out of qualifiable state", "plan", plan.PlanID, "from", expectedState, "state", refreshed.State)
				return false
			}
			plan = refreshed
			continue
		}
		s.log.Warn("skipping linked release plan update after qualification due to concurrent state conflict", "plan", plan.PlanID, "expectedState", expectedState)
	}
	return false
}

type releaseQualWaiveRequest struct {
	HeadSHA string `json:"headSha"`
	Reason  string `json:"reason"`
}

// handleReleaseQualificationWaive serves POST /api/v1/repos/{repoId}/release-qualifications/{qualId}/waive
// (human only): records an audited RoleAdmin waiver pinned to head_sha with a
// non-empty reason (<= 1024B).
func (s *Server) handleReleaseQualificationWaive(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionReleaseQualWaive)
	if !ok {
		return
	}
	qualID := r.PathValue("qualId")
	if !s.requireReleasePipelineEnabled(w, r, repo, AuditEvent{Repo: repo.HubRepoID, Action: actionReleaseQualWaive, Target: qualID}) {
		return
	}
	var body releaseQualWaiveRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	reason := redact.Secrets(strings.TrimSpace(body.Reason))
	switch {
	case reason == "":
		writeError(w, http.StatusBadRequest, "bad-request", "reason is required")
		return
	case len(reason) > maxReleaseReasonBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxReleaseReasonBytes))
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionReleaseQualWaive, Target: qualID, Reason: reason}
	unlock := s.lockReleaseState("qual:" + repo.HubRepoID)
	defer unlock()
	q, err := st.GetReleaseQualification(r.Context(), qualID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && q.HubRepoID != repo.HubRepoID):
		s.fail(w, r, ev, http.StatusNotFound, "release-qualification-not-found", "no such release qualification: "+qualID)
		return
	case err != nil:
		s.failInternal(w, r, ev, err)
		return
	}
	if reqSHA := strings.TrimSpace(body.HeadSHA); reqSHA != "" && !strings.EqualFold(reqSHA, q.HeadSHA) {
		s.deny(w, r, ev, http.StatusConflict, "head-mismatch", fmt.Sprintf("qualification %s is pinned to %s, not %s", qualID, q.HeadSHA, reqSHA))
		return
	}
	if q.Status == hubstore.ReleaseQualSuperseded {
		s.deny(w, r, ev, http.StatusConflict, "qualification-superseded", fmt.Sprintf("qualification %s is superseded and cannot be waived", qualID))
		return
	}
	own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(hubstore.ReleaseOwner) (bool, error) {
		return true, nil
	})
	if !ok {
		return
	}
	now := s.auth.now()
	q.Status = hubstore.ReleaseQualWaived
	q.WaivedBy = actor(r)
	q.WaiverRole = releaseplan.WaiverRoleAdmin
	q.WaiverReason = reason
	q.CompletedAt = &now
	q.UpdatedAt = now
	saved, err := st.UpsertReleaseQualificationAdmin(r.Context(), q)
	if err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	ev.Detail = map[string]any{"headSha": saved.HeadSHA, "waivedBy": saved.WaivedBy, "waiverRole": saved.WaiverRole}
	applyOwnerConflictDetail(&ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	s.publish(ChangeReleasePipeline, repo.HubRepoID)
	out := newReleaseQualificationView(saved)
	out.Warnings = own.warnings
	s.succeed(w, r, ev, http.StatusOK, out)
}

// ---- release promotions ----

// handleReleasePromotionList serves GET /api/v1/repos/{repoId}/release-promotions.
func (s *Server) handleReleasePromotionList(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, "release_promo.list")
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, ok := boundedQueryInt(w, r, "limit", maxListLimit)
	if !ok {
		return
	}
	ring := strings.TrimSpace(q.Get("ring"))
	if ring != "" && !slices.Contains(releasePromoRings, ring) {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown promotion ring %q", ring))
		return
	}
	status := strings.TrimSpace(q.Get("status"))
	if status != "" && !slices.Contains(releasePromoStatuses, status) {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown promotion status %q", status))
		return
	}
	rows, err := st.ListReleasePromotions(r.Context(), hubstore.ReleasePromotionFilter{
		HubRepoID:  repo.HubRepoID,
		PlanID:     strings.TrimSpace(q.Get("plan_id")),
		ReleaseTag: strings.TrimSpace(q.Get("release_tag")),
		Component:  strings.TrimSpace(q.Get("component")),
		Ring:       ring,
		Status:     status,
		Limit:      int(limit),
	})
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	out := struct {
		Promotions []releasePromotionView `json:"promotions"`
	}{Promotions: make([]releasePromotionView, 0, len(rows))}
	for _, row := range rows {
		out.Promotions = append(out.Promotions, newReleasePromotionView(row))
	}
	writeJSON(w, http.StatusOK, out)
}

type releasePromoSoakResultRequest struct {
	Result string `json:"result"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// LockReleaseState takes the per-repository release-state lock every
// writer of the release train and plans in this process serializes on, and
// returns its unlock (safe to call more than once). The release controller
// holds it while it reads and rewrites the train row for a run's hold.
func (s *Server) LockReleaseState(hubRepoID string) func() { return s.lockReleaseState(hubRepoID) }

func (s *Server) lockReleaseState(hubRepoID string) func() {
	s.releaseStateMu.Lock()
	if s.releaseStateLocks == nil {
		s.releaseStateLocks = make(map[string]*sync.Mutex)
	}
	mu := s.releaseStateLocks[hubRepoID]
	if mu == nil {
		mu = &sync.Mutex{}
		s.releaseStateLocks[hubRepoID] = mu
	}
	s.releaseStateMu.Unlock()
	mu.Lock()
	var once sync.Once
	return func() { once.Do(mu.Unlock) }
}

// handleReleasePromotionSoakResult serves POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result:
// reports Ring 1 soak healthy (opening Ring 2 and releasing the plan) or
// failed (engaging release_hold + patch-only, freezing queued plans, invoking
// any configured soak-failure callback, and publishing SSE).
func (s *Server) handleReleasePromotionSoakResult(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionReleasePromoSoak)
	if !ok {
		return
	}
	promoID := r.PathValue("promoId")
	if !s.requireReleasePipelineEnabled(w, r, repo, AuditEvent{Repo: repo.HubRepoID, Action: actionReleasePromoSoak, Target: promoID}) {
		return
	}
	var body releasePromoSoakResultRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	verdict := strings.ToLower(strings.TrimSpace(cmp.Or(body.Result, body.Status)))
	if verdict != "healthy" && verdict != "failed" {
		writeError(w, http.StatusBadRequest, "bad-request", "result must be healthy or failed")
		return
	}
	reason := redact.Secrets(strings.TrimSpace(body.Reason))
	if len(reason) > maxReleaseReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxReleaseReasonBytes))
		return
	}

	action := actionReleasePromoSoak
	if verdict == "failed" {
		action = actionReleasePromoSoakFailed
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: action, Target: promoID, Reason: reason}
	if s.releaseControlEnabled(repo) {
		// Only the hub's own soak measurement records a soak result for a
		// repository under release control: nobody can pass a soak here,
		// and a failure is reported on the release run, which rolls back
		// and freezes. A failure recorded here would set a hold and freeze
		// the run's own plan while the run went on soaking.
		s.deny(w, r, ev, http.StatusForbidden, "release-control-soak",
			"release control measures the soak of "+repo.HubRepoID+"; only the hub records its result (extend or fail the run's soak at POST .../release-runs/{runId}/soak instead)")
		return
	}

	unlock := s.lockReleaseState(repo.HubRepoID)
	defer unlock()

	promo, err := st.GetReleasePromotion(r.Context(), promoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && promo.HubRepoID != repo.HubRepoID):
		s.fail(w, r, ev, http.StatusNotFound, "release-promotion-not-found", "no such release promotion: "+promoID)
		return
	case err != nil:
		s.failInternal(w, r, ev, err)
		return
	}

	now := s.auth.now()
	if verdict == "healthy" {
		if promo.Ring != hubstore.ReleaseRing1ProdSoak {
			s.deny(w, r, ev, http.StatusConflict, "release-promotion-conflict",
				fmt.Sprintf("release promotion %s is on ring %s, not %s", promo.PromoID, promo.Ring, hubstore.ReleaseRing1ProdSoak))
			return
		}
		if promo.Status == hubstore.ReleasePromoHealthy {
			var ring2View *releasePromotionView
			ring2ID := promo.PromoID + "-ring2"
			switch ring2, rerr := st.GetReleasePromotion(r.Context(), ring2ID); {
			case rerr == nil && ring2.HubRepoID != repo.HubRepoID:
				s.deny(w, r, ev, http.StatusConflict, "release-promotion-conflict",
					fmt.Sprintf("ring2 promotion id %s belongs to another repository", ring2ID))
				return
			case rerr == nil:
				v := newReleasePromotionView(ring2)
				ring2View = &v
			case !errors.Is(rerr, hubstore.ErrNotFound):
				s.failInternal(w, r, ev, rerr)
				return
			}
			own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(hubstore.ReleaseOwner) (bool, error) {
				return true, nil
			})
			if !ok {
				return
			}
			if !s.checkPromoRoute(w, r, ev, withOwner(releaseplan.Request{
				From: promo.Status, Event: releaseplan.EventPromoHealthy, To: hubstore.ReleasePromoHealthy, Actor: routeActor(r),
			}, own)) {
				return
			}
			ev.Detail = map[string]any{"result": "healthy", "ring": promo.Ring, "releaseTag": promo.ReleaseTag, "idempotent": true}
			applyOwnerConflictDetail(&ev, own)
			s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
			resp := map[string]any{
				"promotion": newReleasePromotionView(promo),
				"ring2":     ring2View,
			}
			if len(own.warnings) > 0 {
				resp["warnings"] = own.warnings
			}
			s.succeed(w, r, ev, http.StatusOK, resp)
			return
		}
		if promo.Status != hubstore.ReleasePromoSoaking && promo.Status != hubstore.ReleasePromoDeploying {
			s.deny(w, r, ev, http.StatusConflict, "release-promotion-conflict",
				fmt.Sprintf("release promotion %s cannot be marked healthy from status %s", promo.PromoID, promo.Status))
			return
		}
		current, cerr := IsCurrentRing1(r.Context(), st, promo)
		if cerr != nil {
			s.failInternal(w, r, ev, cerr)
			return
		}
		rt, rterr := releaseTrain(r.Context(), st, repo.HubRepoID)
		if rterr != nil {
			s.failInternal(w, r, ev, rterr)
			return
		}
		if rt.ReleaseHold {
			s.deny(w, r, ev, http.StatusConflict, "release-train-blocked", "release_hold is active for "+repo.HubRepoID)
			return
		}
		var linkedPlan *hubstore.ReleasePlan
		if promo.PlanID != "" {
			plan, perr := st.GetReleasePlan(r.Context(), promo.PlanID)
			switch {
			case errors.Is(perr, hubstore.ErrNotFound):
				// Plan not found; proceed without mutating a plan.
			case perr != nil:
				s.failInternal(w, r, ev, perr)
				return
			case plan.HubRepoID == repo.HubRepoID:
				switch plan.State {
				case hubstore.ReleasePlanPromoting, hubstore.ReleasePlanSoaking:
					linkedPlan = &plan
				case hubstore.ReleasePlanReleased:
					// Idempotent retry after a prior call released the plan but
					// failed before the Ring 1 promotion was saved healthy; skip
					// the plan write.
				default:
					s.deny(w, r, ev, http.StatusConflict, "invalid-plan-state",
						fmt.Sprintf("release plan %s is %s and cannot be released", plan.PlanID, plan.State))
					return
				}
			}
		}
		ring2ID := promo.PromoID + "-ring2"
		var existingRing2 *hubstore.ReleasePromotion
		switch r2, rerr := st.GetReleasePromotion(r.Context(), ring2ID); {
		case rerr == nil && r2.HubRepoID != repo.HubRepoID:
			s.deny(w, r, ev, http.StatusConflict, "release-promotion-conflict",
				fmt.Sprintf("ring2 promotion id %s belongs to another repository", ring2ID))
			return
		case rerr == nil:
			existingRing2 = &r2
		case !errors.Is(rerr, hubstore.ErrNotFound):
			s.failInternal(w, r, ev, rerr)
			return
		}
		own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(hubstore.ReleaseOwner) (bool, error) {
			return true, nil
		})
		if !ok {
			return
		}
		if !s.checkPromoRoute(w, r, ev, withOwner(releaseplan.Request{
			From: promo.Status, Event: releaseplan.EventPromoHealthy, To: hubstore.ReleasePromoHealthy, Actor: routeActor(r),
			Current: current,
		}, own)) {
			return
		}
		if linkedPlan != nil && !s.checkPlanRoute(w, r, ev, withOwner(releaseplan.Request{
			From: linkedPlan.State, Event: releaseplan.EventSoakHealthy, To: hubstore.ReleasePlanReleased, Actor: routeActor(r),
		}, own)) {
			return
		}
		if existingRing2 == nil && !s.checkPromoRoute(w, r, ev, releaseplan.Request{
			From: releaseplan.PromoNone, Event: releaseplan.EventPromoOpen, To: hubstore.ReleasePromoPending, Actor: routeActor(r),
		}) {
			return
		}
		if linkedPlan != nil {
			expectedState := linkedPlan.State
			linkedPlan.State = hubstore.ReleasePlanReleased
			linkedPlan.UpdatedAt = now
			if uerr := st.UpdateReleasePlanIfState(r.Context(), *linkedPlan, expectedState); uerr != nil {
				if errors.Is(uerr, hubstore.ErrReleasePlanConflict) {
					s.deny(w, r, ev, http.StatusConflict, "invalid-plan-state",
						fmt.Sprintf("release plan %s changed state concurrently", linkedPlan.PlanID))
					return
				}
				s.failInternal(w, r, ev, uerr)
				return
			}
		}
		promo.Status = hubstore.ReleasePromoHealthy
		promo.CompletedAt = &now
		promo.UpdatedAt = now
		saved, err := st.UpsertReleasePromotion(r.Context(), promo)
		if err != nil {
			s.failInternal(w, r, ev, err)
			return
		}
		var ring2View *releasePromotionView
		if existingRing2 != nil {
			v := newReleasePromotionView(*existingRing2)
			ring2View = &v
		} else {
			ring2, uerr := st.UpsertReleasePromotion(r.Context(), hubstore.ReleasePromotion{
				PromoID:    ring2ID,
				HubRepoID:  repo.HubRepoID,
				PlanID:     saved.PlanID,
				ReleaseTag: saved.ReleaseTag,
				Component:  saved.Component,
				CommitSHA:  saved.CommitSHA,
				Ring:       hubstore.ReleaseRing2Fleet,
				Status:     hubstore.ReleasePromoPending,
				OriginEpic: saved.OriginEpic,
				StartedAt:  now,
				UpdatedAt:  now,
			})
			if uerr != nil {
				s.failInternal(w, r, ev, uerr)
				return
			}
			v := newReleasePromotionView(ring2)
			ring2View = &v
		}
		ev.Detail = map[string]any{"result": "healthy", "ring": saved.Ring, "releaseTag": saved.ReleaseTag}
		applyOwnerConflictDetail(&ev, own)
		s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
		s.publish(ChangeReleasePipeline, repo.HubRepoID)
		resp := map[string]any{
			"promotion": newReleasePromotionView(saved),
			"ring2":     ring2View,
		}
		if len(own.warnings) > 0 {
			resp["warnings"] = own.warnings
		}
		s.succeed(w, r, ev, http.StatusOK, resp)
		return
	}

	// Soak failed: engage release_hold + patch-only, freeze queued plans, and
	// invoke any host-side rollback/fix-bead callback for Ring 1 promotions.
	alreadyFailed := promo.Status == hubstore.ReleasePromoRolledBack ||
		promo.Status == hubstore.ReleasePromoRollbackFailed ||
		(promo.Status == hubstore.ReleasePromoFrozen && promo.FailureReason != "")
	failReason := cmp.Or(reason, "soak failed")
	current, cerr := IsCurrentRing1(r.Context(), st, promo)
	if cerr != nil {
		s.failInternal(w, r, ev, cerr)
		return
	}
	fromStatus := promo.Status
	nextPromo := promo
	if !alreadyFailed {
		nextPromo.Status = hubstore.ReleasePromoFrozen
		nextPromo.FailureReason = failReason
		nextPromo.CompletedAt = &now
	}
	nextPromo.UpdatedAt = now
	rollbackRan := false
	if s.opts.OnReleaseSoakFailure != nil && promo.Ring == hubstore.ReleaseRing1ProdSoak {
		// The hub's soak-failure handler runs any due rollback and reports
		// its outcome. A rollback is due only for the current Ring 1
		// promotion while it is deploying or soaking: then every outcome that
		// does not report a restored runtime (a handler error, an outcome the
		// table does not admit) is rollback_failed. When no rollback is due
		// the promotion is never rollback_failed.
		rollbackDue := !alreadyFailed && current &&
			(fromStatus == hubstore.ReleasePromoSoaking || fromStatus == hubstore.ReleasePromoDeploying)
		res, cbErr := s.opts.OnReleaseSoakFailure(r.Context(), repo, promo, failReason)
		outcome := ""
		if cbErr != nil {
			s.log.Error("release soak failure callback failed", "repo", repo.HubRepoID, "promo", promo.PromoID, "err", cbErr)
		} else {
			outcome = res.Status
			if res.FixBeadID != "" {
				nextPromo.FixBeadID = res.FixBeadID
			}
		}
		if outcome == "" {
			if after, gerr := st.GetReleasePromotion(r.Context(), promo.PromoID); gerr == nil && after.HubRepoID == repo.HubRepoID &&
				after.Status != fromStatus {
				outcome = after.Status
				nextPromo.FixBeadID = cmp.Or(nextPromo.FixBeadID, after.FixBeadID)
			}
		}
		if !alreadyFailed {
			switch {
			case outcome == hubstore.ReleasePromoRolledBack && rollbackDue:
				nextPromo.Status, rollbackRan = outcome, true
			case outcome == hubstore.ReleasePromoFrozen:
				nextPromo.Status = outcome
			case rollbackDue:
				nextPromo.Status = hubstore.ReleasePromoRollbackFailed
			}
		}
	}
	if s.opts.OnReleaseSoakFailure == nil && promo.Ring == hubstore.ReleaseRing1ProdSoak && !alreadyFailed && current &&
		(fromStatus == hubstore.ReleasePromoSoaking || fromStatus == hubstore.ReleasePromoDeploying) {
		// A rollback is due but no rollback handler is configured: the
		// runtime was not restored.
		nextPromo.Status = hubstore.ReleasePromoRollbackFailed
	}
	if !s.checkPromoRoute(w, r, ev, releaseplan.Request{
		From: fromStatus, Event: releaseplan.EventPromoSoakFailed, To: nextPromo.Status, Actor: routeActor(r),
		Current: current, RollbackRan: rollbackRan,
	}) {
		return
	}
	saved, err := st.UpsertReleasePromotion(r.Context(), nextPromo)
	if err != nil {
		s.failInternal(w, r, ev, err)
		return
	}

	holdReason := fmt.Sprintf("soak failure on %s: %s", saved.ReleaseTag, saved.FailureReason)
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	rt.ReleaseHold = true
	rt.Mode = hubstore.ModePatchOnly
	rt.HoldReason = holdReason
	rt.UpdatedBy = actor(r)
	rt.UpdatedAt = now
	if err := st.UpsertReleaseTrain(r.Context(), rt); err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	frozenCount, err := FreezeQueuedPlans(r.Context(), st, repo.HubRepoID, holdReason, routeActor(r), now)
	if err != nil {
		s.failInternal(w, r, ev, err)
		return
	}

	ev.Detail = map[string]any{
		"result":      "failed",
		"ring":        saved.Ring,
		"releaseTag":  saved.ReleaseTag,
		"status":      saved.Status,
		"frozenPlans": frozenCount,
		"fixBeadId":   saved.FixBeadID,
	}
	s.publish(ChangeReleasePipeline, repo.HubRepoID)
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	// release_hold takes a blanket deploy grant out of effect: tell the
	// dashboard and the repository's workers now.
	s.DeployHoldChanged(context.WithoutCancel(r.Context()), repo.HubRepoID)
	s.succeed(w, r, ev, http.StatusOK, map[string]any{
		"promotion":   newReleasePromotionView(saved),
		"frozenPlans": frozenCount,
		"releaseHold": true,
		"mode":        rt.Mode,
		"holdReason":  holdReason,
		"fixBeadId":   saved.FixBeadID,
	})
}

// ---- approval decision pre-checks ----

// checkControlledPlanApproval asks the release plan source whether plan's
// contents may be approved (release control design §2): a plan with an
// undeclared coupling or an unknown operator target or host setting is
// refused 409 naming it, and the card stays pending. A hub with release
// control but no plan checker refuses 503.
func (s *Server) checkControlledPlanApproval(w http.ResponseWriter, r *http.Request, st hubstore.Store, repo hubstore.Repo, plan hubstore.ReleasePlan, ev AuditEvent) bool {
	checker, ok := s.opts.ReleasePlans.(ReleasePlanApprovalChecker)
	if !ok {
		// Fail closed: with release control on, a plan is approved only
		// after the controller checked its contents.
		s.fail(w, r, ev, http.StatusServiceUnavailable, "unavailable",
			"release control is enabled for "+repo.HubRepoID+" but no release plan checker is configured on this hub")
		return false
	}
	err := checker.CheckPlanApproval(r.Context(), repo, plan)
	if err == nil {
		return true
	}
	var refused *releasecontrol.Error
	if errors.As(err, &refused) {
		ev.Detail = map[string]any{"planId": plan.PlanID, "item": refused.Item}
		s.deny(w, r, ev, http.StatusConflict, refused.Code, refused.Error())
		return false
	}
	s.failInternal(w, r, ev, err)
	return false
}

// decideReleasePlanApproval executes a human decision on a release-plan-approve
// card. On approve, all pre-checks (payload integrity, zero collision, no
// release_hold, valid plan state) run before ResolveApproval so any 409 leaves
// the card pending. On success the plan becomes active and the capability
// window opens if needed.
func (s *Server) decideReleasePlanApproval(w http.ResponseWriter, r *http.Request, st hubstore.Store, a hubstore.Approval, status, note string, decideEv AuditEvent) {
	if a.Status != hubstore.ApprovalPending {
		s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already %s", a.ApprovalID, a.Status))
		return
	}
	repo, rerr := st.GetRepo(r.Context(), a.HubRepoID)
	if rerr != nil {
		repo = hubstore.Repo{HubRepoID: a.HubRepoID}
	}
	details, err := releaseplan.ParsePlanApprovalDetails(a.DetailsJSON)
	unlock := s.lockReleaseState(a.HubRepoID)
	defer unlock()
	if status == hubstore.ApprovalApproved {
		if !s.requireReleasePipelineEnabled(w, r, repo, decideEv) {
			return
		}
		if err != nil {
			s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch", err.Error())
			return
		}
		if !strings.EqualFold(details.Repo, a.HubRepoID) {
			s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch",
				fmt.Sprintf("approval %s repo %q does not match card %q", a.ApprovalID, details.Repo, a.HubRepoID))
			return
		}
		plan, perr := st.GetReleasePlan(r.Context(), details.PlanID)
		switch {
		case errors.Is(perr, hubstore.ErrNotFound) || (perr == nil && plan.HubRepoID != a.HubRepoID):
			s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch", "no such release plan: "+details.PlanID)
			return
		case perr != nil:
			s.failInternal(w, r, decideEv, perr)
			return
		}
		if plan.CollisionError != "" {
			s.deny(w, r, decideEv, http.StatusConflict, releasetrain.ReasonMigrationVersionCollision, plan.CollisionError)
			return
		}
		rt, rterr := releaseTrain(r.Context(), st, a.HubRepoID)
		if rterr != nil {
			s.failInternal(w, r, decideEv, rterr)
			return
		}
		if rt.ReleaseHold {
			s.deny(w, r, decideEv, http.StatusConflict, "release-train-blocked", "release_hold is active for "+a.HubRepoID)
			return
		}
		if !s.checkPlanRoute(w, r, decideEv, releaseplan.Request{
			From: plan.State, Event: releaseplan.EventApprovePlan, To: hubstore.ReleasePlanActive, Actor: releaseplan.ActorAdmin,
			ApprovalRequired: true,
		}) {
			return
		}
		own, ok := s.checkReleaseOwner(w, r, st, hubstore.Repo{HubRepoID: a.HubRepoID}, &decideEv, func(hubstore.ReleaseOwner) (bool, error) {
			return true, nil
		})
		if !ok {
			return
		}
		controlled := s.releaseControlEnabled(repo)
		if controlled && !s.checkControlledPlanApproval(w, r, st, repo, plan, decideEv) {
			return
		}

		now := s.auth.now()
		err = st.ResolveApproval(r.Context(), hubstore.ApprovalDecision{
			ApprovalID: a.ApprovalID, Status: status, DecidedBy: actor(r), Note: note, Now: now,
		})
		switch {
		case errors.Is(err, hubstore.ErrApprovalNotPending):
			s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already decided", a.ApprovalID))
			return
		case err != nil:
			s.failInternal(w, r, decideEv, err)
			return
		}
		expectedState := plan.State
		plan.State = hubstore.ReleasePlanActive
		plan.UpdatedAt = now
		if _, terr := releaseplan.CheckPlan(releaseplan.Request{
			From: expectedState, Event: releaseplan.EventApprovePlan, To: plan.State, Actor: releaseplan.ActorAdmin,
			Owned: own.isOwner || own.conflict, IsOwner: own.isOwner, ApprovalRequired: true,
		}); terr != nil {
			s.denyTransition(w, r, decideEv, terr)
			return
		}
		if uerr := st.UpdateReleasePlanIfState(r.Context(), plan, expectedState); uerr != nil {
			if errors.Is(uerr, hubstore.ErrReleasePlanConflict) {
				s.deny(w, r, decideEv, http.StatusConflict, "invalid-plan-state", fmt.Sprintf("release plan %s changed state concurrently", plan.PlanID))
				return
			}
			s.failInternal(w, r, decideEv, fmt.Errorf("approved, but release plan did not transition: "+"%w", uerr))
			return
		}
		// Under release control the approved plan itself authorizes its
		// capability pull requests: the train stays in patch-only.
		if !controlled && rt.Mode != hubstore.ModeAcceptingCapabilities {
			if _, werr := s.openWindow(r.Context(), st, rt, actor(r), note); werr != nil {
				s.failInternal(w, r, decideEv, fmt.Errorf("approved, but capability window did not open: "+"%w", werr))
				return
			}
		}
		if decided, gerr := st.GetApproval(r.Context(), a.ApprovalID); gerr == nil {
			a = decided
		}
		applyOwnerConflictDetail(&decideEv, own)
		s.touchOwnerIfNeeded(r.Context(), st, a.HubRepoID, own)
		s.publish(ChangeReleasePipeline, a.HubRepoID)
		s.publish(ChangeApprovals, a.HubRepoID)
		unlock()
		s.approvalDecided(r.Context(), a)
		out := newApprovalView(a)
		out.Warnings = own.warnings
		s.succeed(w, r, decideEv, http.StatusOK, out)
		return
	}

	// Rejecting a release-plan-approve card cancels the awaiting plan.
	now := s.auth.now()
	if rerr := st.ResolveApproval(r.Context(), hubstore.ApprovalDecision{
		ApprovalID: a.ApprovalID, Status: status, DecidedBy: actor(r), Note: note, Now: now,
	}); rerr != nil {
		if errors.Is(rerr, hubstore.ErrApprovalNotPending) {
			s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already decided", a.ApprovalID))
			return
		}
		s.failInternal(w, r, decideEv, rerr)
		return
	}
	if s.releasePipelineEnabled(repo) && err == nil && details.PlanID != "" {
		if plan, perr := st.GetReleasePlan(r.Context(), details.PlanID); perr == nil && plan.HubRepoID == a.HubRepoID &&
			releasePlanTransitionAllowed(releaseplan.Request{
				From: plan.State, Event: releaseplan.EventRejectPlan, To: hubstore.ReleasePlanCancelled, Actor: releaseplan.ActorAdmin,
			}) {
			expectedState := plan.State
			plan.State = hubstore.ReleasePlanCancelled
			plan.UpdatedAt = now
			if uerr := st.UpdateReleasePlanIfState(r.Context(), plan, expectedState); uerr == nil {
				s.publish(ChangeReleasePipeline, a.HubRepoID)
			}
		}
	}
	if decided, gerr := st.GetApproval(r.Context(), a.ApprovalID); gerr == nil {
		a = decided
	}
	s.publish(ChangeApprovals, a.HubRepoID)
	unlock()
	s.approvalDecided(r.Context(), a)
	s.succeed(w, r, decideEv, http.StatusOK, newApprovalView(a))
}

// decideReleasePromoteApproval executes a human approval of a release-promote
// card. All pre-checks (payload integrity, valid plan state, no release_hold,
// zero collision, exact head_sha AttestationSatisfied) run before
// ResolveApproval so any 409 leaves the card pending.
func (s *Server) decideReleasePromoteApproval(w http.ResponseWriter, r *http.Request, st hubstore.Store, a hubstore.Approval, note string, decideEv AuditEvent) {
	if a.Status != hubstore.ApprovalPending {
		s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already %s", a.ApprovalID, a.Status))
		return
	}
	repo, rerr := st.GetRepo(r.Context(), a.HubRepoID)
	if rerr != nil {
		repo = hubstore.Repo{HubRepoID: a.HubRepoID}
	}
	if !s.requireReleasePipelineEnabled(w, r, repo, decideEv) {
		return
	}
	details, err := releaseplan.ParsePromoteApprovalDetails(a.DetailsJSON)
	if err != nil {
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch", err.Error())
		return
	}
	if !strings.EqualFold(details.Repo, a.HubRepoID) {
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch",
			fmt.Sprintf("approval %s repo %q does not match card %q", a.ApprovalID, details.Repo, a.HubRepoID))
		return
	}
	unlock := s.lockReleaseState(a.HubRepoID)
	defer unlock()
	plan, err := st.GetReleasePlan(r.Context(), details.PlanID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && plan.HubRepoID != a.HubRepoID):
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch", "no such release plan: "+details.PlanID)
		return
	case err != nil:
		s.failInternal(w, r, decideEv, err)
		return
	}
	// A card for a head the plan no longer carries is stale whatever state the
	// plan is in: it answers head-mismatch before any state refusal.
	if planHead := strings.TrimSpace(plan.RCHeadSHA); planHead != "" && !strings.EqualFold(strings.TrimSpace(details.HeadSHA), planHead) {
		s.deny(w, r, decideEv, http.StatusConflict, releaseplan.CodeHeadMismatch,
			fmt.Sprintf("approved head %s is not the plan's head %s", details.HeadSHA, plan.RCHeadSHA))
		return
	}
	if plan.State != hubstore.ReleasePlanAwaitingPromotionApproval {
		s.deny(w, r, decideEv, http.StatusConflict, "invalid-plan-state", fmt.Sprintf("release plan %s is in state %s", plan.PlanID, plan.State))
		return
	}
	if plan.CollisionError != "" {
		s.deny(w, r, decideEv, http.StatusConflict, releasetrain.ReasonMigrationVersionCollision, plan.CollisionError)
		return
	}
	rt, err := releaseTrain(r.Context(), st, a.HubRepoID)
	if err != nil {
		s.failInternal(w, r, decideEv, err)
		return
	}
	if rt.ReleaseHold {
		s.deny(w, r, decideEv, http.StatusConflict, "release-train-blocked", "release_hold is active for "+a.HubRepoID)
		return
	}
	// The card is valid for exactly the head on it: a plan whose RC head moved
	// since needs a new qualification and a new approval. This check runs
	// before the qualification lookup so a stale card answers head-mismatch.
	if !s.checkPlanRoute(w, r, decideEv, releaseplan.Request{
		From: plan.State, Event: releaseplan.EventApprovePromote, To: hubstore.ReleasePlanPromoting, Actor: releaseplan.ActorAdmin,
		ApprovalRequired: true, CardHeadSHA: details.HeadSHA, PlanHeadSHA: plan.RCHeadSHA,
	}) {
		return
	}
	component := cmp.Or(details.Component, plan.Component)
	headSHA := strings.ToLower(strings.TrimSpace(details.HeadSHA))
	qual, err := st.LatestQualificationForSHA(r.Context(), a.HubRepoID, headSHA, component)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.deny(w, r, decideEv, http.StatusConflict, releasetrain.ReasonRCQualificationRequired, fmt.Sprintf("no RC qualification recorded for %s", headSHA))
		return
	case err != nil:
		s.failInternal(w, r, decideEv, err)
		return
	case !releaseplan.AttestationSatisfied(storeQualToReleasePlan(qual), headSHA):
		s.deny(w, r, decideEv, http.StatusConflict, releasetrain.ReasonRCQualificationRequired, fmt.Sprintf("RC qualification for %s is %s, not satisfied", headSHA, qual.Status))
		return
	}
	own, ok := s.checkReleaseOwner(w, r, st, hubstore.Repo{HubRepoID: a.HubRepoID}, &decideEv, func(hubstore.ReleaseOwner) (bool, error) {
		return true, nil
	})
	if !ok {
		return
	}

	now := s.auth.now()
	err = st.ResolveApproval(r.Context(), hubstore.ApprovalDecision{
		ApprovalID: a.ApprovalID, Status: hubstore.ApprovalApproved, DecidedBy: actor(r), Note: note, Now: now,
	})
	switch {
	case errors.Is(err, hubstore.ErrApprovalNotPending):
		s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already decided", a.ApprovalID))
		return
	case err != nil:
		s.failInternal(w, r, decideEv, err)
		return
	}
	expectedState := plan.State
	plan.State = hubstore.ReleasePlanPromoting
	plan.RCHeadSHA = headSHA
	plan.PromoteApprovalID = a.ApprovalID
	plan.UpdatedAt = now
	if uerr := st.UpdateReleasePlanIfState(r.Context(), plan, expectedState); uerr != nil {
		if errors.Is(uerr, hubstore.ErrReleasePlanConflict) {
			s.deny(w, r, decideEv, http.StatusConflict, "invalid-plan-state", fmt.Sprintf("release plan %s changed state concurrently", plan.PlanID))
			return
		}
		s.failInternal(w, r, decideEv, fmt.Errorf("approved, but release plan did not transition: "+"%w", uerr))
		return
	}
	if decided, gerr := st.GetApproval(r.Context(), a.ApprovalID); gerr == nil {
		a = decided
	}
	applyOwnerConflictDetail(&decideEv, own)
	s.touchOwnerIfNeeded(r.Context(), st, a.HubRepoID, own)
	s.publish(ChangeReleasePipeline, a.HubRepoID)
	s.publish(ChangeApprovals, a.HubRepoID)
	unlock()
	s.approvalDecided(r.Context(), a)
	out := newApprovalView(a)
	out.Warnings = own.warnings
	s.succeed(w, r, decideEv, http.StatusOK, out)
}

// decideReleasePromoteReject executes a human rejection of a release-promote
// card. It only resolves the card: the plan's move to needs_human is the
// table's reject_promote transition, which the release-pipeline manager
// applies (as the hub acting on the person's decision) to the plan whose head
// is the card's head, so a stale card moves no plan. A storage failure
// answers 500 "internal error" without the storage text.
func (s *Server) decideReleasePromoteReject(w http.ResponseWriter, r *http.Request, st hubstore.Store, a hubstore.Approval, note string, decideEv AuditEvent) {
	if a.Status != hubstore.ApprovalPending {
		s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already %s", a.ApprovalID, a.Status))
		return
	}
	unlock := s.lockReleaseState(a.HubRepoID)
	defer unlock()
	if err := st.ResolveApproval(r.Context(), hubstore.ApprovalDecision{
		ApprovalID: a.ApprovalID, Status: hubstore.ApprovalRejected, DecidedBy: actor(r), Note: note, Now: s.auth.now(),
	}); err != nil {
		if errors.Is(err, hubstore.ErrApprovalNotPending) {
			s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already decided", a.ApprovalID))
			return
		}
		s.failInternal(w, r, decideEv, err)
		return
	}
	if decided, gerr := st.GetApproval(r.Context(), a.ApprovalID); gerr == nil {
		a = decided
	}
	s.publish(ChangeApprovals, a.HubRepoID)
	unlock()
	s.approvalDecided(r.Context(), a)
	s.succeed(w, r, decideEv, http.StatusOK, newApprovalView(a))
}

// ReleasePRContentForge reads the base branch head, changed files, and
// repository files at a pinned commit to verify whether a Release Please PR
// qualifies via its base commit on the target branch. Kept hubforge-free so
// hubserver never imports hubforge.
type ReleasePRContentForge interface {
	BranchHeadSHA(ctx context.Context, repo hubstore.Repo, branch string) (string, error)
	PRFiles(ctx context.Context, repo hubstore.Repo, number int) ([]string, error)
	ReadRepoFile(ctx context.Context, repo hubstore.Repo, ref, path string) (data []byte, found bool, err error)
}

const releasePleaseConfigFile = "release-please-config.json"

// VerifyReleasePRBaseCommit verifies from the forge that a Release Please PR
// may reuse a qualification recorded for its baseSHA: baseSHA must be a full
// commit SHA, match baseRef's current tip when checkTip is true, and the PR's
// changed files must contain only the manifest and changelog permitted by
// release-please-config.json at baseSHA (never headSHA). Any missing input,
// stale base, disallowed file, or forge read error fails closed.
func VerifyReleasePRBaseCommit(ctx context.Context, forge ReleasePRContentForge, repo hubstore.Repo, prNumber int, component, baseRef, baseSHA string, checkTip bool) (bool, string, error) {
	if forge == nil {
		return false, "release PR content forge is unavailable", nil
	}
	if prNumber <= 0 {
		return false, "invalid pull request number", nil
	}
	normBase, ok := normalizeFullCommitSHA(baseSHA)
	if !ok {
		return false, "release PR base SHA is not a full commit SHA", nil
	}
	if checkTip {
		branch := strings.TrimSpace(baseRef)
		if branch == "" {
			return false, "release PR base branch is empty", nil
		}
		tip, err := forge.BranchHeadSHA(ctx, repo, branch)
		if err != nil {
			return false, "", fmt.Errorf("read %s head SHA: %w", branch, err)
		}
		normTip, ok := normalizeFullCommitSHA(tip)
		if !ok {
			return false, fmt.Sprintf("branch %q head SHA is not a full commit SHA", branch), nil
		}
		if normTip != normBase {
			return false, fmt.Sprintf("release PR base %s does not match %s tip %s", normBase, branch, normTip), nil
		}
	}
	files, err := forge.PRFiles(ctx, repo, prNumber)
	if err != nil {
		return false, "", fmt.Errorf("list files for PR #%d: %w", prNumber, err)
	}
	cfg, found, err := forge.ReadRepoFile(ctx, repo, normBase, releasePleaseConfigFile)
	if err != nil {
		return false, "", fmt.Errorf("read %s at %s: %w", releasePleaseConfigFile, normBase, err)
	}
	ok, reason := releaseplan.ReleasePRChangesOnlyManifestAndChangelog(files, cfg, found, component)
	return ok, reason, nil
}

// ---- handlePRMerge plan and readiness gate wiring ----

// applyReleasePipelineGates populates req.ActivePlan and req.ReleaseReadiness
// from hub_release_plans and hub_release_qualifications before CheckMerge runs.
func (s *Server) applyReleasePipelineGates(ctx context.Context, st hubstore.Store, repo hubstore.Repo, req *hubcloseout.MergeRequest) error {
	if !s.releasePipelineEnabled(repo) {
		return nil
	}
	plans, err := st.ListReleasePlans(ctx, hubstore.ReleasePlanFilter{
		HubRepoID: repo.HubRepoID,
		States:    nonTerminalPlanStates,
	})
	if err != nil {
		return fmt.Errorf("list release plans: %w", err)
	}

	var activePlan *hubstore.ReleasePlan
	var collisionPlan *hubstore.ReleasePlan
	for i := range plans {
		p := &plans[i]
		if p.CollisionError != "" && collisionPlan == nil {
			collisionPlan = p
		}
		if !activeGatePlanStates[p.State] {
			continue
		}
		if activePlan == nil || (activePlan.TrainKind != hubstore.ReleaseTrainKindSolo && p.TrainKind == hubstore.ReleaseTrainKindSolo) {
			activePlan = p
		}
	}

	if activePlan != nil {
		allowedPRs, allowedEpics := parsePlanItems(activePlan.ItemsJSON)
		req.ActivePlan = &releasetrain.ActivePlanGate{
			PlanID:             activePlan.PlanID,
			TrainKind:          activePlan.TrainKind,
			State:              activePlan.State,
			AllowedPRs:         allowedPRs,
			AllowedEpics:       allowedEpics,
			RCInFlight:         activePlan.State == hubstore.ReleasePlanQualifying || activePlan.State == hubstore.ReleasePlanAwaitingPromotionApproval || activePlan.State == hubstore.ReleasePlanPromoting,
			MigrationCollision: activePlan.CollisionError != "" || collisionPlan != nil,
		}
	} else if collisionPlan != nil {
		req.ActivePlan = &releasetrain.ActivePlanGate{
			PlanID:             collisionPlan.PlanID,
			TrainKind:          collisionPlan.TrainKind,
			State:              collisionPlan.State,
			MigrationCollision: true,
		}
	}

	if !s.releasePipelineRequireAttestation(repo) {
		return nil
	}

	headSHA := strings.ToLower(strings.TrimSpace(req.HeadSHA))
	component, resolved, err := releasePRComponent(ctx, st, repo.HubRepoID, req, plans)
	if err != nil {
		return err
	}
	// A PR of a known component is gated only by that component's plans
	// (and component-less ones), exactly as CheckReleasePR gates it; a PR
	// whose component cannot be resolved keeps the repo-wide plan set.
	gatePlans := plans
	gatePlan := activePlan
	if resolved {
		gatePlans, gatePlan = ComponentReleasePlans(plans, component), nil
		for i := range gatePlans {
			p := &gatePlans[i]
			if !activeGatePlanStates[p.State] {
				continue
			}
			if gatePlan == nil || (gatePlan.TrainKind != hubstore.ReleaseTrainKindSolo && p.TrainKind == hubstore.ReleaseTrainKindSolo) {
				gatePlan = p
			}
		}
	}
	componentActive := gatePlan

	resolvePlanForSHA := func(targetSHA string) (comp string, promotionRequired, promotionApproved bool, err error) {
		comp = component
		plan := componentActive
		if targetSHA != "" {
			approvedPlan, aerr := ApprovedReleasePlanForHead(ctx, st, repo.HubRepoID, gatePlans, targetSHA)
			if aerr != nil {
				return "", false, false, aerr
			}
			if approvedPlan != nil {
				plan, promotionApproved = approvedPlan, true
			}
		}
		if plan != nil {
			if !resolved {
				comp = plan.Component
			}
			promotionRequired = plan.RequiresPromoteApproval
			if targetSHA != "" && !promotionApproved {
				ok, aerr := ReleasePromoteApproved(ctx, st, repo.HubRepoID, *plan, targetSHA)
				if aerr != nil {
					return "", false, false, aerr
				}
				promotionApproved = ok
			}
		}
		return comp, promotionRequired, promotionApproved, nil
	}

	qualHeld := func(q hubstore.ReleaseQualification) (bool, error) {
		// A frozen or cancelled plan holds the head, whichever card approved
		// it: the plan the qualification names or the component's active
		// gate plan (the same hold CheckReleasePR answers).
		var namedPlan *hubstore.ReleasePlan
		if q.PlanID != "" {
			switch p, perr := st.GetReleasePlan(ctx, q.PlanID); {
			case perr == nil:
				namedPlan = &p
			case !errors.Is(perr, hubstore.ErrNotFound):
				return false, fmt.Errorf("read release plan: %w", perr)
			}
		}
		return ReleasePlanHeld(namedPlan) || ReleasePlanHeld(componentActive), nil
	}

	headComponent, promotionRequired, promotionApproved, err := resolvePlanForSHA(headSHA)
	if err != nil {
		return err
	}

	var qual *releaseplan.Qualification
	headHeld := false
	if q, qerr := st.LatestQualificationForSHA(ctx, repo.HubRepoID, headSHA, headComponent); qerr == nil {
		rq := storeQualToReleasePlan(q)
		held, herr := qualHeld(q)
		if herr != nil {
			return herr
		}
		if held {
			headHeld = true
		} else {
			qual = &rq
		}
	} else if !errors.Is(qerr, hubstore.ErrNotFound) {
		return fmt.Errorf("read release qualification: %w", qerr)
	}

	headSatisfied := qual != nil && releaseplan.AttestationSatisfied(*qual, headSHA)
	baseSHA := strings.ToLower(strings.TrimSpace(req.BaseSHA))
	if !headSatisfied && !headHeld && releasetrain.IsReleasePleasePR(req.HeadRef, req.PRLabels) && baseSHA != "" {
		if contentForge, ok := s.opts.PullRequests.(ReleasePRContentForge); ok && contentForge != nil {
			baseComponent, basePromoReq, basePromoAppr, berr := resolvePlanForSHA(baseSHA)
			if berr != nil {
				return berr
			}
			switch bq, bqerr := st.LatestQualificationForSHA(ctx, repo.HubRepoID, baseSHA, baseComponent); {
			case bqerr == nil && bq.Status != hubstore.ReleaseQualSuperseded:
				verified, _, verr := VerifyReleasePRBaseCommit(ctx, contentForge, repo, req.Number, baseComponent, req.BaseRef, baseSHA, true)
				if verr != nil {
					return fmt.Errorf("verify release PR #%d base commit: %w", req.Number, verr)
				}
				if verified {
					var bqual *releaseplan.Qualification
					held, herr := qualHeld(bq)
					if herr != nil {
						return herr
					}
					if !held {
						brq := storeQualToReleasePlan(bq)
						bqual = &brq
					}
					req.ReleaseReadiness = releaseplan.NewBaseReadinessGate(bqual, headSHA, baseSHA, basePromoReq, basePromoAppr)
					return nil
				}
			case bqerr != nil && !errors.Is(bqerr, hubstore.ErrNotFound):
				return fmt.Errorf("read release qualification: %w", bqerr)
			}
		}
	}

	req.ReleaseReadiness = releaseplan.NewReadinessGate(qual, headSHA, promotionRequired, promotionApproved)
	return nil
}

// ReleasePlanHeld reports whether p is a frozen or cancelled plan, which
// holds every release PR head it governs at both merge gates (the hub's
// POST /prs/{n}/merge route and CheckReleasePR), approved card or not.
func ReleasePlanHeld(p *hubstore.ReleasePlan) bool {
	return p != nil && (p.State == hubstore.ReleasePlanFrozen || p.State == hubstore.ReleasePlanCancelled)
}

// ComponentReleasePlans returns the plans that gate a release PR of
// component: the component's own plans and the component-less ones. Both
// merge gates narrow the plan set this way before resolving a plan.
func ComponentReleasePlans(plans []hubstore.ReleasePlan, component string) []hubstore.ReleasePlan {
	out := make([]hubstore.ReleasePlan, 0, len(plans))
	for _, p := range plans {
		if p.Component == "" || p.Component == component {
			out = append(out, p)
		}
	}
	return out
}

// releasePRComponent resolves the component of the PR being merged: the
// component its Release Please head ref names (as the release-pipeline
// manager derives it), else its hub_release_prs row's, else the one
// component whose plans list the PR. resolved is false when none (or more
// than one plan component) names it.
func releasePRComponent(ctx context.Context, st hubstore.Store, hubRepoID string, req *hubcloseout.MergeRequest, plans []hubstore.ReleasePlan) (component string, resolved bool, err error) {
	if c := releasetrain.ReleasePleaseComponent(req.HeadRef); c != "" {
		return c, true, nil
	}
	switch row, rerr := st.GetReleasePR(ctx, hubRepoID, req.Number); {
	case rerr == nil && row.Component != "":
		return row.Component, true, nil
	case rerr != nil && !errors.Is(rerr, hubstore.ErrNotFound):
		return "", false, fmt.Errorf("read release PR: %w", rerr)
	}
	for _, p := range plans {
		if p.Component == "" || p.Component == component {
			continue
		}
		if prs, _ := parsePlanItems(p.ItemsJSON); slices.Contains(prs, req.Number) {
			if component != "" {
				return "", false, nil
			}
			component = p.Component
		}
	}
	return component, component != "", nil
}

// ApprovalReader reads one approval card by id; the release merge gates need
// nothing else from the store.
type ApprovalReader interface {
	GetApproval(ctx context.Context, approvalID string) (hubstore.Approval, error)
}

// ApprovedReleasePlanForHead returns the promoting or soaking plan among
// plans whose release promotion is approved at head (see
// ReleasePromoteApproved), or nil. Both merge gates (the hub's
// POST /prs/{n}/merge route and the release-pipeline manager's
// CheckReleasePR) resolve the plan this way first, so a newer plan that is
// still qualifying or awaiting its own promote card never displaces the plan
// a person approved at head. Callers pass only plans of the PR's component.
func ApprovedReleasePlanForHead(ctx context.Context, st ApprovalReader, hubRepoID string, plans []hubstore.ReleasePlan, head string) (*hubstore.ReleasePlan, error) {
	head = strings.ToLower(strings.TrimSpace(head))
	if head == "" {
		return nil, nil
	}
	for i := range plans {
		p := &plans[i]
		if p.HubRepoID != hubRepoID || (p.State != hubstore.ReleasePlanPromoting && p.State != hubstore.ReleasePlanSoaking) {
			continue
		}
		ok, err := ReleasePromoteApproved(ctx, st, hubRepoID, *p, head)
		if err != nil {
			return nil, err
		}
		if ok {
			return p, nil
		}
	}
	return nil, nil
}

// ReleasePromoteApproved reports whether plan's release promotion is approved
// at head: its release-promote card for head (or the card the plan recorded)
// is approved and that card's own head is head, or, for a promote-approval
// plan an admin promoted directly (POST /release-plans/{id}/promote, no card),
// the plan is promoting, soaking or released at head. A storage failure other
// than a missing card is returned.
func ReleasePromoteApproved(ctx context.Context, st ApprovalReader, hubRepoID string, plan hubstore.ReleasePlan, head string) (bool, error) {
	head = strings.ToLower(strings.TrimSpace(head))
	if head == "" {
		return false, nil
	}
	apprIDs := []string{releaseplan.PromoteApprovalID(hubRepoID, plan.PlanID, head)}
	if plan.PromoteApprovalID != "" && plan.PromoteApprovalID != apprIDs[0] {
		apprIDs = append(apprIDs, plan.PromoteApprovalID)
	}
	for _, apprID := range apprIDs {
		a, err := st.GetApproval(ctx, apprID)
		switch {
		case errors.Is(err, hubstore.ErrApprovalNotFound):
			continue
		case err != nil:
			return false, fmt.Errorf("read release-promote approval: %w", err)
		}
		if a.Status != hubstore.ApprovalApproved {
			continue
		}
		if d, derr := releaseplan.ParsePromoteApprovalDetails(a.DetailsJSON); derr == nil && strings.EqualFold(d.HeadSHA, head) {
			return true, nil
		}
	}
	if plan.RequiresPromoteApproval && plan.PromoteApprovalID == "" &&
		(plan.State == hubstore.ReleasePlanPromoting || plan.State == hubstore.ReleasePlanSoaking || plan.State == hubstore.ReleasePlanReleased) &&
		strings.EqualFold(plan.RCHeadSHA, head) {
		return true, nil
	}
	return false, nil
}

func storeQualToReleasePlan(q hubstore.ReleaseQualification) releaseplan.Qualification {
	return releaseplan.Qualification{
		HeadSHA:      q.HeadSHA,
		Status:       q.Status,
		WaiverRole:   q.WaiverRole,
		WaiverReason: q.WaiverReason,
	}
}

func parsePlanItems(raw string) (prs []int, epics []string) {
	items := decodeStringSlice(raw)
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(item), "pr#"), "pr:"), "#")
		if n, err := strconv.Atoi(trimmed); err == nil && n > 0 {
			prs = append(prs, n)
			continue
		}
		epics = append(epics, item)
	}
	return prs, epics
}

func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "duplicate key value violates unique constraint") ||
		strings.Contains(msg, "SQLSTATE 23505")
}
