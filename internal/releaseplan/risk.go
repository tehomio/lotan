// Package releaseplan holds the pure decision logic of the agentic release
// pipeline: a deterministic release-plan risk scorer, an AST-based detector of
// hubstore migration version collisions, the shared approval card contracts
// (release-plan-approve, release-promote) and the head_sha-pinned
// lotan.release.readiness/v1 attestation rule.
//
// It performs no I/O and depends only on the standard library and
// internal/releasetrain, so hub servers, supervisors and the CLI can share one
// contract without importing each other.
package releaseplan

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/releasetrain"
)

// Train kinds a RiskProfile classifies a candidate into.
const (
	TrainPatch     = "patch"
	TrainBatchable = "batchable"
	TrainSolo      = "solo"
)

// Signal points and thresholds of the deterministic risk formula.
const (
	pointsMigration  = 50
	pointsCollision  = 100
	pointsProto      = 50
	pointsSecurity   = 40
	pointsCrossRepo  = 35
	pointsBreaking   = 50
	pointsLargeDiff  = 25
	pointsEscape     = 15
	maxEscapesScored = 2
	pointsSurface    = 15

	soloScore        = 50
	patchScoreCeil   = 20
	largeDiffLines   = 2500
	largeDiffFileCnt = 40
)

// Solo trigger codes carried in RiskProfile.SoloTriggers.
const (
	TriggerMigration = "db-migration"
	TriggerCollision = ReasonMigrationVersionCollision
	TriggerProto     = "proto-contract"
	TriggerSecurity  = "security-blast-radius"
	TriggerCrossRepo = "cross-repo-coupling"
	TriggerBreaking  = "breaking-change"
	TriggerScore     = "score-threshold"
)

// Staging tokens of [release.pipeline].staging_required_for. Each token names
// one trigger that forces a staging soak (Ring 0b); see StagingRequired.
const (
	StagingSolo      = "solo"
	StagingMigration = "migration"
	StagingUI        = "ui"
	StagingProto     = "proto"
	StagingSecurity  = "security"
)

// RiskPaths is the repository's data-only [release.pipeline.risk_paths] table.
// Every entry extends, never replaces, the built-in defaults.
type RiskPaths struct {
	SoloPrefixes   []string
	SoloTokens     []string
	MigrationFiles []string
	ProtoFiles     []string
}

// Candidate is one pull request or epic to score.
type Candidate struct {
	Title        string
	HeadRef      string
	Labels       []string
	BeadType     string
	BeadLabels   []string
	ChangedFiles []string
	DiffLines    int
	// PriorEscapes is the number of confirmed escaped defects in the
	// originating subsystem in the last 30 days.
	PriorEscapes int
	// TargetRepos are the repositories the change touches; CompanionRepo and
	// CompanionEpic name coupled work elsewhere. Any of them forces a solo train.
	TargetRepos   []string
	CompanionRepo string
	CompanionEpic string
	// MigrationsContent is the candidate's internal/hubstore/migrations.go.
	// With MainMigrationVersions it yields the versions the candidate adds and
	// whether they collide with main.
	MigrationsContent     []byte
	MainMigrationVersions []int
	RiskPaths             RiskPaths
	// StagingRequiredFor is the repository's [release.pipeline]
	// staging_required_for list. nil (omitted) keeps the built-in default, a
	// solo train or a hub staging surface; a non-nil empty list never requires
	// staging; otherwise only the listed tokens do (see StagingRequired).
	StagingRequiredFor []string
}

// RiskProfile is the deterministic outcome of ScoreCandidate.
type RiskProfile struct {
	Score                   int      `json:"score"`
	TrainKind               string   `json:"train_kind"`
	Reasons                 []string `json:"reasons"`
	RequiresPlanApproval    bool     `json:"requires_plan_approval"`
	RequiresPromoteApproval bool     `json:"requires_promote_approval"`
	RequiresStaging         bool     `json:"requires_staging"`
	SoloTriggers            []string `json:"solo_triggers"`
	// MigrationVersions are the versions the candidate adds beyond main.
	MigrationVersions []int `json:"migration_versions,omitempty"`
	// CollisionBlocked reports a migration version collision with main: the
	// candidate must be rebased before it can join a plan.
	CollisionBlocked bool `json:"collision_blocked,omitempty"`
}

var (
	defaultMigrationFiles = []string{"internal/hubstore/migrations.go"}
	securityPrefixes      = []string{
		"internal/hubvault/", "internal/hubdeploy/", "internal/hubrotate/", "internal/sandbox/",
		"internal/update/", "internal/redact/", "internal/security/",
		"internal/hubserver/auth.go", "internal/config/enterprise.go",
	}
	surfacePrefixes = []string{
		"internal/hubui/", ".lotan/skills/", ".lotan/personas/", ".lotan/workflows/", ".beads/formulas/",
	}
	// stagingPrefixes are the hub surfaces of the "ui" staging token. The
	// migrations file is not listed: it is a migration trigger (and so a solo
	// train) already.
	stagingPrefixes = []string{
		"internal/hubserver/", "internal/hubui/", "internal/hubcmd/", "internal/hubvault/",
	}
	breakingTitle = regexp.MustCompile(`^[A-Za-z]+(\([^()\s]+\))?!:`)
)

