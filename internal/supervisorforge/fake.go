package supervisorforge

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sync"
)

// FakeMerge is one MergePR call a FakeClient accepted.
type FakeMerge struct {
	Number  int
	HeadSHA string
	Method  MergeMethod
}

// FakeClient is a scripted Client for tests. A non-test file so other
// packages' tests can drive supervisor flows against it; no non-test file
// names its symbols (internal/beads/fake_containment_test.go).
//
// It models gh rather than recording calls: ListOpenPRs filters as gh does,
// MergePR refuses an empty or stale head SHA and then removes the pull request
// from the open list, and the edits change what the next ListOpenPRs reads.
// Its Client methods are safe for concurrent use; tests configure and inspect
// exported fields before and after concurrent runs.
type FakeClient struct {
	mu sync.Mutex

	// PRs is the open pull requests, in list order.
	PRs []PRSummary
	// Files scripts PRFiles by pull request number.
	Files map[int][]string
	// Releases scripts ViewRelease by tag.
	Releases map[string]*ReleaseView
	// Downloads scripts the file names DownloadReleaseAsset "writes", by tag;
	// only those matching the pattern are recorded.
	Downloads map[string][]string

	// Merges records every accepted MergePR, in order.
	Merges []FakeMerge
	// Closed records every ClosePR number; Comments its comments, by number.
	Closed   []int
	Comments map[int]string
	// Reopened records every ReopenPR number.
	Reopened []int
	// Downloaded records the "tag/name" of every asset DownloadReleaseAsset
	// matched.
	Downloaded []string

	// DependabotAlerts scripts ListDependabotAlerts.
	DependabotAlerts []DependabotAlert
	// SecretScanningAlerts scripts ListSecretScanningAlerts.
	SecretScanningAlerts []SecretScanningAlert
	// SecurityAlertsErr, when non-nil, fails ListDependabotAlerts and
	// ListSecretScanningAlerts.
	SecurityAlertsErr error

	// Err, when non-nil, fails every method.
	Err error
}

var _ Client = (*FakeClient)(nil)
var _ SecurityAlertClient = (*FakeClient)(nil)

// NewFakeClient builds an empty FakeClient.
func NewFakeClient() *FakeClient {
	return &FakeClient{
		Files: map[int][]string{}, Releases: map[string]*ReleaseView{},
		Downloads: map[string][]string{}, Comments: map[int]string{},
	}
}

func (f *FakeClient) find(number int) (int, error) {
	if f.Err != nil {
		return -1, f.Err
	}
	for i, pr := range f.PRs {
		if pr.Number == number {
			return i, nil
		}
	}
	return -1, fmt.Errorf("fake: pull request %d is not open", number)
}

// ListOpenPRs is PRs filtered by authors and labels, as the real client does.
func (f *FakeClient) ListOpenPRs(_ context.Context, _ string, authors, labels []string) ([]PRSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	out := []PRSummary{}
	for _, pr := range f.PRs {
		if matchesAuthor(pr.Author, authors) && matchesLabel(pr.Labels, labels) {
			pr.Labels = slices.Clone(pr.Labels)
			out = append(out, pr)
		}
	}
	return out, nil
}

// PRFiles is the Files entry for number.
func (f *FakeClient) PRFiles(_ context.Context, _ string, number int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.find(number); err != nil {
		return nil, err
	}
	return slices.Clone(f.Files[number]), nil
}

// EditPRTitle changes the open pull request's title.
func (f *FakeClient) EditPRTitle(_ context.Context, _ string, number int, title string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.find(number)
	if err != nil {
		return err
	}
	f.PRs[i].Title = title
	return nil
}

// EditPRBody changes the open pull request's body.
func (f *FakeClient) EditPRBody(_ context.Context, _ string, number int, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.find(number)
	if err != nil {
		return err
	}
	f.PRs[i].Body = body
	return nil
}

// MergePR applies the real refusal rules, refuses a headSHA that is not the
// pull request's current head, and removes the pull request from PRs.
func (f *FakeClient) MergePR(_ context.Context, _ string, number int, headSHA string, method MergeMethod) error {
	if _, err := validateMerge(number, headSHA, method); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.find(number)
	if err != nil {
		return err
	}
	if f.PRs[i].HeadSHA != headSHA {
		return fmt.Errorf("fake: pull request %d head is not %s", number, headSHA)
	}
	f.Merges = append(f.Merges, FakeMerge{Number: number, HeadSHA: headSHA, Method: method})
	f.PRs = slices.Delete(f.PRs, i, i+1)
	return nil
}

// ClosePR records the close and removes the pull request from PRs.
func (f *FakeClient) ClosePR(_ context.Context, _ string, number int, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, err := f.find(number)
	if err != nil {
		return err
	}
	f.Closed = append(f.Closed, number)
	if comment != "" {
		f.Comments[number] = comment
	}
	f.PRs = slices.Delete(f.PRs, i, i+1)
	return nil
}

// ReopenPR records the reopen.
func (f *FakeClient) ReopenPR(_ context.Context, _ string, number int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	f.Reopened = append(f.Reopened, number)
	return nil
}

// ViewRelease is the Releases entry for tag.
func (f *FakeClient) ViewRelease(_ context.Context, _ string, tag string) (*ReleaseView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	view, ok := f.Releases[tag]
	if !ok {
		return nil, fmt.Errorf("fake: release %q not found", tag)
	}
	copied := *view
	copied.Assets = slices.Clone(view.Assets)
	return &copied, nil
}

// DownloadReleaseAsset records every Downloads entry for tag matching pattern;
// no match is an error, as with gh.
func (f *FakeClient) DownloadReleaseAsset(_ context.Context, _ string, tag, pattern, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if _, ok := f.Releases[tag]; !ok {
		return fmt.Errorf("fake: release %q not found", tag)
	}
	matched := false
	for _, name := range f.Downloads[tag] {
		if ok, _ := path.Match(pattern, name); ok {
			f.Downloaded = append(f.Downloaded, tag+"/"+name)
			matched = true
		}
	}
	if !matched {
		return fmt.Errorf("fake: no asset of %q matches %q", tag, pattern)
	}
	return nil
}

// ListDependabotAlerts returns the scripted DependabotAlerts.
func (f *FakeClient) ListDependabotAlerts(_ context.Context, _ string) ([]DependabotAlert, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	if f.SecurityAlertsErr != nil {
		return nil, f.SecurityAlertsErr
	}
	return slices.Clone(f.DependabotAlerts), nil
}

// ListSecretScanningAlerts returns the scripted SecretScanningAlerts.
func (f *FakeClient) ListSecretScanningAlerts(_ context.Context, _ string) ([]SecretScanningAlert, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	if f.SecurityAlertsErr != nil {
		return nil, f.SecurityAlertsErr
	}
	out := make([]SecretScanningAlert, len(f.SecretScanningAlerts))
	for i, a := range f.SecretScanningAlerts {
		a.Locations = slices.Clone(a.Locations)
		out[i] = a
	}
	return out, nil
}
