package security

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// SecurityCVEMergeApprovalKind is the hub_approvals kind of the dedicated
// card that asks an operator to merge a dependency PR fixing a high/critical
// CVE. It is distinct from RenovateFlow's "renovate-merge" so each flow owns
// withdrawal of only its own cards.
const SecurityCVEMergeApprovalKind = "security-cve-merge"

// SecurityCVEApprovalWake is the wake kind raised with such a card.
const SecurityCVEApprovalWake = "security-cve-approval"

// Labels of the beads an ActionFileBead decision describes.
const (
	CVEBeadLabel     = "security-cve"
	NeedsHumanLabel  = "needs-human"
	DrainModeAuto    = "auto"
	DrainModeNone    = "none"
	DefaultMaxBeads  = 3
	DefaultMergeMeth = "squash"
)

// Approval gates: why a fix PR needs a human rather than a fast-track.
const (
	GateMajor        = "major"
	GateGuardrail    = "guardrail"
	GateReleaseTrain = "release-train"
)

// CIState folds a PR's checks.
type CIState string

// CI states.
const (
	CISuccess CIState = "success"
	CIFailure CIState = "failure"
	CIPending CIState = "pending"
)

// PullRequest is one open dependency-update PR as the caller read it from the
// forge, plus the facts the caller computed. The correlation never reads the
// network, labels or file lists itself.
type PullRequest struct {
	Number  int
	HeadSHA string
	Title   string
	Body    string
	HeadRef string
	Author  string
	URL     string
	Draft   bool
	// CI is the folded checks state of HeadSHA.
	CI CIState
	// Mergeable is true when the forge reports the PR cleanly mergeable;
	// Conflicting is true when it reports a merge conflict.
	Mergeable   bool
	Conflicting bool
	// Major is true when the bump crosses a major version.
	Major bool
	// GuardrailHits lists never_unattended paths or labels the PR touches.
	GuardrailHits []string
	// ReleaseTrainAllowed is false while a release train holds merges.
	ReleaseTrainAllowed bool
	// Packages are the bumps the PR performs; when empty they are derived from
	// the title (Renovate "Update dependency X to vY", Dependabot "Bump X from
	// A to B").
	Packages []PackageBump
}

// PackageBump is one dependency bump in a PR.
type PackageBump struct {
	Name      string
	ToVersion string
}

// IsDependencyBot reports whether author is Renovate or Dependabot.
func IsDependencyBot(author string) bool {
	a := strings.ToLower(strings.TrimSpace(author))
	a = strings.TrimPrefix(a, "app/")
	a = strings.TrimSuffix(a, "[bot]")
	return a == "renovate" || a == "dependabot"
}

// Policy is the severity-floor and bead-cap policy.
type Policy struct {
	// MinSeverity is the triage floor; default high.
	MinSeverity Severity
	// MaxOpenBeads caps open security-cve beads; default 3.
	MaxOpenBeads int
	// MergeMethod is the PR merge method: squash (default), merge or rebase.
	MergeMethod string
}

// Context is what the caller knows about the repository's open work.
type Context struct {
	// OpenCVEBeads counts open security-cve beads in the repository.
	OpenCVEBeads int
	// BeadExists is true when an open bead already carries this finding's
	// security-fp label (dedup).
	BeadExists bool
	// NeverUnattendedHits lists never_unattended paths or labels the fix would
	// touch; any hit sets needs-human and skips auto-drain.
	NeverUnattendedHits []string
}

// Action is the outcome of Triage.
type Action string

// Triage actions.
const (
	// ActionStore: persist for visibility only (below the floor, not a CVE, or
	// no longer open).
	ActionStore Action = "store"
	// ActionFastTrack: merge PR PRNumber pinned to HeadSHA.
	ActionFastTrack Action = "fast_track"
	// ActionApprovalCard: ensure a security-cve-merge card (Approval).
	ActionApprovalCard Action = "approval_card"
	// ActionAwaitPR: a healthy fix PR exists but is not ready; do nothing yet.
	ActionAwaitPR Action = "await_pr"
	// ActionFileBead: file the P1 security-cve bead (Bead).
	ActionFileBead Action = "file_bead"
	// ActionDefer: a bead is wanted but one exists or the cap is reached.
	ActionDefer Action = "defer"
)

