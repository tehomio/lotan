package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/term"
)

// Hub follow ([update] follow = "hub"): every following process on a host
// shares one target file, one updater lock and a directory of loop markers
// under the private root (~/.lotan):
//
//   - FleetTargetFile holds the hub's last version target (FleetTarget) and
//     how far the host got with it (FollowState). Any following process that
//     hears a newer generation from the hub validates it and stores it.
//   - Each following process writes a marker (FollowMarker) under
//     fleetMarkersDir naming its pid, role, running version, repository and
//     whether it is drained. A marker of a dead process, or one not refreshed
//     for markerStale, does not count.
//   - Order up: every loop stops taking leases (its DrainGate). Once every
//     live loop is drained, the one process that takes the updater lock
//     (fleetLockFile) beside the target installs the pinned version once per
//     generation: Apply snapshots, swaps the binary and has the new binary
//     update the user assets. Each loop's reload source watch then restarts it
//     onto the new binary. When every live loop runs the target, a new-binary
//     loop holding the lock writes the target's host settings (only those on
//     lifecycleconfig's compiled list) and marks the generation settled; only
//     then do the loops take leases again. The supervisor restarts itself
//     last, after it sees every local loop on the settled target.
//   - Order down (a rollback target): every loop drains, the updater removes
//     the target's host settings and calls Rollback onto the newest snapshot
//     of the target version, with the version it leaves as BlockedVersion.
//     When the rollback itself fails (failed_rollback), the host stops: its
//     loops stay drained and it escalates.
//   - A target is refused, changing nothing, when it names a setting off the
//     list or an older version that is not a rollback onto one of the host's
//     own snapshots.

// FleetTargetFile is the host's stored hub version target, under the private
// root.
const FleetTargetFile = "fleet-target.json"

// FollowStateSchema is the schema of FleetTargetFile.
const FollowStateSchema = "lotan.fleet.target/v1"

const (
	fleetLockFile   = "fleet-target.lock"
	fleetStateLock  = "fleet-target.json.lock"
	fleetMarkersDir = "fleet-loops"
	markerStale     = 15 * time.Minute
	stateLockWait   = 5 * time.Second
	maxFollowFile   = 256 << 10
)

// FollowInterval is how often a following loop or supervisor runs a follow
// step.
const FollowInterval = 15 * time.Second

// FleetTarget is the hub's version target as a host stores it.
type FleetTarget struct {
	// Version is the release to run, without a leading "v".
	Version string `json:"version"`
	// Rollback is set when the hub moves the host back to Version.
	Rollback bool `json:"rollback,omitempty"`
	// Generation is raised by the hub on every new target; the host acts once
	// per generation.
	Generation uint32 `json:"generation"`
	// Settings are the per-repository host settings of the target.
	Settings []HostSetting `json:"settings,omitempty"`
	// Early marks an early host group.
	Early bool `json:"early,omitempty"`
}

// HostSetting is one per-repository host setting of a FleetTarget.
type HostSetting struct {
	Key        string `json:"key"`
	Value      string `json:"value"`
	Repo       string `json:"repo"`
	MinVersion string `json:"min_version,omitempty"`
}

// FollowState is FleetTargetFile: the target and the generations the host
// has done with it.
type FollowState struct {
	Schema string      `json:"schema"`
	Target FleetTarget `json:"target"`
	// Applied is the generation whose binary change (swap or rollback) is
	// done.
	Applied uint32 `json:"applied,omitempty"`
	// Settled is the generation whose host settings are done; loops take
	// leases again.
	Settled uint32 `json:"settled,omitempty"`
	// Refused is the generation refused when it arrived, with why.
	Refused uint32 `json:"refused,omitempty"`
	Refusal string `json:"refusal,omitempty"`
	// Failed is the generation whose update failed, with why. Escalate is
	// set when the failure was a failed rollback: the host stops.
	Failed   uint32 `json:"failed,omitempty"`
	Failure  string `json:"failure,omitempty"`
	Escalate bool   `json:"escalate,omitempty"`
}

// FollowRole is what a following process is: a loop or the supervisor.
type FollowRole string

// Follow roles.
const (
	FollowLoop       FollowRole = "loop"
	FollowSupervisor FollowRole = "supervisor"
)

