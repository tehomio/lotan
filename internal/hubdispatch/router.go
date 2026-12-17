package hubdispatch

import (
	"cmp"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/hubpb"
)

// Capability label prefixes a bead may carry to constrain which worker runs
// it. A dimension the bead does not name matches every worker.
const (
	LabelHarness   = "harness:"
	LabelProvider  = "provider:"
	LabelModel     = "model:"
	LabelOS        = "os:"
	LabelArch      = "arch:"
	LabelWorkerTag = "worker-tag:"
)

// Requirements are a bead's capability constraints, read from its labels.
// Within harnesses, providers, models, OS and arch any one listed value
// suffices; every listed worker tag is required.
type Requirements struct {
	Harnesses []string
	Providers []string
	Models    []string
	OS        []string
	Arch      []string
	Tags      []string
}

// RequirementsOf extracts capability requirements from bead labels
// (harness:<name>, provider:<name>, model:<name>, os:<goos>, arch:<goarch>,
// worker-tag:<tag>), case-insensitively.
func RequirementsOf(labels []string) Requirements {
	var r Requirements
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		for _, dim := range []struct {
			prefix string
			dst    *[]string
		}{
			{LabelHarness, &r.Harnesses}, {LabelProvider, &r.Providers}, {LabelModel, &r.Models},
			{LabelOS, &r.OS}, {LabelArch, &r.Arch}, {LabelWorkerTag, &r.Tags},
		} {
			if v, ok := strings.CutPrefix(l, dim.prefix); ok && v != "" {
				*dim.dst = append(*dim.dst, v)
				break
			}
		}
	}
	return r
}

// SatisfiedBy reports whether a worker advertising c may run the bead.
func (r Requirements) SatisfiedBy(c *hubpb.WorkerCapabilities) bool {
	anyOf := func(want []string, have ...string) bool {
		if len(want) == 0 {
			return true
		}
		for _, h := range have {
			if slices.Contains(want, strings.ToLower(strings.TrimSpace(h))) {
				return true
			}
		}
		return false
	}
	if !anyOf(r.Harnesses, c.GetHarnesses()...) || !anyOf(r.Providers, c.GetProviders()...) ||
		!anyOf(r.Models, c.GetModels()...) || !anyOf(r.OS, c.GetOs()) || !anyOf(r.Arch, c.GetArch()) {
		return false
	}
	for _, tag := range r.Tags {
		if !anyOf([]string{tag}, c.GetTags()...) {
			return false
		}
	}
	return true
}

// workerState is an attached worker as the router sees it.
type workerState struct {
	Worker
	// capacityKnown is set by the first WorkerCapacity; until then the
	// worker receives no lease.
	capacityKnown bool
	freeSlots     int
	hold          string
}

// available reports whether w may take a new lease at all.
func (w *workerState) available() bool {
	return w.capacityKnown && w.freeSlots > 0 && w.hold == ""
}

// pickWorker returns the best eligible worker for a bead with req, or nil:
// most free slots first, then fewest active leases, then client id.
// skip excludes a worker (one that refused this bead recently).
func pickWorker(workers []*workerState, req Requirements, active map[string]int, skip func(clientID string) bool) *workerState {
	var best *workerState
	for _, w := range workers {
		if !w.available() || !req.SatisfiedBy(w.Capabilities) || skip(w.ClientID) {
			continue
		}
		if best == nil || cmp.Or(
			cmp.Compare(w.freeSlots, best.freeSlots),
			cmp.Compare(active[best.ClientID], active[w.ClientID]),
			cmp.Compare(best.ClientID, w.ClientID),
		) > 0 {
			best = w
		}
	}
	return best
}