// Decision is a pure-data triage outcome; the caller performs the I/O.
type Decision struct {
	Action      Action
	Fingerprint string
	Reason      string
	// PRNumber and HeadSHA identify the correlated fix PR (0/"" when none).
	PRNumber int
	HeadSHA  string
	// MergeMethod is set for fast-track decisions.
	MergeMethod string
	// Approval is set for ActionApprovalCard.
	Approval *SecurityCVEMergeApprovalDetails
	// Bead is set for ActionFileBead.
	Bead *BeadSpec
}

// BeadSpec describes the P1 security-cve bug bead to file.
type BeadSpec struct {
	Title       string
	Description string
	Labels      []string
	Type        string
	Priority    int
	// DrainMode is "auto", or "none" when NeedsHuman is set.
	DrainMode  string
	NeedsHuman bool
}

func (p Policy) normalized() Policy {
	if !p.MinSeverity.Valid() {
		p.MinSeverity = SeverityHigh
	}
	if p.MaxOpenBeads <= 0 {
		p.MaxOpenBeads = DefaultMaxBeads
	}
	switch p.MergeMethod {
	case "squash", "merge", "rebase":
	default:
		p.MergeMethod = DefaultMergeMeth
	}
	return p
}

// Triage decides what to do about one finding given the open dependency PRs.
// Open CVEs at or above the floor correlate with a PR by advisory id
// (CVE/GHSA/GO-*) or by (package, fixed version); the best matching PR wins
// (ready beats pending beats broken):
//
//   - green, mergeable, non-major, no guardrail hits, release train open:
//     ActionFastTrack pinned to the PR's head SHA;
//   - green and mergeable but major, guardrailed or train-held:
//     ActionApprovalCard with pinned details;
//   - checks pending or not yet mergeable: ActionAwaitPR (no bead);
//   - no matching PR, or only failing/conflicting/draft ones: ActionFileBead
//     (deduped, capped by MaxOpenBeads; never_unattended hits set needs-human
//     and skip auto-drain), else ActionDefer.
func Triage(f Finding, prs []PullRequest, p Policy, c Context) Decision {
	p = p.normalized()
	fp := f.Fingerprint
	if fp == "" {
		fp = Fingerprint(f)
	}
	d := Decision{Fingerprint: fp, Action: ActionStore}
	switch {
	case f.Kind != KindCVE:
		d.Reason = "not a CVE finding"
		return d
	case f.Status != "" && f.Status != StatusOpen && f.Status != StatusTriaged && f.Status != StatusPRLinked:
		d.Reason = "finding is not open"
		return d
	case !f.Severity.AtLeast(p.MinSeverity):
		d.Reason = "below severity floor"
		return d
	}

	var best *PullRequest
	bestRank := -1
	for i := range prs {
		pr := &prs[i]
		if pr.Number <= 0 || !MatchesPR(f, *pr) {
			continue
		}
		if r := prRank(*pr); r > bestRank {
			best, bestRank = pr, r
		}
	}
	if best != nil && bestRank > rankBroken {
		d.PRNumber, d.HeadSHA = best.Number, best.HeadSHA
		if bestRank == rankPending {
			d.Action, d.Reason = ActionAwaitPR, "healthy fix PR is not ready to merge yet"
			return d
		}
		if gate, why := cveGate(*best); gate == "" {
			d.Action, d.MergeMethod = ActionFastTrack, p.MergeMethod
			d.Reason = "green non-major fix PR without guardrails"
		} else {
			d.Action, d.Reason = ActionApprovalCard, why
			d.Approval = &SecurityCVEMergeApprovalDetails{
				Repo: f.Repo, PRNumber: best.Number, HeadSHA: best.HeadSHA,
				MergeMethod: p.MergeMethod, Gate: gate, Reason: why,
				AdvisoryID: f.AdvisoryID, Severity: string(f.Severity),
				PackageName: f.PackageName, FixedVersion: f.FixedVersion,
				Fingerprint: fp, Title: ScrubLine(best.Title, MaxFieldBytes),
				URL: ScrubLine(best.URL, MaxFieldBytes),
			}
		}
		return d
	}

	// No healthy fix PR.
	if c.BeadExists {
		d.Action, d.Reason = ActionDefer, "open security-cve bead already exists"
		return d
	}
	if c.OpenCVEBeads >= p.MaxOpenBeads {
		d.Action, d.Reason = ActionDefer, "max_open_beads reached"
		return d
	}
	d.Action, d.Reason = ActionFileBead, "no healthy fix PR"
	d.Bead = cveBead(f, fp, c)
	return d
}