// FollowMarker is one following process's entry under fleetMarkersDir.
type FollowMarker struct {
	PID         int        `json:"pid"`
	Role        FollowRole `json:"role"`
	Version     string     `json:"version"`
	Repo        string     `json:"repo,omitempty"`
	RepoHomeDir string     `json:"repo_home_dir,omitempty"`
	Drained     bool       `json:"drained"`
	// Generation is the target generation the process last stepped on.
	Generation uint32 `json:"generation"`
	// RestartedFor is the generation the supervisor last restarted for, so a
	// restart that did not land on the target is not repeated.
	RestartedFor uint32 `json:"restarted_for,omitempty"`
	SeenAt       string `json:"seen_at"`
}

// DrainGate is how a loop stops and resumes taking work.
type DrainGate interface {
	// SetDraining stops taking new work with reason, or resumes with "".
	SetDraining(reason string)
	// Drained reports that no work is in flight.
	Drained() bool
}

// FollowOptions configures a Follower.
type FollowOptions struct {
	// Dir is the private root (~/.lotan) holding the shared files.
	Dir string
	// Role is FollowLoop or FollowSupervisor.
	Role FollowRole
	// Repo is the loop's owner/repo and RepoHomeDir its <private
	// root>/repos/<key>, where its host settings are written.
	Repo, RepoHomeDir string
	// Request is the update the updater runs: Current is this process's
	// version; Exe, RepoRoot, Targets, Runner and KeepSnapshots are passed on.
	Request Request
	// Drain is the loop's work gate; nil drains at once.
	Drain DrainGate
	// Notify hears every outcome once per change; nil discards it.
	Notify func(string)
}

// Follower runs a process's part of following the hub's target.
type Follower struct {
	// mu serializes Steps. Offer, which runs on the hub client's receive
	// goroutine, never takes it, so a long update does not stall the stream:
	// the state file's own lock orders it against a Step.
	mu        sync.Mutex
	o         FollowOptions
	pid       int
	apply     func(Request) (Result, error)
	rollback  func(context.Context, RollbackRequest) (RollbackResult, error)
	snapshots func() ([]SnapshotManifest, error)
	alive     func(pid int) bool
	now       func() time.Time
	// drainedSteps counts the consecutive steps this loop has been draining,
	// so a lease the hub sent before it saw the drain is not missed.
	drainedSteps int
	sayMu        sync.Mutex
	last         string
}

// NewFollower returns a Follower for o.
func NewFollower(o FollowOptions) *Follower {
	return &Follower{
		o: o, pid: os.Getpid(), apply: Apply, rollback: Rollback,
		snapshots: ListSnapshots, alive: processAlive, now: time.Now,
	}
}

// Offer stores t as the host's target when its generation is newer than the
// stored one. A target the host refuses is stored as refused, so no
// following process acts on it, and the refusal is returned.
func (f *Follower) Offer(t FleetTarget) error {
	var refusal error
	err := f.withState(func(st *FollowState) bool {
		if t.Generation == 0 || t.Generation <= st.Target.Generation {
			return false
		}
		*st = FollowState{Target: t}
		if refusal = f.validate(t); refusal != nil {
			st.Refused, st.Refusal = t.Generation, refusal.Error()
		}
		return true
	})
	if err != nil {
		return err
	}
	if refusal != nil {
		f.say(fmt.Sprintf("hub follow: refused fleet target %s (generation %d); nothing changed: %v", t.Version, t.Generation, refusal))
	}
	return refusal
}

// validate refuses a target with a setting off the list or a version this
// host must not move to.
func (f *Follower) validate(t FleetTarget) error {
	want, err := ParseVersion(t.Version)
	if err != nil {
		return fmt.Errorf("target version: %w", err)
	}
	for _, s := range t.Settings {
		if err := lifecycleconfig.CheckHostSetting(s.Key, s.Value); err != nil {
			return err
		}
		if strings.TrimSpace(s.Repo) == "" {
			return fmt.Errorf("host setting %q names no repository", s.Key)
		}
		if s.MinVersion != "" {
			if _, err := ParseVersion(s.MinVersion); err != nil {
				return fmt.Errorf("host setting %q minimum version: %w", s.Key, err)
			}
		}
	}
	cur, err := ParseVersion(f.o.Request.Current)
	if err != nil {
		return err
	}
	order := Compare(want, cur)
	switch {
	case !t.Rollback && order < 0:
		return fmt.Errorf("version %s is older than the running %s and the target is not a rollback", want, cur)
	case t.Rollback && order > 0:
		return fmt.Errorf("a rollback cannot move forward from %s to %s", cur, want)
	case t.Rollback && order < 0:
		if _, err := f.snapshotOf(want); err != nil {
			return err
		}
	}
	return nil
}

