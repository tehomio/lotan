package beads

import (
	"slices"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
)

// CreateRequest describes a child bead to create via Creator.CreateChild.
type CreateRequest struct {
	// Title is required and trimmed before dispatch.
	Title       string
	Description string
	// IssueType defaults to "task" when empty.
	IssueType string
	// Priority is 0..4 when non-nil; nil uses bd's default.
	Priority *int
	// Labels are trimmed, non-empty, deduplicated in order.
	Labels []string
	// Parent is the parent epic/bead ID for a hierarchical child.
	Parent string
	// Blockers are existing bead IDs that block the new bead.
	Blockers []string
}

// Creator is the narrow bead-creation surface implemented by *CLI and *Fake
// without widening Client for existing implementers.
type Creator interface {
	CreateChild(req CreateRequest) (Record, error)
}

var _ Creator = (*CLI)(nil)

// CreateChild creates one bead via `bd create --json ... -- <title>` and
// returns the decoded record.
func (c *CLI) CreateChild(req CreateRequest) (Record, error) {
	norm, err := normalizeCreateRequest(req)
	if err != nil {
		return Record{}, err
	}
	flags := []string{"--json", "--type=" + norm.IssueType}
	if norm.Parent != "" {
		flags = append(flags, "--parent="+norm.Parent)
	}
	if norm.Priority != nil {
		flags = append(flags, "--priority="+strconv.Itoa(*norm.Priority))
	}
	if norm.Description != "" {
		flags = append(flags, "--description="+norm.Description)
	}
	if len(norm.Labels) > 0 {
		flags = append(flags, "--labels="+strings.Join(norm.Labels, ","))
	}
	if len(norm.Blockers) > 0 {
		deps := make([]string, len(norm.Blockers))
		for i, id := range norm.Blockers {
			deps[i] = "blocked-by:" + id
		}
		flags = append(flags, "--deps="+strings.Join(deps, ","))
	}
	records, err := c.json(beadArgv("create", flags, norm.Title))
	if err != nil {
		return Record{}, err
	}
	if len(records) == 0 {
		return Record{}, errs.Beadsf("create: bd create returned no record")
	}
	rec := records[0]
	if rec.Parent == "" && norm.Parent != "" {
		rec.Parent = norm.Parent
	}
	return rec, nil
}

func normalizeCreateRequest(req CreateRequest) (CreateRequest, error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		return CreateRequest{}, errs.Beadsf("create: empty title")
	}
	issueType := strings.TrimSpace(req.IssueType)
	if issueType == "" {
		issueType = "task"
	}
	parent := strings.TrimSpace(req.Parent)
	if parent != "" && !ValidID(parent) {
		return CreateRequest{}, errs.Beadsf("create: invalid parent id %q", req.Parent)
	}
	var priority *int
	if req.Priority != nil {
		if *req.Priority < 0 || *req.Priority > 4 {
			return CreateRequest{}, errs.Beadsf("create: invalid priority %d", *req.Priority)
		}
		p := *req.Priority
		priority = &p
	}
	labels := cleanUniqueStrings(req.Labels)
	for _, label := range labels {
		if strings.ContainsRune(label, ',') {
			return CreateRequest{}, errs.Beadsf("create: invalid label %q (contains ',')", label)
		}
	}
	blockers := cleanUniqueStrings(req.Blockers)
	for _, id := range blockers {
		if !ValidID(id) {
			return CreateRequest{}, errs.Beadsf("create: invalid blocker id %q", id)
		}
	}
	return CreateRequest{
		Title:       title,
		Description: req.Description,
		IssueType:   issueType,
		Priority:    priority,
		Labels:      labels,
		Parent:      parent,
		Blockers:    blockers,
	}, nil
}

func cleanUniqueStrings(in []string) []string {
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || slices.Contains(out, s) {
			continue
		}
		out = append(out, s)
	}
	return out
}
