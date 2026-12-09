package limits

import (
	"fmt"
	"slices"
	"strings"
)

// isOwnScope reports whether cgroupPath is AT OR BELOW this spawn's own scope.
//
// "At" is the ordinary case: <unit>.scope is the cgroup's own directory.
// "Below" covers a process cgroup v2 has pushed one or more levels under its
// own scope — the no-internal-processes rule forces this the moment anything
// enables subtree_control inside the scope, which an agent that itself runs
// `systemd-run --scope` does by nesting one deeper. A strict "last component
// only" match would never accept that: awaitOwnCgroup would burn its full
// budget on every such spawn and Confirm would report unknown for a limit that
// is in force. (What it would NOT do is classify the unmatched read: an
// exhausted poll returns no cgroup at all, so there is nothing for the
// classifier to be handed.) Accepting the descendant is only half of it — see
// scopeDir for where the control files are then read from, which is not the
// descendant.
//
// An ancestor cgroup can itself be a .scope unit — session-2.scope, an
// app-*.scope on an ordinary desktop — so a read taken before systemd has
// finished migrating the child into its own transient scope can land in the
// parent instead. Matching on "is '.scope' anywhere in the path" alone would
// treat that ancestor as the target: in the common case that produces a false
// dropped, but if the ancestor happens to carry its own memory.max or
// memory.high, it produces a false applied — reporting a pane as limited when
// the limit never touched it. That is exactly the failure this package exists
// to prevent, so components are compared for EXACT equality, never a prefix or
// substring: this codebase genuinely produces prefix-colliding sibling unit
// names (…-tok versus …-tok2), and a HasPrefix/Contains-on-the-whole-string
// check would conflate them.
//
// A path the kernel has marked " (deleted)" is deliberately NOT matched here —
// see isCollectedScope, which classifies it separately. Stripping the marker
// before this comparison looks like the obvious fix and is a bug: it would
// return true for a cgroup directory that no longer exists, Confirm would treat
// the read as trustworthy, and the classifier would then find no memory.high to
// read and report a false dropped.
//
// strings.Split, not strings.Fields: the path is split on every "/" and empty
// fields are kept — strings.Split's behaviour, including "" splitting to [""] —
// not the whitespace-collapsing split strings.Fields performs.
func isOwnScope(cgroupPath, unit string) bool {
	if unit == "" {
		return false
	}
	return slices.Contains(strings.Split(cgroupPath, "/"), unit+".scope")
}

// isCollectedScope reports whether cgroupPath is this spawn's own scope,
// already garbage-collected.
//
// The kernel appends " (deleted)" to a /proc/<pid>/cgroup line whose directory
// has been removed, which --collect does the instant a short-lived agent exits
// — so this is the ordinary reading for any agent that dies inside the confirm
// window: a crash-on-start /build, a bad [worker] command, a wrong worktree
// path.
//
// Purely for WORDING. The verdict is unknown either way and must stay unknown:
// the cgroup is gone, so nothing trustworthy can be read from it. Without this
// the reason would say the process "never appeared in" the very scope whose
// name it then prints, sending whoever reads the journal hunting a delegation
// problem that is not there.
func isCollectedScope(cgroupPath, unit string) bool {
	if unit == "" || !strings.HasSuffix(cgroupPath, deletedSuffix) {
		return false
	}
	return isOwnScope(cgroupPath[:len(cgroupPath)-len(deletedSuffix)], unit)
}

// Confirm reads the spawned process's own cgroup and checks what actually took.
//
// See this package's doc comment: this answers a different question than the
// preflight probe in Apply does, and neither substitutes for the other.
//
// Three phases, one per helper: guard the plans there is nothing to confirm
// against, wait for a cgroup we can PROVE is this spawn's, then classify the
// requested keys against it. The proof is structural rather than a flag —
// awaitOwnCgroup hands back a cgroup only when it matched, so there is no way
// to reach classify with one that did not.
//
// A nil platform means DefaultPlatform(), the same "nil means the package
// default" convention Apply follows. It is resolved AFTER both guards, so a
// plan with nothing to confirm never builds one.
func Confirm(plan Plan, pid int, platform *Platform) Plan {
	if len(plan.Requested) == 0 {
		return plan
	}
	if plan.Unit == "" {
		// A hand-built Plan can carry Requested without Unit — exactly what
		// any caller assembling a Plan by hand would produce by simple
		// omission. Polling would burn the full ConfirmAttempts budget with
		// nothing to match isOwnScope against and then report unknown
		// regardless. Failing closed immediately is cheaper and just as
		// honest.
		return allUnknown(plan, "no scope unit on this Plan to confirm against")
	}

	if platform == nil {
		p := DefaultPlatform()
		platform = &p
	}
	own, last := awaitOwnCgroup(plan, pid, platform)
	if own == nil {
		return allUnknown(plan, unconfirmedReason(plan, last))
	}
	return classify(plan, own)
}

