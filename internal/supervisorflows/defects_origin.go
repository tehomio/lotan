package supervisorflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/defects"
)

// Originating-epic attribution of runtime defects (lotan.defect.origin/v1).
//
// A runtime defect is correlated at ingest from the deploy it fired against:
// the deploy bead its soak recorded, a deploy bead whose approval attestation
// names its commit, or the merge commit of the pull request that shipped it.
// Every candidate is read back from the tracker and walked up its parents to
// an epic; nothing is inferred from text alone, and conflicting candidates
// leave the defect unattributed. A defect whose deploy names no epic falls
// back to origin_commit plus legacy-unattributed. Correlation never stops a
// defect bead from being filed.

// DefectsOrigins correlates the deploy a runtime defect fired against with
// the epic that shipped it.
type DefectsOrigins interface {
	// DeployOrigin returns the epic (and, when one is named, the bead) that
	// shipped q's deploy, read from t's tracker; the zero DeployOrigin when
	// none can be determined. It never returns a guess: an error or an
	// ambiguous answer is the zero value.
	DeployOrigin(ctx context.Context, t DefectsTarget, q DeployOriginQuery) (DeployOrigin, error)
}

// DeployOriginQuery names the signals a defect is correlated from.
type DeployOriginQuery struct {
	// DeploySHA is the commit the runtime was running (or the commit an
	// inbound revert named).
	DeploySHA string
	// DeployBeadID is the deploy bead the deploy's soak recorded, if any.
	DeployBeadID string
	// ReleaseVersion is the event's release/version tag (e.g. "v0.17.0" or
	// "app@abc1234"), used when no deploy bead or commit names an epic.
	ReleaseVersion string
	// StackFrames are the event's top frame and stack trace lines, used to
	// locate the commit that last touched the failing file.
	StackFrames []string
	// NoHeadFallback skips the default-branch HEAD fallback: a later
	// attribution pass never takes current HEAD as the defect's origin.
	NoHeadFallback bool
}

// DeployOrigin is the correlated origin of a deploy.
type DeployOrigin struct {
	// Epic is the originating epic; Bead the work bead below it the merge
	// commit named, or the bead itself when it has no epic.
	Epic string
	Bead string
	// Commit is the commit SHA correlation resolved (from deploy_sha,
	// release_version, stack frame history, or repository HEAD).
	Commit string
	// Via names the evidence: "deploy-bead", "deploy-attestation",
	// "merge-commit", "release-version", or "stack-frame".
	Via string
}

// Found reports whether o names an epic or a bead.
func (o DeployOrigin) Found() bool { return o.Epic != "" || o.Bead != "" }

// The evidence kinds of a DeployOrigin.
const (
	OriginViaDeployBead     = "deploy-bead"
	OriginViaAttestation    = "deploy-attestation"
	OriginViaMergeCommit    = "merge-commit"
	OriginViaReleaseVersion = "release-version"
	OriginViaStackFrame     = "stack-frame"
)

// DeployOriginSources are the reads CorrelateDeployOrigin makes; a nil
// source is skipped.
type DeployOriginSources struct {
	// Show reads one bead (any status) with its type and parent.
	Show func(id string) (beads.Record, error)
	// DeployBeads lists the deploy beads (any status) whose approval
	// attestation may name the deployed commit.
	DeployBeads func() ([]beads.Record, error)
	// CommitSubject is the first line of sha's commit message: the merge
	// commit of the pull request that shipped it. A commit absent from the
	// repository returns ("", nil).
	CommitSubject func(sha string) (string, error)
	// ResolveRelease resolves a release/version tag to its commit SHA. An
	// unknown tag returns ("", nil).
	ResolveRelease func(release string) (string, error)
	// FileCommit returns the latest commit SHA that modified a repo-relative
	// file path from a stack frame. An unknown path returns ("", nil).
	FileCommit func(path string) (string, error)
	// HeadCommit returns the repository's default-branch HEAD commit SHA.
	HeadCommit func() (string, error)
	// IDPrefix is the tracker's bead id prefix ("lotan"), "" when unknown.
	IDPrefix string
}

