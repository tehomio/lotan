package hubcloseout

import (
	"slices"
	"sync"

	"github.com/tehomio/lotan/internal/process"
)

// maintRunner wraps a process.Runner to record every argv executed and fire
// optional before/after hooks for mirror GC tests.
type maintRunner struct {
	mu      sync.Mutex
	inner   process.Runner
	argvs   [][]string
	onStart func(argv []string)
	onDone  func(argv []string)
}

func (r *maintRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	cp := slices.Clone(argv)
	r.mu.Lock()
	r.argvs = append(r.argvs, cp)
	onStart := r.onStart
	onDone := r.onDone
	r.mu.Unlock()
	if onStart != nil {
		onStart(cp)
	}
	inner := r.inner
	if inner == nil {
		inner = process.Default
	}
	res, err := inner.Run(argv, opts)
	if onDone != nil {
		onDone(cp)
	}
	return res, err
}

func (r *maintRunner) recorded() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.argvs))
	copy(out, r.argvs)
	return out
}
