package selection

import (
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
)

// beadOpts collects bead()'s optional overrides. Go has no keyword
// arguments, so these are an option struct (here, a set of functional options
// over one), never a pile of positional parameters or a variadic list of bare
// values.
//
// Priority is a *int, exactly as beads.Record carries it: nil is a bead with
// no priority.
type beadOpts struct {
	Priority   *int
	Labels     []string
	NullLabels bool // no labels at all — bd's JSON null
	Domain     string
	Status     string
	IssueType  string
	Parent     string
	CreatedAt  string
}

// beadOpt mutates a beadOpts in place.
type beadOpt func(*beadOpts)

func withPriority(p int) beadOpt { return func(o *beadOpts) { o.Priority = &p } }

// withLabels sets an explicit label list, overriding the
// ["auto"] default.
func withLabels(labels ...string) beadOpt {
	return func(o *beadOpts) { o.Labels = labels }
}

// withNullLabels leaves Labels nil — what `bd` emits for a bead with no
// labels (absent labels are null, not []).
func withNullLabels() beadOpt { return func(o *beadOpts) { o.NullLabels = true } }

func withDomain(domain string) beadOpt { return func(o *beadOpts) { o.Domain = domain } }
func withStatus(status string) beadOpt { return func(o *beadOpts) { o.Status = status } }
func withIssueType(issueType string) beadOpt {
	return func(o *beadOpts) { o.IssueType = issueType }
}
func withParent(parent string) beadOpt { return func(o *beadOpts) { o.Parent = parent } }
func withCreatedAt(createdAt string) beadOpt {
	return func(o *beadOpts) { o.CreatedAt = createdAt }
}

// bead is the whole suite's single builder, shared with
// pkg-selection-focus (which adds its own helpers to its own files, never
// to this one — see this package's spec).
//
// Deliberately shared: separate copies with different label defaults are how a
// regression in the opt-in gate hides (a test
// that meant to prove "labelled beads are taken" passing because its local
// default happened to carry a different label).
//
// Defaults: id as given, title "Do a thing", priority 1, labels ["auto"],
// status "open", created_at "2026-01-01". withDomain appends the
// domain:<value> pair on top, for the domain-scoped tests.
func bead(beadID string, opts ...beadOpt) beads.Record {
	one := 1
	o := beadOpts{Priority: &one, Labels: []string{"auto"}, Status: "open", CreatedAt: "2026-01-01"}
	for _, opt := range opts {
		opt(&o)
	}

	// The domain label is applied after the null-labels reset, so a domain
	// option turns even a null-labels record into a one-element list.
	labels := append([]string{}, o.Labels...)
	if o.NullLabels {
		labels = nil
	}
	if o.Domain != "" {
		labels = append(append([]string{}, labels...), "domain:"+o.Domain)
	}
	return beads.Record{
		ID:        beadID,
		Title:     "Do a thing",
		Status:    o.Status,
		Priority:  o.Priority,
		Labels:    labels,
		CreatedAt: o.CreatedAt,
		IssueType: o.IssueType,
		Parent:    o.Parent,
	}
}

// defaultSelection returns config.DefaultSelection() with per-test
// overrides applied.
func defaultSelection(overrides func(*config.Selection)) config.Selection {
	cfg := config.DefaultSelection()
	if overrides != nil {
		overrides(&cfg)
	}
	return cfg
}

// set builds a lookup set from a list of bead ids — the Go twin of
// `set(exclude_ids)`/`set(ignore_ids)`, which selectUnfocused's taken/
// ignored parameters expect pre-built.
func set(ids ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}