// Bounds of one correlation.
const (
	originMaxDepth       = 8
	originMaxCandidates  = 6
	originMaxStackFrames = 5
)

var (
	shaShape       = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	commitScope    = regexp.MustCompile(`^[A-Za-z]+\(([A-Za-z0-9._-]{1,64})\)!?:`)
	genericBeadID  = regexp.MustCompile(`\b[a-z][a-z0-9]{1,15}-[a-z0-9]{3,}(?:\.[0-9]+)*\b`)
	frameFileToken = regexp.MustCompile(`([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*\.[A-Za-z0-9]{1,10})(?::\d+)?`)
)

// ValidDeploySHA reports whether sha has a commit-id shape (7..64 hex).
func ValidDeploySHA(sha string) bool { return shaShape.MatchString(sha) }

// ReleaseTagCandidates returns safe git ref/tag candidates for a release
// string (such as "v0.17.0", "0.17.0", or "web@0.17.0").
func ReleaseTagCandidates(release string) []string {
	release = strings.TrimSpace(release)
	if release == "" || strings.ContainsAny(release, " \t\r\n\x00") {
		return nil
	}
	var out []string
	add := func(ref string) {
		if ref == "" || strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || strings.ContainsAny(ref, " \t\r\n\x00~^:?*[\\") {
			return
		}
		if !slices.Contains(out, ref) {
			out = append(out, ref)
		}
	}
	addVersion := func(v string) {
		if v == "" {
			return
		}
		add("refs/tags/" + v)
		if !strings.HasPrefix(v, "v") && !strings.HasPrefix(v, "V") {
			add("refs/tags/v" + v)
		}
		add(v)
	}
	addVersion(release)
	if _, after, ok := strings.Cut(release, "@"); ok && after != "" {
		addVersion(after)
	}
	return out
}

func extractReleaseSHA(release string) string {
	release = strings.TrimSpace(release)
	if ValidDeploySHA(release) {
		return release
	}
	if _, after, ok := strings.Cut(release, "@"); ok && ValidDeploySHA(after) {
		return after
	}
	return ""
}

func stackFrameFilePath(frame string) string {
	for _, m := range frameFileToken.FindAllStringSubmatchIndex(frame, -1) {
		start, end := m[2], m[3]
		if start >= 3 && frame[start-3:start] == "://" {
			continue
		}
		p := strings.TrimPrefix(frame[start:end], "./")
		if p == "" || strings.HasPrefix(p, "-") || strings.HasPrefix(p, "/") || strings.Contains(p, "..") {
			continue
		}
		return p
	}
	return ""
}