// snapshotOf is the newest snapshot of version v on this host.
func (f *Follower) snapshotOf(v Version) (SnapshotManifest, error) {
	snaps, err := f.snapshots()
	if err != nil {
		return SnapshotManifest{}, err
	}
	for _, m := range snaps {
		if sv, err := ParseVersion(m.Version); err == nil && Compare(sv, v) == 0 {
			return m, nil
		}
	}
	return SnapshotManifest{}, fmt.Errorf("version %s is not one of this host's rollback snapshots", v)
}

// Step runs one follow pass and reports whether the supervisor should
// restart now (always false for a loop, which the reload watch restarts).
func (f *Follower) Step() (restart bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, err := f.readState()
	if err != nil {
		f.say(fmt.Sprintf("hub follow: %v", err))
		if f.o.Role == FollowLoop {
			f.drain("", 0)
		}
		return false
	}
	if f.o.Role == FollowSupervisor {
		return f.stepSupervisor(st)
	}
	f.stepLoop(st)
	return false
}

func (f *Follower) stepLoop(st FollowState) {
	gen := st.Target.Generation
	switch {
	case gen == 0 || st.Refused == gen:
		f.drain("", gen)
		return
	case st.Failed == gen && st.Escalate:
		f.drain(fmt.Sprintf("host stopped: the rollback to lotan %s failed; manual recovery required", st.Target.Version), gen)
		f.say(fmt.Sprintf("hub follow: ESCALATE: the host rollback to lotan %s (generation %d) failed, so this host stops taking work: %s",
			st.Target.Version, gen, st.Failure))
		return
	case st.Failed == gen:
		f.drain("", gen)
		f.say(fmt.Sprintf("hub follow: staying on lotan %s: the update to %s (generation %d) failed: %s",
			f.o.Request.Current, st.Target.Version, gen, st.Failure))
		return
	}
	if f.onTarget(st.Target) {
		if st.Settled == gen {
			f.drain("", gen)
			return
		}
		f.drain(fmt.Sprintf("fleet update to lotan %s: waiting for every loop on this host to run it", st.Target.Version), gen)
		f.settle(st)
		if f.stateSettled(gen) {
			f.drain("", gen)
			f.say(fmt.Sprintf("hub follow: running the fleet target lotan %s (generation %d)", st.Target.Version, gen))
		}
		return
	}
	f.drain(fmt.Sprintf("fleet update from lotan %s to %s (generation %d)", f.o.Request.Current, st.Target.Version, gen), gen)
	if st.Applied == gen {
		return // the binary is changed; the reload watch restarts this loop
	}
	if !f.allLoops(func(m FollowMarker) bool { return m.Drained && m.Generation == gen }) {
		f.say(fmt.Sprintf("hub follow: draining for lotan %s (generation %d): waiting for every loop on this host to finish its work",
			st.Target.Version, gen))
		return
	}
	f.update(gen)
}

func (f *Follower) stepSupervisor(st FollowState) bool {
	gen := st.Target.Generation
	f.marker(gen)
	if gen == 0 || st.Refused == gen || st.Failed == gen || f.onTarget(st.Target) {
		return false
	}
	loops := f.liveLoops()
	if len(loops) == 0 && st.Applied != gen {
		// No loop on this host: the supervisor is the updater.
		f.update(gen)
		if st, _ = f.readState(); st.Applied == gen {
			_ = f.withState(func(s *FollowState) bool {
				if s.Target.Generation != gen || s.Settled == gen {
					return false
				}
				s.Settled = gen
				return true
			})
		}
	}
	if st, _ = f.readState(); st.Target.Generation != gen || st.Applied != gen || st.Settled != gen {
		return false
	}
	if !f.allLoops(func(m FollowMarker) bool { return sameVersion(m.Version, st.Target.Version) }) {
		return false
	}
	own, _ := f.readMarker(f.pid)
	if own.RestartedFor == gen {
		f.say(fmt.Sprintf("hub follow: the supervisor restarted for lotan %s (generation %d) but still runs %s; not restarting again",
			st.Target.Version, gen, f.o.Request.Current))
		return false
	}
	own.RestartedFor = gen
	f.writeMarker(own)
	f.say(fmt.Sprintf("hub follow: every loop on this host runs lotan %s; restarting the supervisor last", st.Target.Version))
	return true
}

