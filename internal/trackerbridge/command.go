package trackerbridge

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/process"
)

// RefPlaceholder is the one placeholder a fetch_command argv may use.
const RefPlaceholder = "{ref}"

// CommandImporter runs the operator's [tracker.external] fetch_command to read
// one ticket from any tracker. The command runs as an argv, never through a
// shell, so a reference cannot inject another command.
type CommandImporter struct {
	// Runner runs the command; nil means process.Default.
	Runner process.Runner
	// Dir is the command's working directory.
	Dir string
	// Fetch is the argv template; {ref} expands to the requested reference.
	Fetch []string
}

// ValidateFetchCommand refuses a fetch_command that cannot be run safely: an
// empty argv, an executable that is itself templated (so the reference could
// choose what runs), or any brace use other than {ref} and the literal-brace
// escapes "{{" and "}}".
func ValidateFetchCommand(argv []string) error {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return errors.New("[tracker.external] fetch_command is empty")
	}
	if strings.ContainsAny(argv[0], "{}") {
		return errors.New("[tracker.external] fetch_command's executable must be a literal, not a template")
	}
	for _, word := range argv[1:] {
		if _, err := expandFetchWord(word, ""); err != nil {
			return fmt.Errorf("[tracker.external] fetch_command word %q: %w", word, err)
		}
	}
	return nil
}

// expandFetchWord renders one argv word: {ref} becomes ref, "{{" and "}}" become
// literal braces, and any other brace is an error. The substituted reference is
// never rescanned, so it cannot introduce a placeholder.
func expandFetchWord(word, ref string) (string, error) {
	var b strings.Builder
	for rest := word; rest != ""; {
		switch {
		case strings.HasPrefix(rest, "{{"), strings.HasPrefix(rest, "}}"):
			b.WriteByte(rest[0])
			rest = rest[2:]
		case strings.HasPrefix(rest, RefPlaceholder):
			b.WriteString(ref)
			rest = rest[len(RefPlaceholder):]
		case rest[0] == '{' || rest[0] == '}':
			return "", fmt.Errorf("uses a brace other than the %s placeholder (write {{ or }} for a literal brace)", RefPlaceholder)
		default:
			b.WriteByte(rest[0])
			rest = rest[1:]
		}
	}
	return b.String(), nil
}

// Ticket runs the command for ref and returns the ticket it prints: one JSON
// Ticket object (or a one-element array). The ticket's reference is always ref:
// a command that prints no ref gets ref, and one that prints another is
// refused, so the deduplication key is what the operator asked for.
func (c CommandImporter) Ticket(ref string) (Ticket, error) {
	if !ValidRef(ref) {
		return Ticket{}, fmt.Errorf("%q is not a valid external reference", clip(ref, 60))
	}
	if err := ValidateFetchCommand(c.Fetch); err != nil {
		return Ticket{}, err
	}
	argv := make([]string, len(c.Fetch))
	argv[0] = c.Fetch[0]
	for i, word := range c.Fetch[1:] {
		argv[i+1], _ = expandFetchWord(word, ref) // validated above
	}
	runner := c.Runner
	if runner == nil {
		runner = process.Default
	}
	result, err := runner.Run(argv, process.Options{Cwd: c.Dir})
	if err != nil {
		var failed *process.CommandFailed
		if errors.As(err, &failed) {
			return Ticket{}, fmt.Errorf("fetch_command: %s", failed.Result.Describe())
		}
		return Ticket{}, err
	}
	raw := bytes.TrimSpace([]byte(result.Stdout))
	var ticket Ticket
	if bytes.HasPrefix(raw, []byte("[")) {
		var tickets []Ticket
		if err := decodeJSON("fetch_command", raw, &tickets); err != nil {
			return Ticket{}, err
		}
		if len(tickets) != 1 {
			return Ticket{}, fmt.Errorf("fetch_command printed %d tickets for %s, want exactly 1", len(tickets), ref)
		}
		ticket = tickets[0]
	} else if err := decodeJSON("fetch_command", raw, &ticket); err != nil {
		return Ticket{}, err
	}
	if got := strings.TrimSpace(ticket.Ref); got != "" && got != ref {
		return Ticket{}, fmt.Errorf("fetch_command printed ticket %q for %q", clip(got, 60), ref)
	}
	ticket.Ref = ref
	return ticket, nil
}