// CorrelateDeployOrigin correlates q from src: first the soak's deploy bead,
// then a deploy bead whose approval attestation names q.DeploySHA, then the
// bead ids the deployed commit's merge subject names, then release_version
// tags and stack-frame file history. When none of those yields a commit,
// repository default-branch HEAD supplies only Commit for the
// legacy-unattributed fallback (never epic/bead attribution, because HEAD is
// not proven to be the running deploy), unless q.NoHeadFallback. Each source
// must agree on one epic; a source whose candidates disagree is ambiguous and
// yields nothing. The returned error joins the lookups that failed; the
// origin is still the best answer from the sources that answered, with Commit
// populated whenever a valid commit was resolved.
func CorrelateDeployOrigin(src DeployOriginSources, q DeployOriginQuery) (DeployOrigin, error) {
	c := &originCorrelator{src: src, seen: map[string]beads.Record{}}
	if src.Show == nil {
		return DeployOrigin{}, nil
	}
	if beads.ValidID(q.DeployBeadID) {
		if epic, ok := c.epicOf(q.DeployBeadID); ok {
			return DeployOrigin{Epic: epic, Commit: q.DeploySHA, Via: OriginViaDeployBead}, c.err()
		}
	}
	var (
		resolvedCommit string
		tried          []string
	)
	tryCommit := func(sha, fallbackVia string) (DeployOrigin, bool) {
		if !ValidDeploySHA(sha) {
			return DeployOrigin{}, false
		}
		if resolvedCommit == "" {
			resolvedCommit = sha
		}
		if slices.ContainsFunc(tried, func(prev string) bool { return sameCommit(prev, sha) }) {
			return DeployOrigin{}, false
		}
		tried = append(tried, sha)
		if o := c.fromAttestations(sha); o.Found() {
			o.Commit = sha
			return o, true
		}
		if o := c.fromMergeCommit(sha, q.DeployBeadID); o.Found() {
			o.Commit = sha
			if fallbackVia != "" {
				o.Via = fallbackVia
			}
			return o, true
		}
		return DeployOrigin{}, false
	}
	if o, ok := tryCommit(q.DeploySHA, ""); ok {
		return o, c.err()
	}
	if q.ReleaseVersion != "" {
		relSHA := extractReleaseSHA(q.ReleaseVersion)
		if relSHA == "" && src.ResolveRelease != nil {
			sha, err := src.ResolveRelease(q.ReleaseVersion)
			if err != nil {
				c.errs = append(c.errs, fmt.Errorf("resolving release %s: %w", Scrub(q.ReleaseVersion, 64), err))
			} else {
				relSHA = strings.TrimSpace(sha)
			}
		}
		if o, ok := tryCommit(relSHA, OriginViaReleaseVersion); ok {
			return o, c.err()
		}
	}
	if len(q.StackFrames) > 0 && src.FileCommit != nil {
		var seenPaths []string
		for _, frame := range q.StackFrames {
			if len(seenPaths) >= originMaxStackFrames {
				break
			}
			p := stackFrameFilePath(frame)
			if p == "" || slices.Contains(seenPaths, p) {
				continue
			}
			seenPaths = append(seenPaths, p)
			sha, err := src.FileCommit(p)
			if err != nil {
				c.errs = append(c.errs, fmt.Errorf("reading history of %s: %w", Scrub(p, 64), err))
				continue
			}
			if o, ok := tryCommit(strings.TrimSpace(sha), OriginViaStackFrame); ok {
				return o, c.err()
			}
		}
	}
	if resolvedCommit == "" && !q.NoHeadFallback && src.HeadCommit != nil {
		sha, err := src.HeadCommit()
		if err != nil {
			c.errs = append(c.errs, fmt.Errorf("reading repository HEAD: %w", err))
		} else if s := strings.TrimSpace(sha); ValidDeploySHA(s) {
			resolvedCommit = s
		}
	}
	return DeployOrigin{Commit: resolvedCommit}, c.err()
}

type originCorrelator struct {
	src  DeployOriginSources
	seen map[string]beads.Record
	errs []error
}

func (c *originCorrelator) err() error { return errors.Join(c.errs...) }

func (c *originCorrelator) show(id string) (beads.Record, bool) {
	if rec, ok := c.seen[id]; ok {
		return rec, rec.ID != ""
	}
	rec, err := c.src.Show(id)
	if err != nil {
		if !errors.Is(err, beads.ErrNotFound) {
			c.errs = append(c.errs, fmt.Errorf("reading %s: %w", Scrub(id, 64), err))
		}
		c.seen[id] = beads.Record{}
		return beads.Record{}, false
	}
	if rec.ID == "" {
		rec.ID = id
	}
	c.seen[id] = rec
	return rec, true
}

// epicOf walks id and its parents to the nearest epic.
func (c *originCorrelator) epicOf(id string) (string, bool) {
	visited := map[string]bool{}
	for depth := 0; beads.ValidID(id) && depth < originMaxDepth && !visited[id]; depth++ {
		visited[id] = true
		rec, ok := c.show(id)
		if !ok {
			return "", false
		}
		if strings.EqualFold(rec.IssueType, "epic") {
			return rec.ID, true
		}
		id = parentOf(rec)
	}
	return "", false
}