// ScoreCandidate computes the risk profile of c. It is a pure function: the
// same input always yields the same Score, TrainKind and ordered Reasons.
//
// Any solo trigger (database migration, migration collision, proto contract,
// security/deploy blast radius, cross-repo coupling, breaking change) or a
// score of 50 or more makes the train solo. Otherwise a patch-safe change
// scoring under 20 is a patch train and everything else is batchable.
// Unclassifiable changes therefore never auto-release as a patch.
func ScoreCandidate(c Candidate) RiskProfile {
	p := RiskProfile{Reasons: []string{}, SoloTriggers: []string{}}
	files := normalizePaths(c.ChangedFiles)
	add := func(points int, reason string) {
		p.Score += points
		p.Reasons = append(p.Reasons, fmt.Sprintf("%s (+%d)", reason, points))
	}
	solo := func(trigger string) { p.SoloTriggers = append(p.SoloTriggers, trigger) }

	migrationFiles := append(append([]string{}, defaultMigrationFiles...), c.RiskPaths.MigrationFiles...)
	if hit := firstMatch(files, func(f string) bool {
		return containsPath(migrationFiles, f) || hasDirSegment(f, "migrations")
	}); hit != "" {
		add(pointsMigration, "database migration: "+hit)
		solo(TriggerMigration)
	}
	if len(c.MigrationsContent) > 0 {
		versions, err := DetectMigrationVersions(c.MigrationsContent)
		p.MigrationVersions = addedVersions(versions, c.MainMigrationVersions)
		detail := ""
		if err != nil {
			// An unreadable or inconsistent migrations.go fails closed.
			detail = err.Error()
		} else if cs := CheckMigrationCollisions(c.MainMigrationVersions, []MigrationCandidate{{Ref: "candidate", Versions: versions}}); len(cs) > 0 {
			detail = cs[0].Detail
		}
		if detail != "" {
			p.CollisionBlocked = true
			add(pointsCollision, ReasonMigrationVersionCollision+": "+detail)
			solo(TriggerCollision)
		}
	}
	if hit := firstMatch(files, func(f string) bool {
		return containsPath(c.RiskPaths.ProtoFiles, f) || (strings.HasPrefix(f, "proto/") && strings.HasSuffix(f, ".proto"))
	}); hit != "" {
		add(pointsProto, "proto wire contract: "+hit)
		solo(TriggerProto)
	}
	if hit := firstMatch(files, func(f string) bool { return isSecuritySurface(f, c.RiskPaths) }); hit != "" {
		add(pointsSecurity, "security/auth/deploy surface: "+hit)
		solo(TriggerSecurity)
	}
	if coupled(c) {
		add(pointsCrossRepo, "cross-repo coupling")
		solo(TriggerCrossRepo)
	}
	class := releasetrain.ClassifyPR(releasetrain.PRInput{
		Title: c.Title, HeadRef: c.HeadRef, Labels: c.Labels, BeadType: c.BeadType, BeadLabels: c.BeadLabels,
	})
	if class == releasetrain.ClassReleaseMajor || isBreaking(c) {
		add(pointsBreaking, "major or breaking change")
		solo(TriggerBreaking)
	}
	if c.DiffLines > largeDiffLines || len(files) > largeDiffFileCnt {
		add(pointsLargeDiff, "large diff")
	}
	if c.PriorEscapes > 0 {
		add(pointsEscape*min(c.PriorEscapes, maxEscapesScored), fmt.Sprintf("recent escaped defects: %d", c.PriorEscapes))
	}
	if hit := firstMatch(files, func(f string) bool { return hasAnyPrefix(f, surfacePrefixes) }); hit != "" {
		add(pointsSurface, "hub UI or agent asset surface: "+hit)
	}

	if len(p.SoloTriggers) == 0 && p.Score >= soloScore {
		solo(TriggerScore)
	}
	switch {
	case len(p.SoloTriggers) > 0:
		p.TrainKind = TrainSolo
		p.RequiresPlanApproval, p.RequiresPromoteApproval = true, true
	case class == releasetrain.ClassPatchSafe && p.Score < patchScoreCeil:
		p.TrainKind = TrainPatch
	default:
		p.TrainKind = TrainBatchable
		p.RequiresPlanApproval = true
	}
	p.RequiresStaging = StagingRequired(c.StagingRequiredFor, p.TrainKind, p.SoloTriggers, files)
	if len(p.Reasons) == 0 {
		p.Reasons = append(p.Reasons, "no risk signals (+0)")
	}
	return p
}

