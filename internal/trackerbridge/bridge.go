// Package trackerbridge imports tickets from an external issue tracker into
// the repository's bead tracker, keyed on the bead's external_ref so that
// importing a ticket twice never creates a second bead.
//
// Two sources feed it: GitHubImporter (GitHub and GitHub Enterprise Server
// issues, read with gh) and CommandImporter (the operator's own
// [tracker.external] fetch_command, for Jira, Linear and the like). Both
// produce Tickets; Import turns them into beads through a Store. The
// external_ref a bead carries then flows to the worker (see
// events.RunClaimedExternalRefKey and worker.EnvExternalRef).
//
// Ticket text is untrusted: it is normalised here (control characters
// stripped, title and description bounded) and only ever handed to bd as
// "--flag=value" argv words, never through a shell.
package trackerbridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Schema is the "schema" value of the `shachar import --json` document.
const Schema = "shachar.import/v1"

// Limits on imported text. bd takes each value as one argv word, so the
// description stays well under the kernel's per-argument limit.
const (
	maxRefLen         = 200
	maxTitleRunes     = 500
	maxDescriptionLen = 60000
	maxPriority       = 4
)

// refPattern is a safe external reference: it starts alphanumeric, so it can
// never read as an option, and is a single token, so it is safe in an argv
// word, a journal key and (after slugging) a worktree name.
var refPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/#@-]*$`)

// ValidRef reports whether ref may be used as a ticket's external reference.
func ValidRef(ref string) bool { return len(ref) <= maxRefLen && refPattern.MatchString(ref) }

// Ticket is the importable shape of one external ticket, and the JSON a
// [tracker.external] fetch_command prints.
type Ticket struct {
	// Ref is the ticket's external reference ("PROJ-123", "gh-42"); it becomes
	// the bead's external_ref and the deduplication key.
	Ref         string   `json:"ref"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	// Priority is the bd priority 0 (highest) to 4; nil leaves bd's default.
	Priority *int   `json:"priority,omitempty"`
	URL      string `json:"url,omitempty"`
}

// Normalize returns t with its text made safe to store, or an error naming why
// the ticket cannot be imported. The returned Ticket shares no slice with t.
func (t Ticket) Normalize() (Ticket, error) {
	out := Ticket{Ref: strings.TrimSpace(t.Ref), URL: strings.TrimSpace(t.URL)}
	if !ValidRef(out.Ref) {
		return Ticket{}, fmt.Errorf("ticket reference %q is not a valid external reference", clip(out.Ref, 60))
	}
	out.Title = oneLine(t.Title)
	if out.Title == "" {
		return Ticket{}, fmt.Errorf("ticket %s has no title", out.Ref)
	}
	if utf8.RuneCountInString(out.Title) > maxTitleRunes {
		out.Title = string([]rune(out.Title)[:maxTitleRunes])
	}
	out.Description = cleanBody(t.Description)
	if out.URL != "" {
		out.Description = strings.TrimSpace(out.Description + "\n\nSource: " + oneLine(out.URL))
	}
	if len(out.Description) > maxDescriptionLen {
		out.Description = strings.ToValidUTF8(out.Description[:maxDescriptionLen], "") + "\n…[truncated]"
	}
	if t.Priority != nil {
		if *t.Priority < 0 || *t.Priority > maxPriority {
			return Ticket{}, fmt.Errorf("ticket %s priority %d is outside 0-%d", out.Ref, *t.Priority, maxPriority)
		}
		priority := *t.Priority
		out.Priority = &priority
	}
	seen := map[string]bool{}
	for _, label := range t.Labels {
		// bd splits --labels on commas, so a comma inside one label would
		// silently become two.
		label = strings.ReplaceAll(oneLine(label), ",", "-")
		if label == "" || strings.HasPrefix(label, "-") || seen[label] {
			continue
		}
		seen[label] = true
		out.Labels = append(out.Labels, label)
	}
	return out, nil
}

// oneLine collapses every run of whitespace and control characters to one
// space.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
}

// cleanBody drops control characters other than newline and tab, and
// normalises line endings.
func cleanBody(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, strings.ToValidUTF8(s, "")))
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// Action is what Import did with one ticket.
type Action string

const (
	// ActionCreated: no bead carried the ticket's external_ref, so one was made.
	ActionCreated Action = "created"
	// ActionExists: a bead already carries the external_ref; nothing was changed.
	ActionExists Action = "exists"
)

// Outcome is the result of importing one ticket.
type Outcome struct {
	ExternalRef string `json:"external_ref"`
	Bead        string `json:"bead"`
	Title       string `json:"title"`
	Action      Action `json:"action"`
}

// Store is the bead tracker Import writes to.
type Store interface {
	// ExternalRefs maps every non-empty external_ref, closed beads included, to
	// the id of the bead carrying it.
	ExternalRefs() (map[string]string, error)
	// Create makes a bead for t and returns its id.
	Create(t Ticket) (string, error)
}

// Import creates a bead for each ticket whose reference no bead carries yet.
// A ticket whose reference a bead already carries (including one imported
// earlier in the same batch) is reported ActionExists and left alone, so
// running an import twice is idempotent. A ticket that cannot be normalised or
// created stops the import; the outcomes so far are returned with the error.
func Import(store Store, tickets []Ticket) ([]Outcome, error) {
	known, err := store.ExternalRefs()
	if err != nil {
		return nil, err
	}
	outcomes := make([]Outcome, 0, len(tickets))
	for _, raw := range tickets {
		ticket, err := raw.Normalize()
		if err != nil {
			return outcomes, err
		}
		if id, ok := known[ticket.Ref]; ok {
			outcomes = append(outcomes, Outcome{ExternalRef: ticket.Ref, Bead: id, Title: ticket.Title, Action: ActionExists})
			continue
		}
		id, err := store.Create(ticket)
		if err != nil {
			return outcomes, fmt.Errorf("create a bead for %s: %w", ticket.Ref, err)
		}
		known[ticket.Ref] = id
		outcomes = append(outcomes, Outcome{ExternalRef: ticket.Ref, Bead: id, Title: ticket.Title, Action: ActionCreated})
	}
	return outcomes, nil
}

// decodeJSON decodes data into v, refusing trailing content, and words the
// failure without echoing the (possibly secret) payload.
func decodeJSON(source string, data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s did not print the expected JSON: %w", source, err)
	}
	if dec.More() {
		return fmt.Errorf("%s printed more than one JSON document", source)
	}
	return nil
}