const (
	rankBroken  = 0
	rankPending = 1
	rankReady   = 2
	rankFast    = 3
)

// prRank orders matching PRs: fast-trackable > ready-but-gated > pending >
// broken (failing, conflicting or draft).
func prRank(pr PullRequest) int {
	switch {
	case pr.Draft, pr.Conflicting, pr.CI == CIFailure:
		return rankBroken
	case strings.TrimSpace(pr.HeadSHA) == "":
		// Never emit an unpinned fast-track or approval card.
		return rankPending
	case pr.CI == CISuccess && pr.Mergeable:
		if g, _ := cveGate(pr); g == "" {
			return rankFast
		}
		return rankReady
	}
	return rankPending
}

func cveGate(pr PullRequest) (gate, reason string) {
	switch {
	case pr.Major:
		return GateMajor, "major version bump"
	case len(pr.GuardrailHits) > 0:
		return GateGuardrail, "touches never_unattended: " + ScrubLine(strings.Join(pr.GuardrailHits, ", "), 256)
	case !pr.ReleaseTrainAllowed:
		return GateReleaseTrain, "release train holds merges"
	}
	return "", ""
}

func cveBead(f Finding, fp string, c Context) *BeadSpec {
	title := fmt.Sprintf("Fix %s %s in %s", f.Severity, firstNonEmpty(f.AdvisoryID, "vulnerability"), firstNonEmpty(f.PackageName, "dependency"))
	var desc strings.Builder
	fmt.Fprintf(&desc, "Security finding %s (%s).\n", fp, f.Severity)
	if f.AdvisoryID != "" {
		fmt.Fprintf(&desc, "Advisory: %s\n", f.AdvisoryID)
	}
	if f.PackageName != "" {
		fmt.Fprintf(&desc, "Package: %s %s", f.PackageName, f.InstalledVersion)
		if f.FixedVersion != "" {
			fmt.Fprintf(&desc, " (fixed in %s)", f.FixedVersion)
		}
		desc.WriteString("\n")
	}
	if t := ScrubText(f.Title, MaxTitleBytes); t != "" {
		fmt.Fprintf(&desc, "Summary: %s\n", t)
	}
	b := &BeadSpec{
		Title:       ScrubLine(title, MaxTitleBytes),
		Description: ScrubText(desc.String(), 4*MaxFieldBytes),
		Labels:      []string{CVEBeadLabel, FingerprintLabel(fp)},
		Type:        "bug",
		Priority:    1,
		DrainMode:   DrainModeAuto,
	}
	if len(c.NeverUnattendedHits) > 0 {
		b.NeedsHuman, b.DrainMode = true, DrainModeNone
		b.Labels = append(b.Labels, NeedsHumanLabel)
	}
	return b
}

// --- matching --------------------------------------------------------------

