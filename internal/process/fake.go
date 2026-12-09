package process

import "maps"

// Response is one scripted match registered on a RecordingRunner: a call
// whose leading elements equal Prefix gets Result's ReturnCode/Stdout/Stderr,
// with Argv replaced by the call's own (see RecordingRunner.Run).
type Response struct {
	Prefix []string
	Result CommandResult
}

// RecordingRunner is a scripted Runner for tests: match on a command prefix,
// return a result. It is a NON-test file ON PURPOSE — fake.go, not
// fake_test.go — because other packages import it to drive the reconciler
// against a fake process boundary, and Go cannot import a _test.go file across
// packages.
//
// The file name is load-bearing a SECOND way, and that is why bead
// tevel-m9zu6.61 renamed this file from recording.go:
// internal/beads/fake_containment_test.go discovers a package's double BY
// that name, so this file's exported package-level symbols — RecordingRunner
// and Response — are the ones no non-test file may name, this file itself
// excepted.
//
// This file's UNEXPORTED package-level names are guarded too, but only
// within package process: a non-test file here that names copyOptions or
// hasPrefix is reported, while another package could not reach them anyway.
// Methods are outside both halves, and this file is never scanned against
// its own symbols.
//
// Later registrations win, so a test can register a broad default and then
// override one specific call. That is the one behavior a reader is most
// likely to get backwards.
type RecordingRunner struct {
	// Responses is scanned in REVERSE by Run, so a later Register call wins
	// over an earlier one that matches the same call.
	Responses []Response
	// Calls records the full argv of every Run call, in call order
	// (append-only).
	Calls [][]string
	// CallOptions records the Options every Run call was made with, in call
	// order (append-only), INDEX-ALIGNED with Calls: CallOptions[i] is the
	// Options that Calls[i] was run under, on every branch Run can take.
	//
	// Cwd and NoCheck in particular decide which tree a command touches and
	// whether its failure surfaces, and two consumer packages hand-rolled
	// their own Options-recording stubs before this field existed. How
	// NoCheck reaches Run's result — only on the matched-prefix branch — is
	// stated in Run's own doc below; read it there.
	CallOptions []Options
	// Default is what an unmatched call returns when set: only its
	// ReturnCode and Stdout are used, never Stderr. Nil
	// means an unmatched call returns exit 0 with empty streams.
	Default *CommandResult
}

// Register scripts a response: any call whose leading elements equal prefix
// gets stdout/returncode (stderr is always empty for a registered response).
func (r *RecordingRunner) Register(prefix []string, stdout string, returncode int) {
	p := copyArgv(prefix)
	r.Responses = append(r.Responses, Response{
		Prefix: p,
		Result: CommandResult{Argv: p, ReturnCode: returncode, Stdout: stdout},
	})
}

// Run records argv in Calls and opts in CallOptions, then looks for the
// most-recently-registered Response whose Prefix is a leading match, and
// otherwise falls back to Default or a bare exit-zero result.
//
// ONLY THE MATCHED-PREFIX BRANCH HONORS Options.NoCheck. The failure check
// sits ONLY inside the matched-prefix loop — the Default and no-Default
// fallbacks both return unconditionally, with no check applied at all,
// regardless of the returncode a Default carries or of Options.NoCheck.
// Routing those two branches through finalize as well would be a
// plausible-looking "consistency fix" that changes what unmatched calls do.
func (r *RecordingRunner) Run(argv []string, opts Options) (CommandResult, error) {
	call := copyArgv(argv)
	r.Calls = append(r.Calls, call)
	r.CallOptions = append(r.CallOptions, copyOptions(opts))

	for i := len(r.Responses) - 1; i >= 0; i-- {
		resp := r.Responses[i]
		if hasPrefix(call, resp.Prefix) {
			result := CommandResult{
				Argv:       copyArgv(call),
				ReturnCode: resp.Result.ReturnCode,
				Stdout:     resp.Result.Stdout,
				Stderr:     resp.Result.Stderr,
				// Carried so a scripted timeout renders as one (tevel-hktv9).
				TimedOutAfter: resp.Result.TimedOutAfter,
			}
			return finalize(result, opts)
		}
	}
	if r.Default != nil {
		return CommandResult{Argv: copyArgv(call), ReturnCode: r.Default.ReturnCode, Stdout: r.Default.Stdout}, nil
	}
	return CommandResult{Argv: copyArgv(call), ReturnCode: 0}, nil
}

