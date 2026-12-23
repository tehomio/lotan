package supervisorflows

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
)

func TestCorrelateDeployOriginOnlyNamesAnEpicTheTrackerConfirms(t *testing.T) {
	const (
		sha     = "abc1234def5678abc1234def5678abc1234def56"
		relSHA  = "1111111222222233333334444444555555566666"
		fileSHA = "aaaaaaa222222233333334444444555555566666"
		headSHA = "9999999888888877777776666666555555544444"
	)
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
		name       string
		q          DeployOriginQuery
		subject    string
		subjects   map[string]string
		releases   map[string]string
		files      map[string]string
		head       string
		deploys    []beads.Record
		want       DeployOrigin
		wantCommit string
		wantNone   bool
	}{
		{name: "the soak's deploy bead walks up to its epic", q: DeployOriginQuery{DeploySHA: sha, DeployBeadID: "lotan-dep1"},
			want: DeployOrigin{Epic: "lotan-ep1", Commit: sha, Via: OriginViaDeployBead}},
		{name: "a show-shape parent-child dependency walks up to its epic", q: DeployOriginQuery{DeploySHA: sha, DeployBeadID: "lotan-dep2"},
			want: DeployOrigin{Epic: "lotan-ep2", Commit: sha, Via: OriginViaDeployBead}},
		{name: "a deploy attestation naming the commit", q: DeployOriginQuery{DeploySHA: sha},
			deploys: []beads.Record{attested("lotan-dep7", "lotan-ep2", sha[:12]), attested("lotan-dep8", "lotan-ep1", "fff0000")},
			want:    DeployOrigin{Epic: "lotan-ep2", Commit: sha, Via: OriginViaAttestation}},
		{name: "a squash merge subject's scope", q: DeployOriginQuery{DeploySHA: sha}, subject: "feat(ep1): [epic] checkout revamp (#477)",
			want: DeployOrigin{Epic: "lotan-ep1", Commit: sha, Via: OriginViaMergeCommit}},
		{name: "a merged pull request's epic branch", q: DeployOriginQuery{DeploySHA: sha}, subject: "Merge pull request #510 from o/epic/lotan-ep2",
			want: DeployOrigin{Epic: "lotan-ep2", Commit: sha, Via: OriginViaMergeCommit}},
		{name: "a child bead names its epic and itself", q: DeployOriginQuery{DeploySHA: sha}, subject: "fix(cart): bound the index (lotan-ep1.3) (#9)",
			want: DeployOrigin{Epic: "lotan-ep1", Bead: "lotan-ep1.3", Commit: sha, Via: OriginViaMergeCommit}},
		{name: "a bead outside any epic is its own origin", q: DeployOriginQuery{DeploySHA: sha}, subject: "fix: stop the panic (lotan-bug9) (#12)",
			want: DeployOrigin{Bead: "lotan-bug9", Commit: sha, Via: OriginViaMergeCommit}},
		{name: "release version tag resolves to its epic", q: DeployOriginQuery{ReleaseVersion: "web@v0.17.0"},
			releases: map[string]string{"web@v0.17.0": relSHA}, subjects: map[string]string{relSHA: "feat(ep1): ship checkout (#480)"},
			want: DeployOrigin{Epic: "lotan-ep1", Commit: relSHA, Via: OriginViaReleaseVersion}},
		{name: "release version with inline sha resolves without git tag lookup", q: DeployOriginQuery{ReleaseVersion: "web@" + relSHA},
			subjects: map[string]string{relSHA: "feat(ep2): ship cart (#481)"},
			want:     DeployOrigin{Epic: "lotan-ep2", Commit: relSHA, Via: OriginViaReleaseVersion}},
		{name: "stack frame file history resolves to its epic", q: DeployOriginQuery{StackFrames: []string{"app/checkout.ts:42 in submit"}},
			files: map[string]string{"app/checkout.ts": fileSHA}, subjects: map[string]string{fileSHA: "fix(ep1): guard checkout (lotan-ep1.3) (#482)"},
			want: DeployOrigin{Epic: "lotan-ep1", Bead: "lotan-ep1.3", Commit: fileSHA, Via: OriginViaStackFrame}},
		{name: "deployless HEAD naming an epic is not correlated and falls back to commit only", q: DeployOriginQuery{},
			head: headSHA, subjects: map[string]string{headSHA: "feat(ep2): latest (#483)"},
			deploys:  []beads.Record{attested("lotan-dep9", "lotan-ep2", headSHA)},
			wantNone: true, wantCommit: headSHA},
		{name: "deployless pre-epic HEAD returns commit for legacy fallback", q: DeployOriginQuery{},
			head: headSHA, subjects: map[string]string{headSHA: "initial commit"}, wantNone: true, wantCommit: headSHA},
		{name: "two epics in one subject are ambiguous", q: DeployOriginQuery{DeploySHA: sha}, subject: "chore: lotan-ep1 and lotan-ep2 (#13)", wantNone: true, wantCommit: sha},
		{name: "a deploy bead without an epic and an unknown subject", q: DeployOriginQuery{DeploySHA: sha, DeployBeadID: "lotan-orphan"},
			subject: "chore(main): release 1.2.3 (#14)", wantNone: true, wantCommit: sha},
		{name: "a subject naming no tracked bead", q: DeployOriginQuery{DeploySHA: sha}, subject: "fix(lotan-nope): x (#15)", wantNone: true, wantCommit: sha},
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
				DeployBeads: func() ([]beads.Record, error) { return c.deploys, nil },
				CommitSubject: func(commit string) (string, error) {
					if s, ok := c.subjects[commit]; ok {
						return s, nil
					}
					return c.subject, nil
				},
				ResolveRelease: func(release string) (string, error) { return c.releases[release], nil },
				FileCommit:     func(path string) (string, error) { return c.files[path], nil },
				HeadCommit:     func() (string, error) { return c.head, nil },
				IDPrefix:       "lotan",
			}
			got, err := CorrelateDeployOrigin(src, c.q)
			if err != nil {
				t.Fatalf("CorrelateDeployOrigin: %v", err)
			}
			if c.wantNone {
				if got.Found() || got.Commit != c.wantCommit || got.Via != "" {
					t.Fatalf("origin %+v, want no epic/bead/via with commit %q", got, c.wantCommit)
				}
				return
			}
			if got != c.want {
				t.Fatalf("origin %+v, want %+v", got, c.want)
			}
		})
	}
}