var (
	advisoryRE = regexp.MustCompile(`(?i)\b(CVE-\d{4}-\d{4,}|GHSA(?:-[a-z0-9]{4}){3}|GO-\d{4}-\d{4,})\b`)
	// Renovate: "Update dependency X to v1.2.3", "Update module X to v1.2.3",
	// "chore(deps): update X to 1.2.3"; Dependabot: "Bump X from 1.0 to 1.2.3".
	renovateTitleRE   = regexp.MustCompile(`(?i)\bupdate\s+(?:dependency\s+|module\s+|github action\s+|docker tag\s+)?(\S+)\s+to\s+v?(\d[^\s]*)`)
	dependabotTitleRE = regexp.MustCompile(`(?i)\bbump\s+(\S+)\s+from\s+\S+\s+to\s+v?(\d[^\s]*)`)
)

// MatchesPR reports whether pr fixes f: any advisory id of f (its own or an
// alias) appears in the PR's title, body or branch, or a bump of f's package
// reaches f's fixed version. Only Renovate and Dependabot PRs correlate.
func MatchesPR(f Finding, pr PullRequest) bool {
	if !IsDependencyBot(pr.Author) {
		return false
	}
	ids := map[string]bool{}
	for _, id := range append([]string{f.AdvisoryID}, f.Aliases...) {
		if id = strings.ToUpper(strings.TrimSpace(id)); id != "" {
			ids[id] = true
		}
	}
	if len(ids) > 0 {
		for _, m := range advisoryRE.FindAllString(pr.Title+"\n"+pr.Body+"\n"+pr.HeadRef, -1) {
			if ids[strings.ToUpper(m)] {
				return true
			}
		}
	}
	pkg := strings.ToLower(strings.TrimSpace(f.PackageName))
	if pkg == "" || strings.TrimSpace(f.FixedVersion) == "" {
		return false
	}
	bumps := pr.Packages
	if len(bumps) == 0 {
		bumps = titleBumps(pr.Title)
	}
	for _, b := range bumps {
		if strings.ToLower(strings.TrimSpace(b.Name)) == pkg && reachesFixed(b.ToVersion, f.FixedVersion) {
			return true
		}
	}
	return false
}

func titleBumps(title string) []PackageBump {
	for _, re := range []*regexp.Regexp{renovateTitleRE, dependabotTitleRE} {
		if m := re.FindStringSubmatch(title); m != nil {
			return []PackageBump{{Name: strings.Trim(m[1], "`'\""), ToVersion: strings.TrimRight(m[2], ".,;`")}}
		}
	}
	return nil
}

// reachesFixed reports whether version to is at or above one of the
// comma-separated fixed versions on the same major line (a fix list such as
// "1.2.3, 2.0.1" names one fix per supported line). Pre-releases sort below
// their release and Go pseudo-versions never satisfy a fix.
func reachesFixed(to, fixed string) bool {
	tv, ok := parseVersion(to)
	if !ok {
		return false
	}
	for _, fx := range strings.Split(fixed, ",") {
		fv, ok := parseVersion(fx)
		if !ok {
			continue
		}
		if tv.num[0] == fv.num[0] && compareVersion(tv, fv) >= 0 {
			return true
		}
	}
	return false
}

type version struct {
	num [3]int
	pre string
}

// pseudoVersionRE matches the Go pseudo-version pre-release forms
// "<ts>-<sha>", "0.<ts>-<sha>" and "pre.0.<ts>-<sha>".
var pseudoVersionRE = regexp.MustCompile(`^(?:[0-9A-Za-z.-]*\.)?\d{14}-[0-9a-f]{12}$`)

func parseVersion(s string) (version, bool) {
	var v version
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '-'); i >= 0 {
		v.pre = s[i+1:]
		s = s[:i]
		if v.pre == "" || pseudoVersionRE.MatchString(v.pre) {
			return v, false
		}
	}
	parts := strings.Split(s, ".")
	if s == "" || len(parts) > 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v.num[i] = n
	}
	return v, true
}

func compareVersion(a, b version) int {
	for i := range a.num {
		switch {
		case a.num[i] < b.num[i]:
			return -1
		case a.num[i] > b.num[i]:
			return 1
		}
	}
	switch {
	case a.pre == b.pre:
		return 0
	case a.pre == "":
		return 1
	case b.pre == "":
		return -1
	}
	return strings.Compare(a.pre, b.pre)
}

