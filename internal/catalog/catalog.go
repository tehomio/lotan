// Package catalog reads the Pi harness model catalog that `pi --list-models` prints. Only `shachar verify` consults it; CI never does.
package catalog

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const maxOutput = 4 << 20

// maxLine bounds one catalog row.
const maxLine = 1 << 20

// Model is one catalog row.
type Model struct {
	ID       string
	Thinking bool
}

// Catalog is a parsed model catalog.
type Catalog struct {
	byProvider map[string]map[string]Model
}

// Providers returns the providers with at least one row, sorted ascending.
func (c Catalog) Providers() []string {
	providers := slices.Sorted(maps.Keys(c.byProvider))
	if providers == nil {
		return []string{}
	}
	return providers
}

// LoggedIn reports whether the catalog lists at least one model for provider.
func (c Catalog) LoggedIn(provider string) bool {
	return len(c.byProvider[provider]) > 0
}

// Lookup returns the row for provider and model.
func (c Catalog) Lookup(provider, model string) (Model, bool) {
	m, ok := c.byProvider[provider][model]
	return m, ok
}

// Models returns the model ids of provider, sorted ascending.
func (c Catalog) Models(provider string) []string {
	ids := make([]string, 0, len(c.byProvider[provider]))
	for id := range c.byProvider[provider] {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

var wantHeader = []string{"provider", "model", "context", "max-out", "thinking", "images"}

// Parse reads a pi --list-models table.
func Parse(r io.Reader) (Catalog, error) {
	c := Catalog{byProvider: map[string]map[string]Model{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxLine)
	header := false
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if !header {
			if !slices.Equal(fields, wantHeader) {
				return Catalog{}, fmt.Errorf("catalog: unrecognized header %q", line)
			}
			header = true
			continue
		}
		if len(fields) != 6 {
			return Catalog{}, fmt.Errorf("catalog: line %d: want 6 columns, got %d", lineNo, len(fields))
		}
		if fields[4] != "yes" && fields[4] != "no" {
			return Catalog{}, fmt.Errorf("catalog: line %d: thinking column %q is neither yes nor no", lineNo, fields[4])
		}
		provider, id := fields[0], fields[1]
		models := c.byProvider[provider]
		if models == nil {
			models = map[string]Model{}
			c.byProvider[provider] = models
		}
		if _, dup := models[id]; dup {
			continue
		}
		models[id] = Model{ID: id, Thinking: fields[4] == "yes"}
	}
	if err := sc.Err(); err != nil {
		return Catalog{}, fmt.Errorf("catalog: read: %w", err)
	}
	return c, nil
}

// errOversize stops the copy once the child has printed more than maxOutput bytes.
var errOversize = errors.New("catalog: stdout over limit")

// capWriter buffers at most maxOutput+1 bytes of child stdout. Going over the
// limit kills the child and reports errOversize.
type capWriter struct {
	buf  bytes.Buffer
	over bool
	kill func()
}

func (w *capWriter) Write(p []byte) (int, error) {
	if w.over {
		return 0, errOversize
	}
	n := min(len(p), maxOutput+1-w.buf.Len())
	w.buf.Write(p[:n])
	if w.buf.Len() > maxOutput {
		w.over = true
		w.kill()
		return n, errOversize
	}
	return len(p), nil
}

// Probe runs bin --list-models and parses its output. The caller bounds the
// run with ctx; Probe sets no timeout of its own and never uses a shell.
// WaitDelay force-closes the stdout pipe after ctx kills the child, so a
// grandchild that inherits stdout cannot keep Probe blocked past ctx.
func Probe(ctx context.Context, bin string) (Catalog, error) {
	cmd := exec.CommandContext(ctx, bin, "--list-models")
	cmd.Stdin = nil
	cmd.Stderr = nil
	cmd.WaitDelay = 2 * time.Second
	out := &capWriter{kill: func() { _ = cmd.Process.Kill() }}
	cmd.Stdout = out
	if err := cmd.Start(); err != nil {
		return Catalog{}, fmt.Errorf("catalog: run %s --list-models: %w", bin, err)
	}
	waitErr := cmd.Wait()
	if out.over {
		return Catalog{}, fmt.Errorf("catalog: %s --list-models printed more than 4 MiB", bin)
	}
	if waitErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Catalog{}, fmt.Errorf("catalog: run %s --list-models: %w", bin, ctxErr)
		}
		return Catalog{}, fmt.Errorf("catalog: run %s --list-models: %w", bin, waitErr)
	}
	return Parse(bytes.NewReader(out.buf.Bytes()))
}