func parentOf(rec beads.Record) string {
	if rec.Parent != "" {
		return rec.Parent
	}
	for _, d := range rec.Dependencies {
		// Pair each shape's kind with its own target: `bd list` carries
		// Type/DependsOnID, `bd show` carries DependencyType/ID.
		kind, target := d.Type, d.DependsOnID
		if kind == "" {
			kind, target = d.DependencyType, d.ID
		}
		if strings.EqualFold(kind, "parent-child") && target != "" && target != rec.ID {
			return target
		}
	}
	return ""
}

// fromAttestations finds the deploy beads whose supervisor_deploy_approval
// attestation names sha and returns their one epic.
func (c *originCorrelator) fromAttestations(sha string) DeployOrigin {
	if c.src.DeployBeads == nil {
		return DeployOrigin{}
	}
	list, err := c.src.DeployBeads()
	if err != nil {
		c.errs = append(c.errs, fmt.Errorf("listing deploy beads: %w", err))
		return DeployOrigin{}
	}
	var epics []string
	for _, rec := range list {
		if !sameCommit(attestedCommit(rec.Metadata), sha) {
			continue
		}
		c.seen[rec.ID] = rec
		if epic, ok := c.epicOf(rec.ID); ok && !slices.Contains(epics, epic) {
			epics = append(epics, epic)
		}
	}
	if len(epics) != 1 {
		return DeployOrigin{}
	}
	return DeployOrigin{Epic: epics[0], Via: OriginViaAttestation}
}