// update takes the updater lock and moves the host to the target once per
// generation.
func (f *Follower) update(gen uint32) {
	unlock, ok, err := f.tryLock(fleetLockFile)
	if err != nil {
		f.say(fmt.Sprintf("hub follow: %v", err))
		return
	}
	if !ok {
		return // another process is the updater
	}
	defer unlock()
	st, err := f.readState()
	if err != nil || st.Target.Generation != gen || st.Applied == gen || st.Failed == gen || st.Refused == gen {
		return
	}
	var failure string
	escalate := false
	if st.Target.Rollback {
		failure, escalate = f.down(st.Target)
	} else {
		failure = f.up(st.Target)
	}
	_ = f.withState(func(s *FollowState) bool {
		if s.Target.Generation != gen {
			return false
		}
		if failure != "" {
			s.Failed, s.Failure, s.Escalate = gen, failure, escalate
		} else {
			s.Applied = gen
		}
		return true
	})
}

// up installs the target version.
func (f *Follower) up(t FleetTarget) string {
	req := f.o.Request
	req.Version = t.Version
	res, err := f.apply(req)
	if err != nil {
		return err.Error()
	}
	if !res.Swapped {
		return fmt.Sprintf("lotan %s was not installed", t.Version)
	}
	msg := fmt.Sprintf("hub follow: swapped lotan %s -> %s at %s%s for the fleet target (generation %d)",
		res.From, res.To, res.Exe, serverNote(res), t.Generation)
	if !res.AssetsOK() {
		msg += fmt.Sprintf(", but reconciling installed assets failed (%s)%s", failureSummary(res), failureAdvice(res))
	}
	f.say(msg)
	return ""
}

// down removes the target's host settings, then rolls back onto the newest
// snapshot of the target version, blocking the version it leaves.
func (f *Follower) down(t FleetTarget) (failure string, escalate bool) {
	want, err := ParseVersion(t.Version)
	if err != nil {
		return err.Error(), false
	}
	snap, err := f.snapshotOf(want)
	if err != nil {
		return err.Error(), false
	}
	for _, s := range t.Settings {
		if s.MinVersion != "" && !settingRefusedBy(s, want) {
			continue // the restored version accepts it
		}
		for _, dir := range f.repoHomes(s.Repo) {
			if err := lifecycleconfig.RemoveHostSetting(dir, s.Key); err != nil {
				return fmt.Sprintf("remove host setting %s for %s: %v", s.Key, s.Repo, err), false
			}
		}
	}
	req := f.o.Request
	res, err := f.rollback(context.Background(), RollbackRequest{
		SnapshotID:     snap.SnapshotID,
		BlockedVersion: req.Current,
		Reason:         fmt.Sprintf("hub fleet rollback to %s (generation %d)", t.Version, t.Generation),
		Exe:            req.Exe,
		RepoRoot:       req.RepoRoot,
		Runner:         req.Runner,
		SkipVerifyUser: true,
	})
	if err != nil {
		return err.Error(), res.FailedRollback
	}
	f.say(fmt.Sprintf("hub follow: rolled back lotan %s -> %s from snapshot %s for the fleet target (generation %d); %s is held",
		req.Current, res.RestoredVersion, res.SnapshotID, t.Generation, req.Current))
	return "", false
}