// CallsMatching returns the recorded Calls whose leading elements equal
// prefix, in call order. Always a non-nil slice, empty when nothing matches.
func (r *RecordingRunner) CallsMatching(prefix ...string) [][]string {
	out := [][]string{}
	for _, call := range r.Calls {
		if hasPrefix(call, prefix) {
			out = append(out, call)
		}
	}
	return out
}

// OptionsMatching is CallOptions' counterpart of CallsMatching: it returns
// the Options of the recorded Calls whose leading elements equal prefix, in
// call order. Always a non-nil slice, empty when nothing matches, matching
// CallsMatching's own contract. It deliberately has no bounds guard on
// r.CallOptions[i] — but do not read that as "any desync between Calls and
// CallOptions panics loudly." It does not, in general:
//   - len(CallOptions) > len(Calls): every match is in range, so this NEVER
//     panics — it just returns whichever Options value sits at that index,
//     which may not belong to the call that matched at all.
//   - len(CallOptions) < len(Calls), desync introduced early: matches at
//     indices below len(CallOptions) are still in range and silently return
//     a neighbouring call's Options; only a match at an index ≥
//     len(CallOptions) panics.
//
// So indexing out of range panics in exactly one of the two desync
// directions, and even then only for matches past the shortfall — the more
// plausible construction is silent throughout. It is reachable because Calls
// and CallOptions are both exported: a wrapper embedding RecordingRunner
// that appends to the promoted CallOptions field before delegating to Run
// compiles fine and doubles CallOptions against Calls on every call, which
// is the len(CallOptions) > len(Calls) case above — the one that never
// panics. Concretely, under such a wrapper a test asserting on the SECOND of
// two calls a function makes reads the FIRST one's Options instead, and
// wherever the two carry the same value for the field under assertion it
// still passes — the assertion silently stops covering the call it names,
// which is the failure this fake exists to prevent. No bounds guard is
// added here regardless: it would only paper over that one direction, not
// the silent one, so the real fix is not building a double-appending
// wrapper in the first place.
func (r *RecordingRunner) OptionsMatching(prefix ...string) []Options {
	out := []Options{}
	for i, call := range r.Calls {
		if hasPrefix(call, prefix) {
			out = append(out, r.CallOptions[i])
		}
	}
	return out
}

// copyOptions returns a copy of opts, taking copyArgv's defensive-copy
// discipline to the WRITE side of this record: Options.Env is a map, a
// reference type, so recording opts by value would still SHARE the Env map
// with the caller, and a caller mutating its map after the call would rewrite
// recorded history.
//
// It parts company with copyArgv on nil, deliberately. copyArgv does not
// preserve nil-ness — make([]string, 0) is non-nil — because argv carries no
// meaning there. Env does: a nil Env stays nil and a non-nil empty Env stays
// non-nil and empty, because Options.Env documents that distinction as
// load-bearing (nil inherits the parent environment, non-nil empty replaces
// it with an empty one), and a copy that collapsed the two would record
// something the call did not mean.
//
// This does NOT make a value returned by OptionsMatching (or a
// CallOptions[i] read directly) safe to mutate: both hand back the live map
// stored in CallOptions, not a fresh copy, so `opts.Env["K"] = "v"` on a
// caller's read reaches back into recorded history. That is consistent with
// CallsMatching, which likewise returns the live Calls argv slices rather
// than copies — it is this package's existing house style for the read
// side, not a regression introduced here.
func copyOptions(opts Options) Options {
	if opts.Env == nil {
		return opts
	}
	env := make(map[string]string, len(opts.Env))
	maps.Copy(env, opts.Env)
	opts.Env = env
	return opts
}

// hasPrefix reports whether call's leading elements equal prefix.
func hasPrefix(call, prefix []string) bool {
	if len(prefix) > len(call) {
		return false
	}
	for i, p := range prefix {
		if call[i] != p {
			return false
		}
	}
	return true
}
