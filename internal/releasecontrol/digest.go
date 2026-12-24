package releasecontrol

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ApproveKind is the approval card that binds a release run to the digest of
// its plan contents when the plan approval did not cover that digest, or when
// the contents changed after it. Approving it lets the run merge, release and
// roll out, so the hub holds it as a dangerous approval.
const ApproveKind = "release-control-approve"

// DigestInput is everything one plan approval covers: the plan contents plus
// the risk class and migration numbers of the plan and of each pull request.
// Head SHAs are deliberately absent: a head that moves through a hub sync, a
// planned conflict fix or a fix bead keeps the approval, but must pass every
// gate again.
type DigestInput struct {
	Control Control
	// RiskClass is the plan's train kind (patch, batchable or solo).
	RiskClass string
	// MigrationVersions are the database migrations the plan adds.
	MigrationVersions []int
	// Items holds the risk class and migrations of each planned pull request.
	Items []ItemRisk
}

// ItemRisk is the risk class and migrations of one planned pull request.
type ItemRisk struct {
	PR                int
	RiskClass         string
	MigrationVersions []int
}

type canonicalItemRisk struct {
	PR                int    `json:"pr"`
	RiskClass         string `json:"riskClass"`
	MigrationVersions []int  `json:"migrationVersions"`
}

type canonicalInput struct {
	Control           Control             `json:"control"`
	RiskClass         string              `json:"riskClass"`
	MigrationVersions []int               `json:"migrationVersions"`
	Items             []canonicalItemRisk `json:"items"`
}

func (in DigestInput) canonical() canonicalInput {
	c := in.Control.Normalize()
	slices.SortFunc(c.Companions, func(a, b Companion) int {
		return cmp.Or(cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.PR, b.PR))
	})
	slices.SortFunc(c.HostSettings, func(a, b HostSetting) int {
		return cmp.Or(cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.Key, b.Key))
	})
	out := canonicalInput{
		Control:           c,
		RiskClass:         strings.ToLower(strings.TrimSpace(in.RiskClass)),
		MigrationVersions: sortedSet(in.MigrationVersions),
		Items:             []canonicalItemRisk{},
	}
	for _, r := range in.Items {
		out.Items = append(out.Items, canonicalItemRisk{
			PR: r.PR, RiskClass: strings.ToLower(strings.TrimSpace(r.RiskClass)), MigrationVersions: sortedSet(r.MigrationVersions),
		})
	}
	slices.SortFunc(out.Items, func(a, b canonicalItemRisk) int { return cmp.Compare(a.PR, b.PR) })
	return out
}

func sortedSet(v []int) []int {
	out := slices.Clone(v)
	slices.Sort(out)
	out = slices.Compact(out)
	if out == nil {
		out = []int{}
	}
	return out
}

// Digest returns "sha256:<hex>" over the canonical form of in. Items and
// operator steps keep their order, which is their run order; companions, host
// settings and migrations are sets. Any change to what the approval covers,
// including a risk class that changes either way, yields a new digest.
func Digest(in DigestInput) string {
	raw, err := json.Marshal(in.canonical())
	if err != nil { // a struct of strings and ints always marshals
		panic(fmt.Sprintf("releasecontrol: canonical digest input: %v", err))
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Approved reports whether in still matches an approval of approvedDigest.
func Approved(approvedDigest string, in DigestInput) bool {
	d := strings.TrimSpace(approvedDigest)
	return d != "" && d == Digest(in)
}

// Diff lists, in words, what changed between the approved input and the
// current one, for the card that replaces the approval. It is empty exactly
// when the digests match.
func Diff(approved, current DigestInput) []string {
	a, b := approved.canonical(), current.canonical()
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if a.RiskClass != b.RiskClass {
		add("risk class changed from %s to %s", orNone(a.RiskClass), orNone(b.RiskClass))
	}
	if !slices.Equal(a.MigrationVersions, b.MigrationVersions) {
		add("migrations changed from %v to %v", a.MigrationVersions, b.MigrationVersions)
	}
	ar, br := riskByPR(a.Items), riskByPR(b.Items)
	for _, pr := range unionKeys(ar, br) {
		x, y := ar[pr], br[pr]
		if x.RiskClass != y.RiskClass {
			add("risk class of #%d changed from %s to %s", pr, orNone(x.RiskClass), orNone(y.RiskClass))
		}
		if added := missing(y.MigrationVersions, x.MigrationVersions); len(added) > 0 {
			add("#%d gained migrations %v", pr, added)
		}
		if removed := missing(x.MigrationVersions, y.MigrationVersions); len(removed) > 0 {
			add("#%d dropped migrations %v", pr, removed)
		}
	}
	diffList(&out, "item", a.Control.Items, b.Control.Items, func(i Item) string { return itemLabel(i) + " coupling " + orNone(i.Coupling) + minVersionNote(i) })
	diffList(&out, "companion", a.Control.Companions, b.Control.Companions, func(c Companion) string { return c.Repo + "#" + strconv.Itoa(c.PR) + " (" + c.Kind + ")" })
	diffList(&out, "operator step", a.Control.OperatorSteps, b.Control.OperatorSteps, func(o OperatorStep) string { return o.Target + " after " + string(o.After) })
	diffList(&out, "host setting", a.Control.HostSettings, b.Control.HostSettings, func(h HostSetting) string {
		return h.Repo + " " + h.Key + "=" + h.Value + " from " + h.MinVersion
	})
	if a.Control.SoakMinutes != b.Control.SoakMinutes {
		add("soak changed from %d to %d minutes", a.Control.SoakMinutes, b.Control.SoakMinutes)
	}
	if a.Control.DatabaseRollback != b.Control.DatabaseRollback {
		add("database rollback changed from %s to %s", a.Control.DatabaseRollback, b.Control.DatabaseRollback)
	}
	if a.Control.EarlyHostGroup != b.Control.EarlyHostGroup {
		add("early host group changed from %s to %s", orNone(a.Control.EarlyHostGroup), orNone(b.Control.EarlyHostGroup))
	}
	if len(out) == 0 && Digest(approved) != Digest(current) {
		add("the order of items or operator steps changed")
	}
	return out
}

// itemLabel names an item with its epic too, so a changed epic shows.
func itemLabel(i Item) string {
	if i.PR > 0 && i.Epic != "" {
		return i.Name() + " (" + i.Epic + ")"
	}
	return i.Name()
}

func minVersionNote(i Item) string {
	if i.MinClientVersion == "" {
		return ""
	}
	return ", workers from " + i.MinClientVersion
}

func diffList[T any](out *[]string, what string, a, b []T, name func(T) string) {
	an, bn := names(a, name), names(b, name)
	for _, n := range bn {
		if !slices.Contains(an, n) {
			*out = append(*out, fmt.Sprintf("added %s %s", what, n))
		}
	}
	for _, n := range an {
		if !slices.Contains(bn, n) {
			*out = append(*out, fmt.Sprintf("removed %s %s", what, n))
		}
	}
}

func names[T any](v []T, name func(T) string) []string {
	out := make([]string, len(v))
	for i, x := range v {
		out[i] = name(x)
	}
	return out
}

func riskByPR(v []canonicalItemRisk) map[int]canonicalItemRisk {
	m := make(map[int]canonicalItemRisk, len(v))
	for _, r := range v {
		m[r.PR] = r
	}
	return m
}

func unionKeys(a, b map[int]canonicalItemRisk) []int {
	var out []int
	for k := range a {
		out = append(out, k)
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func missing(have, from []int) []int {
	var out []int
	for _, v := range have {
		if !slices.Contains(from, v) {
			out = append(out, v)
		}
	}
	return out
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
