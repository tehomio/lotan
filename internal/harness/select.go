package harness

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/config"
)

// Selection is the harness a run launches: the listed harness name, its
// Adapter and its agent argvs.
type Selection struct {
	Harness  string
	Adapter  Adapter
	Commands config.WorkerProfile
}

// Select picks the first harness in w's ordered list that can serve provider
// and, when required is non-empty, is one of the required harnesses
// (case-insensitive). An empty provider matches any harness. required is the
// bead's harness requirement list: callers pass
// hubdispatch.RequirementsOf(labels).Harnesses (internal/harness does not
// import hubdispatch). It returns an error naming the provider, the
// configured harnesses and the required set when none matches.
func Select(w config.Worker, provider string, required []string) (Selection, error) {
	harnesses := w.HarnessList()
	for _, h := range harnesses {
		if provider != "" && !config.ProviderHarnessCompatible(provider, h) {
			continue
		}
		if len(required) > 0 && !slices.ContainsFunc(required, func(r string) bool { return strings.EqualFold(r, h) }) {
			continue
		}
		a, err := For(h)
		if err != nil {
			return Selection{}, err
		}
		return Selection{Harness: h, Adapter: a, Commands: w.CommandsFor(h)}, nil
	}
	return Selection{}, fmt.Errorf("harness: no configured harness serves provider %q (configured harnesses %v, required harnesses %v)", provider, harnesses, required)
}
