package supervisorflows

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubstore"
)

// FakeDefectBeads is an in-memory DefectBeads for tests: filed beads get
// sequential ids (fix-1, fix-2, ...), Close marks one closed, and
// AnnotateDefectOrigin updates the filed spec in place through the real
// AnnotateDefectOrigin, so Specs shows the bead as the tracker would.
type FakeDefectBeads struct {
	mu     sync.Mutex
	Filed  []DefectBeadSpec
	closed map[string]bool
	// FileErr fails every FileDefectBead.
	FileErr error
	// AnnotateErr fails every AnnotateDefectOrigin.
	AnnotateErr error
}

// FileDefectBead implements DefectBeads.
func (f *FakeDefectBeads) FileDefectBead(_ context.Context, _ DefectsTarget, spec DefectBeadSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FileErr != nil {
		return "", f.FileErr
	}
	f.Filed = append(f.Filed, spec)
	return fmt.Sprintf("fix-%d", len(f.Filed)), nil
}

// DefectBeadClosed implements DefectBeads.
func (f *FakeDefectBeads) DefectBeadClosed(_ context.Context, _ DefectsTarget, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed[id], nil
}

// AnnotateDefectOrigin implements DefectBeads.
func (f *FakeDefectBeads) AnnotateDefectOrigin(_ context.Context, _ DefectsTarget, id string, o defects.Origin) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.AnnotateErr != nil {
		return f.AnnotateErr
	}
	return AnnotateDefectOrigin(fakeSpecWriter{f}, id, o)
}

// spec returns the filed spec of bead id; the caller holds f.mu.
func (f *FakeDefectBeads) spec(id string) (*DefectBeadSpec, error) {
	var n int
	if _, err := fmt.Sscanf(id, "fix-%d", &n); err != nil || n < 1 || n > len(f.Filed) {
		return nil, fmt.Errorf("%s: %w", id, beads.ErrNotFound)
	}
	return &f.Filed[n-1], nil
}

// fakeSpecWriter is the DefectOriginBeadWriter over FakeDefectBeads' specs.
type fakeSpecWriter struct{ f *FakeDefectBeads }

func (w fakeSpecWriter) Show(id string) (beads.Record, error) {
	s, err := w.f.spec(id)
	if err != nil {
		return beads.Record{}, err
	}
	rec := beads.Record{ID: id, Labels: slices.Clone(s.Labels), Metadata: slices.Clone(s.Metadata)}
	for _, target := range s.CausedBy {
		rec.Dependencies = append(rec.Dependencies, beads.Dependency{IssueID: id, DependsOnID: target, Type: beads.CausedByDependency})
	}
	return rec, nil
}

func (w fakeSpecWriter) AddDep(id, target, depType string) error {
	s, err := w.f.spec(id)
	if err != nil {
		return err
	}
	if depType != beads.CausedByDependency {
		return fmt.Errorf("fake defect beads: unsupported dependency type %q", depType)
	}
	if !slices.Contains(s.CausedBy, target) {
		s.CausedBy = append(s.CausedBy, target)
	}
	return nil
}

func (w fakeSpecWriter) SetMetadata(id string, meta json.RawMessage) error {
	s, err := w.f.spec(id)
	if err == nil {
		s.Metadata = slices.Clone(meta)
	}
	return err
}

func (w fakeSpecWriter) AddLabel(id, label string) error {
	s, err := w.f.spec(id)
	if err == nil && !slices.Contains(s.Labels, label) {
		s.Labels = append(s.Labels, label)
	}
	return err
}

func (w fakeSpecWriter) RemoveLabel(id, label string) error {
	s, err := w.f.spec(id)
	if err == nil {
		s.Labels = slices.DeleteFunc(s.Labels, func(l string) bool { return l == label })
	}
	return err
}

// Close marks bead id closed, as a merged fix does.
func (f *FakeDefectBeads) Close(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed == nil {
		f.closed = map[string]bool{}
	}
	f.closed[id] = true
}

// Specs returns a copy of every filed spec.
func (f *FakeDefectBeads) Specs() []DefectBeadSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.Filed)
	for i := range out {
		out[i].Labels, out[i].CausedBy = slices.Clone(out[i].Labels), slices.Clone(out[i].CausedBy)
		out[i].Metadata = slices.Clone(out[i].Metadata)
	}
	return out
}

// FakeDefectsRollback is a scripted DefectsRollback that records each call.
type FakeDefectsRollback struct {
	mu      sync.Mutex
	Outcome defects.RollbackOutcome
	Err     error
	Calls   []hubstore.DeploySoak
}

// RollbackSoak implements DefectsRollback.
func (f *FakeDefectsRollback) RollbackSoak(_ context.Context, _ DefectsTarget, soak hubstore.DeploySoak, _ string) (defects.RollbackOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, soak)
	return f.Outcome, f.Err
}

// FakeDefectsReverts is a scripted DefectsRevertSource: it returns Events
// once for any non-empty since and always reports Ref.
type FakeDefectsReverts struct {
	mu     sync.Mutex
	Ref    string
	Events []defects.Event
	Since  []string
}

// RevertEvents implements DefectsRevertSource.
func (f *FakeDefectsReverts) RevertEvents(_ context.Context, _ DefectsTarget, since string) ([]defects.Event, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Since = append(f.Since, since)
	if since == "" {
		return nil, f.Ref, nil
	}
	out := f.Events
	f.Events = nil
	return out, f.Ref, nil
}

// FakeDefectsOrigins is a scripted DefectsOrigins: a query's deploy bead is
// looked up in ByBead, then its commit in BySHA, then release in ByRelease,
// then stack frames in ByFrame, then Head (unless NoHeadFallback); Err fails every call.
type FakeDefectsOrigins struct {
	mu        sync.Mutex
	ByBead    map[string]DeployOrigin
	BySHA     map[string]DeployOrigin
	ByRelease map[string]DeployOrigin
	ByFrame   map[string]DeployOrigin
	Head      DeployOrigin
	Err       error
	Queries   []DeployOriginQuery
}

// DeployOrigin implements DefectsOrigins.
func (f *FakeDefectsOrigins) DeployOrigin(_ context.Context, _ DefectsTarget, q DeployOriginQuery) (DeployOrigin, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Queries = append(f.Queries, q)
	if f.Err != nil {
		return DeployOrigin{}, f.Err
	}
	if o, ok := f.ByBead[q.DeployBeadID]; ok && q.DeployBeadID != "" {
		return o, nil
	}
	if o, ok := f.BySHA[q.DeploySHA]; ok && q.DeploySHA != "" {
		return o, nil
	}
	if o, ok := f.ByRelease[q.ReleaseVersion]; ok && q.ReleaseVersion != "" {
		return o, nil
	}
	for _, frame := range q.StackFrames {
		if o, ok := f.ByFrame[frame]; ok {
			return o, nil
		}
		if p := stackFrameFilePath(frame); p != "" {
			if o, ok := f.ByFrame[p]; ok {
				return o, nil
			}
		}
	}
	if q.DeploySHA == "" && !q.NoHeadFallback {
		return f.Head, nil
	}
	return DeployOrigin{}, nil
}
