package limits

// ApplyOptions is everything Apply can be asked for. The zero value asks
// for nothing.
type ApplyOptions struct {
	// RunID and Token name the spawn the scope unit is built from.
	RunID string
	Token string

	// CPU enables Layer 1.
	CPU bool
	// ReserveCores is how many low-numbered CPUs to keep out of the worker
	// pool. CpuPool clamps it so the pool is never empty.
	ReserveCores int
	// Nice is a niceness INCREMENT, not an absolute value. Zero means "leave
	// niceness alone" and the seam is not called at all.
	Nice int

	// Cgroup enables Layer 2.
	Cgroup bool
	// MemoryHigh, MemoryMax and MemorySwapMax are systemd size strings. Empty
	// means "not requested" and never reaches the wire or Plan.Requested.
	MemoryHigh    string
	MemoryMax     string
	MemorySwapMax string

	// SliceName, when non-empty, nests the pane's scope under
	// <SliceName>.slice — see ScopeArgv.
	SliceName string
}

// Apply imposes whatever limits are requested and reports exactly what took.
//
// It NEVER returns an error: every failure, from an unavailable syscall to an
// undelegated cgroup controller, becomes a Dropped entry instead. A limit that
// cannot be imposed must never stop a pane from working. That is why the
// signature has no error at all — there is no failure a caller could be handed
// here that it would be right to act on differently.
//
// It also does not recover from a PANIC out of an injected seam, and that is
// deliberate rather than an oversight. Each seam already returns an error which
// every call site below turns into a drop. A seam that panics is a CRASHED
// PROGRAM, and a blanket recover() here would hide a genuinely broken injected
// seam — the same argument for not wrapping the read-back's own ReadCgroup and
// Sleep calls.
//
// A nil platform means DefaultPlatform(), the same "nil means the package
// default" convention process.Default documents.
//
// Order is CPU first, then cgroup: Layer 1 mutates THIS process and is
// inherited by the child, while Layer 2 only builds an argv prefix the caller
// spawns later, so the layer with the side effect goes first and its outcome is
// journalled even when the cgroup layer drops everything.
func Apply(opts ApplyOptions, platform *Platform) Plan {
	if platform == nil {
		p := DefaultPlatform()
		platform = &p
	}

	var applied, dropped []string
	if opts.CPU {
		applyCPU(platform, opts.ReserveCores, opts.Nice, &applied, &dropped)
	}

	var argvPrefix []string
	var unit string
	var requested []RequestedLimit
	if opts.Cgroup {
		argvPrefix, unit, requested = applyCgroup(platform, cgroupRequest{
			RunID:         opts.RunID,
			Token:         opts.Token,
			MemoryHigh:    opts.MemoryHigh,
			MemoryMax:     opts.MemoryMax,
			MemorySwapMax: opts.MemorySwapMax,
			SliceName:     opts.SliceName,
		}, &dropped)
	}

	return Plan{
		ArgvPrefix: argvPrefix,
		Applied:    applied,
		Dropped:    dropped,
		Requested:  requested,
		Unit:       unit,
	}
}