// attestedCommit is the commit a deploy bead's approval attestation names.
func attestedCommit(meta json.RawMessage) string {
	if len(meta) == 0 {
		return ""
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(meta, &m) != nil {
		return ""
	}
	var a DeployAttestation
	if raw, ok := m[DeployAttestationMetadataKey]; !ok || json.Unmarshal(raw, &a) != nil || a.Verdict != string(DeployApproved) {
		return ""
	}
	return a.Scope.Commit
}

// sameCommit reports whether a and b name one commit (one may be abbreviated).
func sameCommit(a, b string) bool {
	if !ValidDeploySHA(a) || !ValidDeploySHA(b) {
		return false
	}
	a, b = strings.ToLower(a), strings.ToLower(b)
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// fromMergeCommit reads the bead ids the deployed commit's merge subject
// names ("feat(64ns): ... (#477)", "fix: ... (lotan-0nbiy) (#588)", "Merge
// pull request #510 from o/epic/lotan-lgw5") and returns their one epic, or
// the one bead when it has no epic.
func (c *originCorrelator) fromMergeCommit(sha, deployBeadID string) DeployOrigin {
	if c.src.CommitSubject == nil {
		return DeployOrigin{}
	}
	subject, err := c.src.CommitSubject(sha)
	if err != nil {
		c.errs = append(c.errs, fmt.Errorf("reading commit %s: %w", shortSHA(sha), err))
		return DeployOrigin{}
	}
	prefix := strings.TrimSuffix(strings.TrimSpace(c.src.IDPrefix), "-")
	if prefix == "" {
		if i := strings.LastIndex(deployBeadID, "-"); i > 0 {
			prefix = deployBeadID[:i]
		}
	}
	var (
		epics      []string
		standalone []string
		children   = map[string][]string{}
	)
	for _, id := range mergeCandidates(subject, prefix) {
		if _, ok := c.show(id); !ok {
			continue
		}
		epic, ok := c.epicOf(id)
		if !ok {
			if !slices.Contains(standalone, id) {
				standalone = append(standalone, id)
			}
			continue
		}
		if !slices.Contains(epics, epic) {
			epics = append(epics, epic)
		}
		if id != epic && !slices.Contains(children[epic], id) {
			children[epic] = append(children[epic], id)
		}
	}
	switch {
	case len(epics) == 1 && len(standalone) == 0:
		o := DeployOrigin{Epic: epics[0], Via: OriginViaMergeCommit}
		if kids := children[epics[0]]; len(kids) == 1 {
			o.Bead = kids[0]
		}
		return o
	case len(epics) == 0 && len(standalone) == 1:
		return DeployOrigin{Bead: standalone[0], Via: OriginViaMergeCommit}
	}
	return DeployOrigin{}
}

// mergeCandidates are the bead ids a merge subject names, at most
// originMaxCandidates: tokens carrying the tracker prefix and a conventional
// commit scope under it, or any bead-id shaped token when the prefix is
// unknown.
func mergeCandidates(subject, prefix string) []string {
	subject = strings.TrimSpace(strings.SplitN(subject, "\n", 2)[0])
	var out []string
	add := func(id string) {
		id = strings.ToLower(strings.Trim(id, ".-_"))
		if beads.ValidID(id) && !slices.Contains(out, id) && len(out) < originMaxCandidates {
			out = append(out, id)
		}
	}
	lower := strings.ToLower(subject)
	if prefix != "" {
		re := regexp.MustCompile(`\b` + regexp.QuoteMeta(strings.ToLower(prefix)) + `-[a-z0-9]+(?:\.[0-9]+)*`)
		for _, id := range re.FindAllString(lower, -1) {
			add(id)
		}
		if m := commitScope.FindStringSubmatch(subject); m != nil {
			scope := strings.ToLower(m[1])
			if strings.HasPrefix(scope, strings.ToLower(prefix)+"-") {
				add(scope)
			} else {
				add(prefix + "-" + scope)
			}
		}
		return out
	}
	for _, id := range genericBeadID.FindAllString(lower, -1) {
		add(id)
	}
	return out
}

// DefectOriginBeadWriter is the tracker surface AnnotateDefectOrigin writes
// through; *doltbeads.Client and *beads.CLI implement it.
type DefectOriginBeadWriter interface {
	Show(beadID string) (beads.Record, error)
	AddDep(issueID, dependsOnID, depType string) error
	SetMetadata(beadID string, metadata json.RawMessage) error
	AddLabel(beadID, label string) error
	RemoveLabel(beadID, label string) error
}

// AnnotateDefectOrigin records origin o on an already-filed defect bead the
// way filing does: the non-blocking caused-by edge to the originating epic
// (or bead) for a correlated origin, the metadata.defect_origin key, and the
// legacy-unattributed label only for the legacy fallback (removed otherwise).
// An edge the bead already carries is not re-added. Every step is attempted;
// the joined error reports the ones that failed.
func AnnotateDefectOrigin(w DefectOriginBeadWriter, beadID string, o defects.Origin) error {
	var errs []error
	rec, showErr := w.Show(beadID)
	for _, target := range OriginCausedBy(o) {
		if target == beadID || (showErr == nil && slices.Contains(beads.CausedByIDs(rec), target)) {
			continue
		}
		if err := w.AddDep(beadID, target, beads.CausedByDependency); err != nil {
			errs = append(errs, fmt.Errorf("caused-by %s: %w", target, err))
		}
	}
	if showErr != nil {
		return errors.Join(append(errs, showErr)...)
	}
	meta, err := beads.MergeMetadataJSON(rec.Metadata, defects.OriginMetadataKey, o)
	if err == nil {
		err = w.SetMetadata(beadID, meta)
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("metadata: %w", err))
	}
	legacy := o.OriginConfidence == defects.ConfidenceLegacy
	switch has := slices.Contains(rec.Labels, defects.LabelLegacyUnattributed); {
	case legacy && !has:
		err = w.AddLabel(beadID, defects.LabelLegacyUnattributed)
	case !legacy && has:
		err = w.RemoveLabel(beadID, defects.LabelLegacyUnattributed)
	default:
		err = nil
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("label: %w", err))
	}
	return errors.Join(errs...)
}
