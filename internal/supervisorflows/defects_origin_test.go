package supervisorflows

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
)

func TestCorrelateDeployOriginOnlyNamesAnEpicTheTrackerConfirms(t *testing.T) {
	const sha = "abc1234def5678abc1234def5678abc1234def56"
	attested := func(id, parent, commit string) beads.Record {
		meta, _ := json.Marshal(map[string]any{DeployAttestationMetadataKey: DeployAttestation{
			Schema: DeployAttestationSchema, Verdict: string(DeployApproved), ApprovedAt: time.Unix(0, 0),
			Scope: DeployApprovalScope{Commit: commit},
		}})
		return beads.Record{ID: id, Parent: parent, IssueType: "task", Labels: []string{"deploy"}, Metadata: meta}
	}
	tracker := map[string]beads.Record{
		"lotan-ep1":    {ID: "lotan-ep1", IssueType: "epic"},
		"lotan-ep2":    {ID: "lotan-ep2", IssueType: "epic"},
		"lotan-ep1.3":  {ID: "lotan-ep1.3", IssueType: "task", Parent: "lotan-ep1"},
		"lotan-dep1":   {ID: "lotan-dep1", IssueType: "task", Parent: "lotan-ep1.3"},
		"lotan-orphan": {ID: "lotan-orphan", IssueType: "task"},
		"lotan-bug9":   {ID: "lotan-bug9", IssueType: "bug"},
		// standalone bd: `bd show --json` names the parent only as a
		// show-shape parent-child dependency.
		"lotan-dep2": {ID: "lotan-dep2", IssueType: "task", Dependencies: []beads.Dependency{
			{ID: "lotan-ep2", DependencyType: "parent-child"},
		}},
	}
	cases := []struct {
		name     string
		q        DeployOriginQuery
		subject  string
		deploys  []beads.Record
		want     DeployOrigin
		wantNone bool
	}{
		{name: "the soak's deploy bead walks up to its epic", q: DeployOriginQuery{DeploySHA: sha, DeployBeadID: "lotan-dep1"},
			want: DeployOrigin{Epic: "lotan-ep1", Via: OriginViaDeployBead}},
		{name: "a show-shape parent-child dependency walks up to its epic", q: DeployOriginQuery{DeploySHA: sha, DeployBeadID: "lotan-dep2"},
			want: DeployOrigin{Epic: "lotan-ep2", Via: OriginViaDeployBead}},
		{name: "a deploy attestation naming the commit", q: DeployOriginQuery{DeploySHA: sha},
			deploys: []beads.Record{attested("lotan-dep7", "lotan-ep2", sha[:12]), attested("lotan-dep8", "lotan-ep1", "fff0000")},
			want:    DeployOrigin{Epic: "lotan-ep2", Via: OriginViaAttestation}},
		{name: "a squash merge subject's scope", q: DeployOriginQuery{DeploySHA: sha}, subject: "feat(ep1): [epic] checkout revamp (#477)",
			want: DeployOrigin{Epic: "lotan-ep1", Via: OriginViaMergeCommit}},
		{name: "a merged pull request's epic branch", q: DeployOriginQuery{DeploySHA: sha}, subject: "Merge pull request #510 from o/epic/lotan-ep2",
			want: DeployOrigin{Epic: "lotan-ep2", Via: OriginViaMergeCommit}},
		{name: "a child bead names its epic and itself", q: DeployOriginQuery{DeploySHA: sha}, subject: "fix(cart): bound the index (lotan-ep1.3) (#9)",
			want: DeployOrigin{Epic: "lotan-ep1", Bead: "lotan-ep1.3", Via: OriginViaMergeCommit}},
		{name: "a bead outside any epic is its own origin", q: DeployOriginQuery{DeploySHA: sha}, subject: "fix: stop the panic (lotan-bug9) (#12)",
			want: DeployOrigin{Bead: "lotan-bug9", Via: OriginViaMergeCommit}},
		{name: "two epics in one subject are ambiguous", q: DeployOriginQuery{DeploySHA: sha}, subject: "chore: lotan-ep1 and lotan-ep2 (#13)", wantNone: true},
		{name: "a deploy bead without an epic and an unknown subject", q: DeployOriginQuery{DeploySHA: sha, DeployBeadID: "lotan-orphan"},
			subject: "chore(main): release 1.2.3 (#14)", wantNone: true},
		{name: "a subject naming no tracked bead", q: DeployOriginQuery{DeploySHA: sha}, subject: "fix(lotan-nope): x (#15)", wantNone: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := DeployOriginSources{
				Show: func(id string) (beads.Record, error) {
					if r, ok := tracker[id]; ok {
						return r, nil
					}
					for _, r := range c.deploys {
						if r.ID == id {
							return r, nil
						}
					}
					return beads.Record{}, fmt.Errorf("%s: %w", id, beads.ErrNotFound)
				},
				DeployBeads:   func() ([]beads.Record, error) { return c.deploys, nil },
				CommitSubject: func(string) (string, error) { return c.subject, nil },
				IDPrefix:      "lotan",
			}
			got, err := CorrelateDeployOrigin(src, c.q)
			if err != nil {
				t.Fatalf("CorrelateDeployOrigin: %v", err)
			}
			if c.wantNone {
				if got.Found() {
					t.Fatalf("origin %+v, want none: an epic is never guessed", got)
				}
				return
			}
			if got != c.want {
				t.Fatalf("origin %+v, want %+v", got, c.want)
			}
		})
	}
}