// StagingRequired reports whether a change needs a staging soak under the
// repository's staging_required_for list.
//
// A nil list (the key is omitted) keeps the built-in default: a solo train or
// a staging surface. A non-nil empty list never requires staging. Otherwise
// staging is required exactly when one listed token matches:
//
//   - "solo": the train kind is solo;
//   - "migration": a database migration or migration version collision trigger;
//   - "ui": a hub server, UI, command or vault surface, or a Dockerfile;
//   - "proto": a proto wire contract trigger;
//   - "security": a security, auth or deploy surface trigger.
//
// Unknown tokens match nothing. soloTriggers are the RiskProfile.SoloTriggers
// and files the changed files of the change (normalized here).
func StagingRequired(required []string, trainKind string, soloTriggers, files []string) bool {
	files = normalizePaths(files)
	ui := firstMatch(files, isStagingSurface) != ""
	if required == nil {
		return trainKind == TrainSolo || ui
	}
	has := func(triggers ...string) bool {
		return slices.ContainsFunc(triggers, func(t string) bool { return slices.Contains(soloTriggers, t) })
	}
	for _, tok := range required {
		switch strings.ToLower(strings.TrimSpace(tok)) {
		case StagingSolo:
			if trainKind == TrainSolo {
				return true
			}
		case StagingMigration:
			if has(TriggerMigration, TriggerCollision) {
				return true
			}
		case StagingUI:
			if ui {
				return true
			}
		case StagingProto:
			if has(TriggerProto) {
				return true
			}
		case StagingSecurity:
			if has(TriggerSecurity) {
				return true
			}
		}
	}
	return false
}

// IsRiskPath reports whether file is a risk path of rp: a database migration,
// a proto wire contract or a security, auth or deploy surface, the same
// paths ScoreCandidate makes a solo train. A combined-change review is
// required when either side of a planned pull request changed one
// (releasetrain.CombinedReviewRequired).
func IsRiskPath(rp RiskPaths, file string) bool {
	files := normalizePaths([]string{file})
	if len(files) == 0 {
		return false
	}
	f := files[0]
	migrationFiles := append(append([]string{}, defaultMigrationFiles...), rp.MigrationFiles...)
	return containsPath(migrationFiles, f) || hasDirSegment(f, "migrations") ||
		containsPath(rp.ProtoFiles, f) || (strings.HasPrefix(f, "proto/") && strings.HasSuffix(f, ".proto")) ||
		isSecuritySurface(f, rp)
}

// isStagingSurface reports whether f forces a staging soak: a hub surface
// prefix, or a Dockerfile anywhere in the tree (Dockerfile, Dockerfile.*).
func isStagingSurface(f string) bool {
	if hasAnyPrefix(f, stagingPrefixes) {
		return true
	}
	base := path.Base(f)
	return base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.")
}

func isSecuritySurface(f string, rp RiskPaths) bool {
	if hasAnyPrefix(f, securityPrefixes) || hasAnyPrefix(f, rp.SoloPrefixes) {
		return true
	}
	if strings.HasPrefix(f, ".github/workflows/") {
		if ok, _ := path.Match("release*.yml", path.Base(f)); ok {
			return true
		}
	}
	if len(rp.SoloTokens) == 0 {
		return false
	}
	segments := strings.FieldsFunc(strings.ToLower(f), func(r rune) bool {
		return r == '/' || r == '.' || r == '_' || r == '-'
	})
	for _, tok := range rp.SoloTokens {
		tok = strings.ToLower(strings.TrimSpace(tok))
		for _, s := range segments {
			if tok != "" && s == tok {
				return true
			}
		}
	}
	return false
}

func coupled(c Candidate) bool {
	if strings.TrimSpace(c.CompanionRepo) != "" || strings.TrimSpace(c.CompanionEpic) != "" {
		return true
	}
	repos := map[string]bool{}
	for _, r := range c.TargetRepos {
		if r = strings.ToLower(strings.TrimSpace(r)); r != "" {
			repos[r] = true
		}
	}
	return len(repos) > 1
}

func isBreaking(c Candidate) bool {
	if breakingTitle.MatchString(strings.TrimSpace(c.Title)) {
		return true
	}
	for _, l := range append(append([]string{}, c.Labels...), c.BeadLabels...) {
		switch strings.ToLower(strings.TrimSpace(l)) {
		case "breaking", "breaking-change":
			return true
		}
	}
	return false
}

func normalizePaths(in []string) []string {
	out := make([]string, 0, len(in))
	for _, f := range in {
		f = strings.TrimPrefix(path.Clean(strings.ReplaceAll(strings.TrimSpace(f), "\\", "/")), "./")
		if f != "" && f != "." {
			out = append(out, f)
		}
	}
	return out
}

func firstMatch(files []string, match func(string) bool) string {
	for _, f := range files {
		if match(f) {
			return f
		}
	}
	return ""
}

func containsPath(list []string, f string) bool {
	for _, p := range list {
		if strings.TrimPrefix(path.Clean(strings.TrimSpace(p)), "./") == f {
			return true
		}
	}
	return false
}

func hasAnyPrefix(f string, prefixes []string) bool {
	for _, p := range prefixes {
		if p = strings.TrimSpace(p); p != "" && strings.HasPrefix(f, p) {
			return true
		}
	}
	return false
}

func hasDirSegment(f, dir string) bool {
	parts := strings.Split(f, "/")
	for _, s := range parts[:len(parts)-1] {
		if s == dir {
			return true
		}
	}
	return false
}