// --- approval card ----------------------------------------------------------

// SecurityCVEMergeApprovalDetails is the pinned JSON payload on a
// security-cve-merge approval card: the repo, PR, head SHA and merge method
// the operator approves, plus the advisory that justifies it.
type SecurityCVEMergeApprovalDetails struct {
	Repo         string `json:"repo"`
	PRNumber     int    `json:"pr_number"`
	HeadSHA      string `json:"head_sha"`
	MergeMethod  string `json:"merge_method"`
	Gate         string `json:"gate"`
	Reason       string `json:"reason,omitempty"`
	AdvisoryID   string `json:"advisory_id,omitempty"`
	Severity     string `json:"severity,omitempty"`
	PackageName  string `json:"package_name,omitempty"`
	FixedVersion string `json:"fixed_version,omitempty"`
	Fingerprint  string `json:"fingerprint,omitempty"`
	Title        string `json:"title,omitempty"`
	URL          string `json:"url,omitempty"`
}

// JSON returns the card payload as a compact JSON string.
func (d SecurityCVEMergeApprovalDetails) JSON() (string, error) {
	b, err := json.Marshal(d)
	return string(b), err
}

// ParseSecurityCVEMergeApprovalDetails decodes and validates a card payload,
// failing closed on any missing or invalid pinned field.
func ParseSecurityCVEMergeApprovalDetails(raw string) (SecurityCVEMergeApprovalDetails, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return SecurityCVEMergeApprovalDetails{}, errors.New("security-cve-merge details must be a JSON object")
	}
	var d SecurityCVEMergeApprovalDetails
	if err := json.Unmarshal([]byte(trimmed), &d); err != nil {
		return SecurityCVEMergeApprovalDetails{}, errors.New("invalid security-cve-merge details")
	}
	d.Repo = strings.TrimSpace(d.Repo)
	d.HeadSHA = strings.TrimSpace(d.HeadSHA)
	switch {
	case d.Repo == "":
		return SecurityCVEMergeApprovalDetails{}, errors.New("security-cve-merge details missing repo")
	case d.PRNumber <= 0:
		return SecurityCVEMergeApprovalDetails{}, errors.New("security-cve-merge details missing valid pr_number")
	case d.HeadSHA == "":
		return SecurityCVEMergeApprovalDetails{}, errors.New("security-cve-merge details missing head_sha")
	case d.MergeMethod != "squash" && d.MergeMethod != "merge" && d.MergeMethod != "rebase":
		return SecurityCVEMergeApprovalDetails{}, errors.New("security-cve-merge details has invalid merge_method")
	case d.Gate != GateMajor && d.Gate != GateGuardrail && d.Gate != GateReleaseTrain:
		return SecurityCVEMergeApprovalDetails{}, errors.New("security-cve-merge details has invalid gate")
	}
	return d, nil
}

// SecurityCVEMergeCardID returns the deterministic approval_id for one PR at
// one head SHA, so a re-triage ensures the same card and a moved head yields
// a new one.
func SecurityCVEMergeCardID(repo string, prNumber int, headSHA string) string {
	sum := sha256.Sum256([]byte(
		strings.ToLower(strings.TrimSpace(repo)) + "\x00" +
			strconv.Itoa(prNumber) + "\x00" +
			strings.ToLower(strings.TrimSpace(headSHA)),
	))
	return fmt.Sprintf("security-cve-merge-%d-%s", prNumber, hex.EncodeToString(sum[:6]))
}

// CardIsStale reports whether a security-cve-merge card should be withdrawn:
// its PR is gone (closed or merged; current is nil) or its head moved off the
// pinned SHA. SecurityFlow owns this withdrawal for its own card kind only.
func CardIsStale(d SecurityCVEMergeApprovalDetails, current *PullRequest) bool {
	if current == nil || current.Number != d.PRNumber {
		return true
	}
	return !strings.EqualFold(strings.TrimSpace(current.HeadSHA), d.HeadSHA)
}
