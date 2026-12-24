// Reporting and backing up the model bindings an activation overwrites. The
// package doc lives in doc.go.

package activation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/term"
)

// bindingKeys are the subagents tables an activation rewrites wholesale.
var bindingKeys = []string{"agentOverrides", "agentOverridesByProvider", "reviewerBindings"}

// replacedShown bounds how many replaced bindings Replacement.Message names.
const replacedShown = 3

// backupClock stamps backup file names; tests replace it.
var backupClock = time.Now

// Replacement reports the model bindings an activation overwrote because they
// differed from the tier ladder (typically a person's hand edit), and where
// the previous file was kept.
type Replacement struct {
	// Settings is the rewritten settings file.
	Settings string
	// Bindings are the overwritten entries, sorted, each
	// "<table>.<key>...: <old> -> <new>" (<new> is "(removed)" when the
	// activation dropped the entry).
	Bindings []string
	// Backup is the copy of the previous file, written before the rewrite.
	Backup string
}

// Message is the one-line notice for Replacement; empty when nothing was
// replaced. Every value is passed through term.ScrubName, so a binding or path
// carrying a line break, control or bidi character cannot forge extra lines.
func (r Replacement) Message() string {
	if len(r.Bindings) == 0 {
		return ""
	}
	n := min(len(r.Bindings), replacedShown)
	shown := make([]string, n)
	for i, b := range r.Bindings[:n] {
		shown[i] = term.ScrubName(b)
	}
	more := ""
	if len(r.Bindings) > replacedShown {
		more = fmt.Sprintf("; and %d more", len(r.Bindings)-replacedShown)
	}
	return fmt.Sprintf("activation: replaced %d model binding(s) in %s that differ from the tier ladder (%s%s); previous file kept at %s",
		len(r.Bindings), term.ScrubName(r.Settings), strings.Join(shown, "; "), more, term.ScrubName(r.Backup))
}

// replacedBindings lists the model bindings of old's subagents tables that
// rendered changes or drops. Entries rendered only adds are not listed. A
// document that does not decode lists nothing.
func replacedBindings(old, rendered []byte) []string {
	var before, after map[string]any
	if json.Unmarshal(old, &before) != nil || json.Unmarshal(rendered, &after) != nil {
		return nil
	}
	oldSub, _ := before["subagents"].(map[string]any)
	newSub, _ := after["subagents"].(map[string]any)
	var out []string
	for _, key := range bindingKeys {
		newTable, _ := newSub[key].(map[string]any)
		walkBindings(key, oldSub[key], newTable, &out)
	}
	sort.Strings(out)
	return out
}

// walkBindings descends old alongside next, recording every old binding (an
// object holding a "model" string) that next changes or lacks.
func walkBindings(path string, old any, next map[string]any, out *[]string) {
	o, ok := old.(map[string]any)
	if !ok {
		return
	}
	if was, ok := bindingRoute(o); ok {
		now := "(removed)"
		if r, ok := bindingRoute(next); ok {
			now = r
		}
		if now != was {
			*out = append(*out, fmt.Sprintf("%s: %s -> %s", path, was, now))
		}
		return
	}
	for k, v := range o {
		child, _ := next[k].(map[string]any)
		walkBindings(path+"."+k, v, child, out)
	}
}

// bindingRoute renders a binding as model[:thinking].
func bindingRoute(o map[string]any) (string, bool) {
	model, ok := o["model"].(string)
	if !ok {
		return "", false
	}
	if thinking, ok := o["thinking"].(string); ok && thinking != "" {
		return model + ":" + thinking, true
	}
	return model, true
}

// backupReplaced copies old beside path as <path>.bak-<UTC stamp> (mode 0600,
// never following or overwriting an existing file) when rendered replaces any
// of old's model bindings, and returns the replacement report.
func backupReplaced(path string, old, rendered []byte) (Replacement, error) {
	bindings := replacedBindings(old, rendered)
	if len(bindings) == 0 {
		return Replacement{}, nil
	}
	stamp := backupClock().UTC().Format("20060102-150405")
	for i := 0; ; i++ {
		backup := path + ".bak-" + stamp
		if i > 0 {
			backup = fmt.Sprintf("%s-%d", backup, i)
		}
		f, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) && i < 100 {
			continue
		}
		if err != nil {
			return Replacement{}, fmt.Errorf("activation: back up %s: %w", path, err)
		}
		_, werr := f.Write(old)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			_ = os.Remove(backup)
			return Replacement{}, fmt.Errorf("activation: back up %s: %w", path, werr)
		}
		return Replacement{Settings: path, Bindings: bindings, Backup: backup}, nil
	}
}
