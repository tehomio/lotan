package beads

import (
	"encoding/json"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
)

// Comment is one entry of `bd comments <id> --json`: {id, issue_id, author,
// text, created_at}. bd emits the id as a string (a UUID); every field decodes
// leniently, so an absent or null one is "".
type Comment struct {
	ID        string `json:"id"`
	IssueID   string `json:"issue_id"`
	Author    string `json:"author"`
	Text      string `json:"text"`
	CreatedAt string `json:"created_at"`
}

// ListComments returns beadID's comments in the order bd lists them
// (`bd comments --json -- <id>`). The id is a positional after the "--"
// terminator, so a hyphen-leading id stays an id. An empty listing is an empty
// slice; output that is not a JSON array of objects is an errs.ErrBeads error.
func (c *CLI) ListComments(beadID string) ([]Comment, error) {
	args := beadArgv("comments", []string{"--json"}, beadID)
	text, err := c.text(args)
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(text)
	if raw == "" {
		return []Comment{}, nil
	}
	var out []Comment
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, jsonError(args.words, raw)
	}
	if out == nil {
		out = []Comment{}
	}
	return out, nil
}

// SetMetadataKey sets one metadata key on beadID, leaving every other key
// alone (`bd update --set-metadata=<key>=<value> -- <id>`). Unlike
// SetMetadata it does not replace the whole object. The key must be non-empty
// and free of '='; bd stores the value as text.
func (c *CLI) SetMetadataKey(beadID, key, value string) error {
	if err := checkMetadataTarget(beadID, key); err != nil {
		return err
	}
	_, err := c.text(beadArgv("update", []string{"--set-metadata=" + key + "=" + value}, beadID))
	return err
}

func checkMetadataTarget(beadID, key string) error {
	if strings.TrimSpace(beadID) == "" {
		return errs.Beadsf("invalid bead id %q", beadID)
	}
	if key == "" || strings.ContainsAny(key, "=\n") {
		return errs.Beadsf("invalid metadata key %q", key)
	}
	return nil
}
