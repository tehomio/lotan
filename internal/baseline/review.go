// Read only count and round information from a Research disposition ledger.

package baseline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ReviewSource supplies count-only Research review data for a molecule root.
// A false ok means the review data was not observed.
type ReviewSource interface {
	ResearchCounts(ctx context.Context, root string) (counts map[string]int, rounds int, ok bool)
}

// BdReviewSource looks up a Research root in bd and reads its OpenSpec ledger.
type BdReviewSource struct {
	// Repo is the checkout containing openspec/changes and the bd working directory.
	Repo string
	// Bd is the bd executable name or path; empty uses bd from PATH.
	Bd string
	// Timeout bounds the tracker lookup; a non-positive value uses 10 seconds.
	Timeout time.Duration
	// Run optionally replaces the bounded bd subprocess for callers and tests.
	Run func(ctx context.Context, argv []string, dir string) ([]byte, error)
}

const (
	maxBdOutput  = 1 << 20
	reviewLedger = "review-dispositions.md"
)

var changeName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

// ResearchCounts looks up the live ledger, or the single matching archived
// ledger if the live one is absent, and projects its fenced disposition rounds.
func (b BdReviewSource) ResearchCounts(ctx context.Context, root string) (map[string]int, int, bool) {
	if !manualBead.MatchString(root) {
		return nil, 0, false
	}
	bd, timeout, run := b.Bd, b.Timeout, b.Run
	if bd == "" {
		bd = "bd"
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if run == nil {
		run = runReviewLookup
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := run(ctx, []string{bd, "show", root, "--json"}, b.Repo)
	if err != nil || ctx.Err() != nil || len(out) > maxBdOutput {
		return nil, 0, false
	}
	change := reviewChange(out)
	if !changeName.MatchString(change) {
		return nil, 0, false
	}
	changes := filepath.Join(b.Repo, "openspec", "changes")
	body, err := readRegular(filepath.Join(changes, change, reviewLedger), maxArchiveInput)
	if errors.Is(err, fs.ErrNotExist) {
		body, err = archivedReview(changes, change)
	}
	if err != nil {
		return nil, 0, false
	}
	return dispositionCounts(body)
}

func reviewChange(body []byte) string {
	var beads []struct {
		Metadata json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal(body, &beads); err != nil || len(beads) != 1 {
		return ""
	}
	metadata := beads[0].Metadata
	var encoded string
	if json.Unmarshal(metadata, &encoded) == nil {
		metadata = json.RawMessage(encoded)
	}
	var fields struct {
		Change string `json:"openspec_change"`
	}
	if err := json.Unmarshal(metadata, &fields); err != nil {
		return ""
	}
	return fields.Change
}

func archivedReview(changes, change string) ([]byte, error) {
	archiveDir := filepath.Join(changes, "archive")
	entries, err := os.ReadDir(archiveDir)
	if err != nil {
		return nil, err
	}
	var body []byte
	found := false
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasSuffix(entry.Name(), "-"+change) {
			continue
		}
		var candidate []byte
		candidate, err = readRegular(filepath.Join(archiveDir, entry.Name(), reviewLedger), maxArchiveInput)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if found {
			return nil, errors.New("ambiguous archived review ledger")
		}
		body, found = candidate, true
	}
	if !found {
		return nil, fs.ErrNotExist
	}
	return body, nil
}

func runReviewLookup(ctx context.Context, argv []string, dir string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	// Bound both cancellation waits (a child may inherit stdout) and retained
	// stdout. Stderr is discarded and never contributes to the record.
	cmd.WaitDelay = time.Second
	var out reviewOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}

type reviewOutput struct{ buf bytes.Buffer }

func (b *reviewOutput) Write(p []byte) (int, error) {
	if len(p) > maxBdOutput-b.buf.Len() {
		return 0, errors.New("bd stdout exceeds 1 MiB")
	}
	return b.buf.Write(p)
}

// A round is the canonical fenced block written by Research. Only classification
// fields within its findings sequence count; other YAML and prose are ignored.
func dispositionCounts(body []byte) (map[string]int, int, bool) {
	counts := map[string]int{"research:critical": 0, "research:material": 0, "research:advisory": 0}
	var rounds int
	inBlock, findings, sawFindings := false, false, false
	itemIndent, classified := -1, false
	for raw := range bytes.SplitSeq(body, []byte("\n")) {
		line := strings.TrimSuffix(string(raw), "\r")
		trimmed := strings.TrimLeft(line, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		switch {
		case !inBlock && line == "```yaml disposition-round":
			inBlock, findings, sawFindings = true, false, false
		case inBlock && line == "```":
			if !sawFindings || (findings && !classified) {
				return nil, 0, false
			}
			inBlock = false
			rounds++
		case inBlock && strings.HasPrefix(line, "findings:"):
			if sawFindings {
				return nil, 0, false
			}
			sawFindings, itemIndent, classified = true, -1, false
			switch strings.TrimSpace(strings.TrimPrefix(line, "findings:")) {
			case "":
				findings = true
			case "[]":
				findings = false
			default:
				return nil, 0, false
			}
		case inBlock && findings:
			indent := len(line) - len(trimmed)
			item, isItem := strings.CutPrefix(trimmed, "- ")
			if trimmed == "-" {
				item, isItem = "", true
			}
			if isItem && (itemIndent < 0 || indent == itemIndent) {
				if itemIndent >= 0 && !classified {
					return nil, 0, false
				}
				itemIndent, trimmed, classified = indent, item, false
			} else if indent == 0 {
				if !classified {
					return nil, 0, false
				}
				findings = false
				continue
			} else if itemIndent < 0 || indent != itemIndent+2 {
				continue
			}
			if value, ok := strings.CutPrefix(trimmed, "classification:"); ok {
				key := "research:" + classificationValue(value)
				if _, known := counts[key]; !known || classified {
					return nil, 0, false
				}
				counts[key]++
				classified = true
			}
		}
	}
	if inBlock || rounds == 0 {
		return nil, 0, false
	}
	return counts, rounds, true
}

var classificationScalar = regexp.MustCompile(`^[ \t]+(?:([a-z]+)|'([a-z]+)'|"([a-zA-Z0-9\\]+)")(?:[ \t]+#.*)?[ \t]*$`)

// classificationValue reads a single-line scalar from the canonical block
// structure, not arbitrary YAML. Among YAML escapes only numeric escapes can
// produce the ASCII letters of a known class; no other text is kept.
func classificationValue(raw string) string {
	m := classificationScalar.FindStringSubmatch(raw)
	if m == nil {
		return ""
	}
	if m[1] != "" {
		return m[1]
	}
	if m[2] != "" {
		return m[2]
	}
	var decoded strings.Builder
	for rest := m[3]; rest != ""; {
		c := rest[0]
		rest = rest[1:]
		if c == '\\' {
			if rest == "" {
				return ""
			}
			var width int
			switch rest[0] {
			case 'x':
				width = 2
			case 'u':
				width = 4
			case 'U':
				width = 8
			default:
				return ""
			}
			if len(rest) <= width {
				return ""
			}
			code, err := strconv.ParseUint(rest[1:1+width], 16, 8)
			if err != nil {
				return ""
			}
			c, rest = byte(code), rest[1+width:]
		}
		if c < 'a' || c > 'z' {
			return ""
		}
		decoded.WriteByte(c)
	}
	return decoded.String()
}