// settle writes the target's host settings once every loop runs the target,
// and marks the generation settled.
func (f *Follower) settle(st FollowState) {
	gen := st.Target.Generation
	if !f.allLoops(func(m FollowMarker) bool { return sameVersion(m.Version, st.Target.Version) }) {
		f.say(fmt.Sprintf("hub follow: running lotan %s; waiting for every loop on this host to restart onto it", st.Target.Version))
		return
	}
	unlock, ok, err := f.tryLock(fleetLockFile)
	if err != nil || !ok {
		return
	}
	defer unlock()
	if !st.Target.Rollback {
		cur, _ := ParseVersion(f.o.Request.Current)
		for _, s := range st.Target.Settings {
			if settingRefusedBy(s, cur) {
				continue
			}
			for _, dir := range f.repoHomes(s.Repo) {
				if err := lifecycleconfig.WriteHostSetting(dir, s.Key, s.Value); err != nil {
					f.say(fmt.Sprintf("hub follow: writing host setting %s for %s failed: %v", s.Key, s.Repo, err))
					return
				}
			}
		}
	}
	_ = f.withState(func(s *FollowState) bool {
		if s.Target.Generation != gen || s.Settled == gen {
			return false
		}
		s.Settled = gen
		return true
	})
}

// settingRefusedBy reports whether version v predates the setting's minimum
// version; a setting without one is accepted by every version.
func settingRefusedBy(s HostSetting, v Version) bool {
	if s.MinVersion == "" {
		return false
	}
	minV, err := ParseVersion(s.MinVersion)
	return err != nil || Compare(v, minV) < 0
}

func (f *Follower) stateSettled(gen uint32) bool {
	st, err := f.readState()
	return err == nil && st.Target.Generation == gen && st.Settled == gen
}

func (f *Follower) onTarget(t FleetTarget) bool {
	return sameVersion(f.o.Request.Current, t.Version)
}

func sameVersion(a, b string) bool {
	va, errA := ParseVersion(a)
	vb, errB := ParseVersion(b)
	return errA == nil && errB == nil && Compare(va, vb) == 0
}

// drain sets the loop's work gate, tracks how long it has drained and
// writes the loop's marker for generation gen.
func (f *Follower) drain(reason string, gen uint32) {
	if reason == "" {
		f.drainedSteps = 0
	} else {
		f.drainedSteps++
	}
	if f.o.Drain != nil {
		f.o.Drain.SetDraining(reason)
	}
	f.marker(gen)
}

// drained reports that this loop has drained for at least one earlier step
// and has no work in flight.
func (f *Follower) drained() bool {
	if f.drainedSteps < 2 {
		return false
	}
	return f.o.Drain == nil || f.o.Drain.Drained()
}

// marker writes this process's marker for generation gen.
func (f *Follower) marker(gen uint32) {
	own, _ := f.readMarker(f.pid)
	own.PID, own.Role, own.Version, own.Generation = f.pid, f.o.Role, f.o.Request.Current, gen
	own.Repo, own.RepoHomeDir = f.o.Repo, f.o.RepoHomeDir
	own.Drained = f.o.Role == FollowLoop && f.drained()
	f.writeMarker(own)
}

func (f *Follower) writeMarker(m FollowMarker) {
	m.SeenAt = f.now().UTC().Format(time.RFC3339)
	dir := filepath.Join(f.o.Dir, fleetMarkersDir)
	if err := ensurePrivateDir(dir); err != nil {
		f.say(fmt.Sprintf("hub follow: %v", err))
		return
	}
	if err := writeJSONAtomic(filepath.Join(dir, strconv.Itoa(m.PID)+".json"), m); err != nil {
		f.say(fmt.Sprintf("hub follow: %v", err))
	}
}

func (f *Follower) readMarker(pid int) (FollowMarker, bool) {
	var m FollowMarker
	ok := readJSON(filepath.Join(f.o.Dir, fleetMarkersDir, strconv.Itoa(pid)+".json"), &m) == nil
	return m, ok
}

// liveLoops is every loop marker of a live process refreshed within
// markerStale. Markers of dead processes are removed.
func (f *Follower) liveLoops() []FollowMarker {
	dir := filepath.Join(f.o.Dir, fleetMarkersDir)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []FollowMarker
	for _, e := range ents {
		pid, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		if err != nil || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var m FollowMarker
		if readJSON(filepath.Join(dir, e.Name()), &m) != nil || m.PID != pid {
			continue
		}
		if !f.alive(pid) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
			continue
		}
		seen, err := time.Parse(time.RFC3339, m.SeenAt)
		if err != nil || f.now().Sub(seen) > markerStale || m.Role != FollowLoop {
			continue
		}
		out = append(out, m)
	}
	return out
}