// awaitOwnCgroup polls until pid's cgroup is provably this spawn's own scope.
//
// Returns (own, last). own is the proven read, or nil when the budget ran out
// without one; last is whatever the final read returned either way, and exists
// ONLY so the unknown reason can name the cgroup we did get. Nothing may
// classify last.
//
// That split is the whole point of this function existing. isOwnScope used to
// be only the poll's BREAK condition, so a read that never matched fell out of
// the loop and got classified anyway — against whatever ReadCgroup happened to
// return last. When that read is an ANCESTOR (session-2.scope, an app-*.scope
// on a desktop) carrying its own memory.high, the classifier reports applied
// for a limit that never touched this process: the failure this package exists
// to prevent, wearing the opposite mask. Returning the cgroup instead of a
// confirmed flag makes that unreachable rather than merely guarded.
//
// platform.ReadCgroup and platform.Sleep are called WITHOUT error handling, and
// that non-guard is deliberate: the default readCgroup already collapses every
// read failure to an empty map on its own, and a second blanket catch here
// would buy nothing except hiding a genuinely broken injected seam (the same
// argument Apply's doc comment makes about not recovering from a panicking
// seam).
func awaitOwnCgroup(plan Plan, pid int, platform *Platform) (own, last map[string]string) {
	last = map[string]string{}
	for attempt := 0; attempt < ConfirmAttempts; attempt++ {
		last = platform.ReadCgroup(pid, plan.Unit)
		// `len(last) > 0` is a READABILITY guard, not a load-bearing condition,
		// and no test covers it because none can: an empty map yields an empty
		// cgroup path, and isOwnScope("", unit) is already false. Deleting it is
		// an equivalent mutant — it is kept because it says out loud that an
		// unreadable read is not a match. A later reader chasing the surviving
		// mutant should stop here rather than hunt a gap.
		if len(last) > 0 && isOwnScope(last["cgroup"], plan.Unit) {
			return last, last
		}
		if attempt < ConfirmAttempts-1 {
			platform.Sleep(ConfirmInterval)
		}
	}
	return nil, last
}

// unconfirmedReason says why the poll never proved a cgroup, in words a journal
// reader can act on.
//
// The last-read path is rendered with %q.
func unconfirmedReason(plan Plan, last map[string]string) string {
	lastRead := last["cgroup"]
	if len(last) == 0 {
		return "the process was gone before its cgroup could be read"
	}
	if isCollectedScope(lastRead, plan.Unit) {
		// Same verdict, truthful wording. See isCollectedScope: the scope
		// really was this spawn's own, and saying it "never appeared" would
		// send a reader after a delegation problem that isn't there.
		return fmt.Sprintf(
			"the scope was already collected before its cgroup could be read — last read %q",
			lastRead,
		)
	}
	return fmt.Sprintf(
		"the process never appeared in %s.scope — last read %q, which is not this spawn's own cgroup",
		plan.Unit, lastRead,
	)
}

// allUnknown turns every requested key into an unknown entry for one shared
// reason, APPENDED to whatever the plan already carries.
//
// Never dropped: we did not observe the limit missing, we failed to observe at
// all, and a warning that cries wolf gets ignored.
func allUnknown(plan Plan, reason string) Plan {
	var unknown []string
	unknown = append(unknown, plan.Unknown...)
	for _, r := range plan.Requested {
		key := r.Key
		unknown = append(unknown, fmt.Sprintf("%s: %s", key, reason))
	}
	plan.Unknown = unknown
	return plan
}

// classify judges each requested key against a cgroup already proven to be
// ours.
//
// Sibling: classifySlice (slice.go) judges EnsureSlice's slice read-back
// against this exact same table. The two are meant to agree cell-for-cell —
// including the unlimited-value short-circuit below applying regardless of what
// the control file says — except the missing/unreadable-control-file cell,
// which classifySlice's own doc comment explains and deliberately reports
// unknown rather than this function's dropped. A change to one table's cells
// belongs in the other unless that doc comment says otherwise.
//
// Requested is iterated in its own slice order: these strings go straight into a
// journal line, so their order is observable output rather than an
// implementation detail.
//
// Applied and Dropped are APPENDED to whatever the plan already carries — the
// CPU layer's entries were put there by Apply and must survive the read-back.
// Unknown is untouched here: a key reached this table only because the poll
// proved the cgroup, so every verdict it produces is an observation.
func classify(plan Plan, actual map[string]string) Plan {
	var applied, dropped []string
	applied = append(applied, plan.Applied...)
	dropped = append(dropped, plan.Dropped...)

	for _, r := range plan.Requested {
		key, value := r.Key, r.Value
		switch kernel, present := actual[key]; {
		case unlimitedValues[strings.ToLower(value)]:
			// Checked FIRST and short-circuiting whatever the control file
			// says: a limit deliberately left unlimited must never be
			// reported as a delegation failure just because there is nothing
			// for the kernel to have written. An undelegated host has no
			// control file at all, hence the "unset" fallback.
			if !present {
				kernel = "unset"
			}
			applied = append(applied, fmt.Sprintf("%s=%s (kernel: %s)", key, value, kernel))
		case !present:
			dropped = append(dropped, fmt.Sprintf(
				"%s: no %s in the scope's cgroup — "+
					"controllers are not delegated to this user session", key, key,
			))
		case kernel == "max":
			dropped = append(dropped, fmt.Sprintf("%s: %s is still the kernel default 'max'", key, key))
		default:
			// Deliberately NOT comparing the exact byte value: "8G" against
			// 8589934592 would mean reimplementing systemd's size grammar for
			// zero extra detection power on the one failure this exists to
			// catch — the control file not existing at all.
			applied = append(applied, fmt.Sprintf("%s=%s (kernel: %s)", key, value, kernel))
		}
	}

	plan.Applied = applied
	plan.Dropped = dropped
	return plan
}
