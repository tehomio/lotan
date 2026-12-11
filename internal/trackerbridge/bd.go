package trackerbridge

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/process"
)

// BDStore is the Store backed by the `bd` CLI, run in Dir (the directory
// holding the bd workspace).
type BDStore struct {
	// Runner runs bd; nil means process.Default.
	Runner process.Runner
	Dir    string
}

var _ Store = BDStore{}

func (s BDStore) run(args ...string) (string, error) {
	runner := s.Runner
	if runner == nil {
		runner = process.Default
	}
	result, err := runner.Run(append([]string{beads.Bin}, args...), process.Options{Cwd: s.Dir})
	if err != nil {
		var failed *process.CommandFailed
		if errors.As(err, &failed) {
			return "", fmt.Errorf("bd %s: %s", args[0], failed.Result.Describe())
		}
		return "", err
	}
	return result.Stdout, nil
}

// ExternalRefs lists every bead, closed ones included, from one
// `bd list --all`, so a ticket imported earlier and since closed is not
// imported again.
func (s BDStore) ExternalRefs() (map[string]string, error) {
	out, err := s.run("list", "--json", "--all", "--limit", "0")
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	raw := strings.TrimSpace(out)
	if raw == "" {
		return refs, nil
	}
	type listed struct {
		ID          string `json:"id"`
		ExternalRef string `json:"external_ref"`
	}
	var items []listed
	if strings.HasPrefix(raw, "{") {
		var envelope struct {
			Issues []listed `json:"issues"`
		}
		if err := decodeJSON("bd list", []byte(raw), &envelope); err != nil {
			return nil, err
		}
		items = envelope.Issues
	} else if err := decodeJSON("bd list", []byte(raw), &items); err != nil {
		return nil, err
	}
	for _, item := range items {
		if ref := strings.TrimSpace(item.ExternalRef); ref != "" && item.ID != "" {
			refs[ref] = item.ID
		}
	}
	return refs, nil
}

// Create runs `bd create` for t. Every value rides in a single
// "--flag=value" word, so a title or description starting with a hyphen is
// still only a value.
func (s BDStore) Create(t Ticket) (string, error) {
	args := []string{"create", "--silent", "--title=" + t.Title, "--external-ref=" + t.Ref}
	if t.Description != "" {
		args = append(args, "--description="+t.Description)
	}
	if len(t.Labels) > 0 {
		args = append(args, "--labels="+strings.Join(t.Labels, ","))
	}
	if t.Priority != nil {
		args = append(args, "--priority="+strconv.Itoa(*t.Priority))
	}
	out, err := s.run(args...)
	if err != nil {
		return "", err
	}
	words := strings.Fields(out)
	if len(words) == 0 || !beads.ValidID(words[len(words)-1]) {
		return "", errors.New("bd create printed no bead id")
	}
	return words[len(words)-1], nil
}
