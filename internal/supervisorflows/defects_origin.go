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

// DeployOriginQuery names the deploy a defect is correlated from.
type DeployOriginQuery struct {
	// DeploySHA is the commit the runtime was running (or the commit an
	// inbound revert named).
	DeploySHA string
	// DeployBeadID is the deploy bead the deploy's soak recorded, if any.
	DeployBeadID string
}

// DeployOrigin is the correlated origin of a deploy.
type DeployOrigin struct {
	// Epic is the originating epic; Bead the work bead below it the merge
	// commit named, or the bead itself when it has no epic.
	Epic string
	Bead string
	// Via names the evidence: "deploy-bead", "deploy-attestation" or
	// "merge-commit".
	Via string
}

// Found reports whether o names an epic or a bead.
func (o DeployOrigin) Found() bool { return o.Epic != "" || o.Bead != "" }

// The evidence kinds of a DeployOrigin.
const (
	OriginViaDeployBead  = "deploy-bead"
	OriginViaAttestation = "deploy-attestation"
	OriginViaMergeCommit = "merge-commit"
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
	// commit of the pull request that shipped it.
	CommitSubject func(sha string) (string, error)
	// IDPrefix is the tracker's bead id prefix ("lotan"), "" when unknown.
	IDPrefix string
}

// Bounds of one correlation.
const (
	originMaxDepth      = 8
	originMaxCandidates = 6
)

var (
	shaShape      = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	commitScope   = regexp.MustCompile(`^[A-Za-z]+\(([A-Za-z0-9._-]{1,64})\)!?:`)
	genericBeadID = regexp.MustCompile(`\b[a-z][a-z0-9]{1,15}-[a-z0-9]{3,}(?:\.[0-9]+)*\b`)
)

// ValidDeploySHA reports whether sha has a commit-id shape (7..64 hex).
func ValidDeploySHA(sha string) bool { return shaShape.MatchString(sha) }

// CorrelateDeployOrigin correlates q from src: first the soak's deploy bead,
// then a deploy bead whose approval attestation names q.DeploySHA, then the
// bead ids the deployed commit's merge subject names. Each source must agree
// on one epic; a source whose candidates disagree is ambiguous and yields
// nothing. The returned error joins the lookups that failed; the origin is
// still the best answer from the sources that answered.
func CorrelateDeployOrigin(src DeployOriginSources, q DeployOriginQuery) (DeployOrigin, error) {
	c := &originCorrelator{src: src, seen: map[string]beads.Record{}}
	if src.Show == nil {
		return DeployOrigin{}, nil
	}
	if beads.ValidID(q.DeployBeadID) {
		if epic, ok := c.epicOf(q.DeployBeadID); ok {
			return DeployOrigin{Epic: epic, Via: OriginViaDeployBead}, c.err()
		}
	}
	if !ValidDeploySHA(q.DeploySHA) {
		return DeployOrigin{}, c.err()
	}
	if o := c.fromAttestations(q.DeploySHA); o.Found() {
		return o, c.err()
	}
	return c.fromMergeCommit(q), c.err()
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
func (c *originCorrelator) fromMergeCommit(q DeployOriginQuery) DeployOrigin {
	if c.src.CommitSubject == nil {
		return DeployOrigin{}
	}
	subject, err := c.src.CommitSubject(q.DeploySHA)
	if err != nil {
		c.errs = append(c.errs, fmt.Errorf("reading commit %s: %w", shortSHA(q.DeploySHA), err))
		return DeployOrigin{}
	}
	prefix := strings.TrimSuffix(strings.TrimSpace(c.src.IDPrefix), "-")
	if prefix == "" {
		if i := strings.LastIndex(q.DeployBeadID, "-"); i > 0 {
			prefix = q.DeployBeadID[:i]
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