// allLoops reports whether every live loop satisfies ok.
func (f *Follower) allLoops(ok func(FollowMarker) bool) bool {
	return !slices.ContainsFunc(f.liveLoops(), func(m FollowMarker) bool { return !ok(m) })
}

// repoHomes is the distinct repository home directories of the live loops
// of repo.
func (f *Follower) repoHomes(repo string) []string {
	var dirs []string
	for _, m := range f.liveLoops() {
		if strings.EqualFold(m.Repo, repo) && m.RepoHomeDir != "" && !slices.Contains(dirs, m.RepoHomeDir) {
			dirs = append(dirs, m.RepoHomeDir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// readState reads FleetTargetFile; a missing file is the zero state.
func (f *Follower) readState() (FollowState, error) {
	var st FollowState
	err := readJSON(filepath.Join(f.o.Dir, FleetTargetFile), &st)
	if errors.Is(err, fs.ErrNotExist) {
		return FollowState{}, nil
	}
	if err != nil {
		return FollowState{}, fmt.Errorf("read %s: %w", FleetTargetFile, err)
	}
	return st, nil
}

// withState runs edit on the state under the state lock and saves it when
// edit reports a change.
func (f *Follower) withState(edit func(*FollowState) bool) error {
	if err := os.MkdirAll(f.o.Dir, 0o700); err != nil {
		return fmt.Errorf("hub follow: %w", err)
	}
	path := filepath.Join(f.o.Dir, fleetStateLock)
	lock, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // private-root lock file
	if err != nil {
		return fmt.Errorf("hub follow: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if err := flockRecord(int(lock.Fd()), path, stateLockWait); err != nil { //nolint:gosec // fd fits int
		return fmt.Errorf("hub follow: %w", err)
	}
	st, err := f.readState()
	if err != nil {
		return err
	}
	if !edit(&st) {
		return nil
	}
	st.Schema = FollowStateSchema
	return writeJSONAtomic(filepath.Join(f.o.Dir, FleetTargetFile), st)
}

// tryLock takes name's flock without waiting; ok is false when another
// process holds it.
func (f *Follower) tryLock(name string) (unlock func(), ok bool, err error) {
	path := filepath.Join(f.o.Dir, name)
	lock, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // private-root lock file
	if err != nil {
		return nil, false, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil { //nolint:gosec // fd fits int
		_ = lock.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() { _ = lock.Close() }, true, nil
}

// say notifies msg, terminal-scrubbed, unless it repeats the last one.
func (f *Follower) say(msg string) {
	f.sayMu.Lock()
	defer f.sayMu.Unlock()
	if msg == f.last {
		return
	}
	f.last = msg
	if f.o.Notify != nil {
		f.o.Notify(term.ScrubTerminalText(msg))
	}
}

func readJSON(path string, v any) error {
	file, err := os.Open(path) //nolint:gosec // private-root state file
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxFollowFile+1))
	if err != nil {
		return err
	}
	if len(data) > maxFollowFile {
		return fmt.Errorf("%s exceeds its size limit", path)
	}
	return json.Unmarshal(data, v)
}

func writeJSONAtomic(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".fleet-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// processAlive reports whether pid names a running process.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// FollowWatch is the reload.Poller of a loop that follows the hub: every
// FollowInterval it runs the Follower's step, and it reconciles its own
// targets once per process image like ReleaseWatch, but never fetches a
// release by itself. The wrapped source watch restarts the loop once the
// updater changed the binary.
type FollowWatch struct {
	inner    *ReleaseWatch
	follower *Follower
	interval time.Duration
	now      func() time.Time
	next     time.Time
}

// NewFollowWatch wraps source. notify may be nil.
func NewFollowWatch(source reload.Poller, follower *Follower, notify func(string)) *FollowWatch {
	inner := NewReleaseWatch(source, follower.o.Request, notify)
	inner.apply = func(r Request) (Result, error) { return Result{From: r.Current, To: r.Current}, nil }
	inner.readHold = nil
	return &FollowWatch{inner: inner, follower: follower, interval: FollowInterval, now: time.Now}
}

// Poll implements reload.Poller.
func (w *FollowWatch) Poll() reload.Decision {
	if now := w.now(); !now.Before(w.next) {
		w.next = now.Add(w.interval)
		w.follower.Step()
	}
	return w.inner.Poll()
}
