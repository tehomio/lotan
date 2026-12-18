package supervisorrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisor"
)

// The deterministic loops (design supervisor-runtime §6). Each runs in Go and
// costs no LLM tokens. A loop pass reports Anomalies, and only a new anomaly
// wakes the LLM; a quiet pass changes nothing the harness can see.

// Cadences and thresholds of the deterministic loops.
const (
	HubHeartbeatInterval   = 10 * time.Second
	LocalHeartbeatInterval = 5 * time.Minute
	VaultRenewInterval     = 10 * time.Minute
	TmpCleanupInterval     = 10 * time.Minute
	PluginPollInterval     = 30 * time.Second

	// TmpPruneAbovePercent starts a /tmp prune; TmpWakeAbovePercent wakes the
	// LLM when usage is still above it after pruning.
	TmpPruneAbovePercent = 70.0
	TmpWakeAbovePercent  = 80.0
	// TmpPruneAge is how long a temp directory must be untouched to be pruned.
	TmpPruneAge = 2 * time.Hour
)

// Clock abstracts time so the loops are deterministic under test.
type Clock interface {
	Now() time.Time
	// NewTicker fires every d until stopped.
	NewTicker(d time.Duration) Timer
	// NewTimer fires once after d unless stopped.
	NewTimer(d time.Duration) Timer
}

// Timer is a stoppable timer or ticker channel.
type Timer interface {
	C() <-chan time.Time
	Stop()
}

// SystemClock is the real-time Clock.
type SystemClock struct{}

// Now implements Clock.
func (SystemClock) Now() time.Time { return time.Now() }

// NewTicker implements Clock.
func (SystemClock) NewTicker(d time.Duration) Timer { return sysTicker{time.NewTicker(d)} }

// NewTimer implements Clock.
func (SystemClock) NewTimer(d time.Duration) Timer { return sysTimer{time.NewTimer(d)} }

type sysTicker struct{ t *time.Ticker }

func (s sysTicker) C() <-chan time.Time { return s.t.C }
func (s sysTicker) Stop()               { s.t.Stop() }

type sysTimer struct{ t *time.Timer }

func (s sysTimer) C() <-chan time.Time { return s.t.C }
func (s sysTimer) Stop()               { s.t.Stop() }

// HeartbeatFunc reports liveness to one sink (the Hub stream or the local
// registry). A failure is logged and retried on the next beat; it never wakes
// the LLM.
type HeartbeatFunc func(ctx context.Context, now time.Time) error

// RegistryHeartbeat is the local-registry HeartbeatFunc: it refreshes entry
// in the supervisor registry under home.
func RegistryHeartbeat(home string, entry supervisor.Entry) HeartbeatFunc {
	return func(_ context.Context, now time.Time) error {
		e := entry
		e.LastSeen = now.UTC()
		return supervisor.UpsertRegistry(home, e, now)
	}
}

// ErrVaultReauth is returned by a VaultRenewer when the token cannot be
// renewed without interactive re-authentication.
var ErrVaultReauth = errors.New("vault token needs interactive re-authentication")

// VaultRenewer renews the existing Vault token. It owns the token and its
// transport; the runner never sees the token. Errors must not carry token
// material: the runner reports only that renewal failed.
type VaultRenewer interface {
	Renew(ctx context.Context) error
}

// TmpCleaner measures and prunes the temp filesystem.
type TmpCleaner interface {
	// UsedPercent is the filesystem usage, 0..100.
	UsedPercent(ctx context.Context) (float64, error)
	// Prune removes dead temp directories not touched since cutoff and
	// returns how many it removed.
	Prune(ctx context.Context, cutoff time.Time) (int, error)
}

// Anomaly is a condition worth the LLM's attention. Key identifies it so a
// persisting condition wakes the LLM once, not on every pass.
type Anomaly struct {
	Key     string
	Summary string
}

// StatusReport is one collected status snapshot: the table for the Hub/TUI,
// plus the anomalies (stalled, exhausted or parked runs, closeouts awaiting a
// release, alert or renovate triggers) that warrant a wake.
type StatusReport struct {
	SummaryText string
	Instances   []json.RawMessage
	Anomalies   []Anomaly
}

// StatusCollector gathers the drain/usage status snapshot.
type StatusCollector interface {
	Collect(ctx context.Context) (StatusReport, error)
}

// vaultPass renews the Vault token. A token that needs interactive
// re-authentication wakes the LLM only when escalate is set; otherwise it is
// logged and the pass is quiet. Any other failure always wakes, by key, and
// never carries the renewer's error text. onRenewed, when set, is called after a
// successful renewal.
func vaultPass(ctx context.Context, v VaultRenewer, escalate bool, logf func(string, ...any), onRenewed func()) []Anomaly {
	err := v.Renew(ctx)
	switch {
	case err == nil:
		if onRenewed != nil {
			onRenewed()
		}
		return nil
	case errors.Is(err, ErrVaultReauth):
		if !escalate {
			if logf != nil {
				logf("vault token needs interactive re-authentication (escalate_interactive_auth = false; not waking the supervisor)")
			}
			return nil
		}
		return []Anomaly{{Key: "vault:reauth", Summary: "Vault token cannot be renewed; interactive re-authentication is needed"}}
	default:
		return []Anomaly{{Key: "vault:renew", Summary: "Vault token renewal failed"}}
	}
}

// tmpPass prunes above cfg.PrunePercent (entries untouched for
// cfg.MinAgeMinutes) and wakes while usage stays above cfg.AlertPercent; a
// threshold at or below zero falls back to its default.
func tmpPass(ctx context.Context, t TmpCleaner, now time.Time, cfg config.SupervisorHostHygiene) []Anomaly {
	prunePct, alertPct, minAge := TmpPruneAbovePercent, TmpWakeAbovePercent, TmpPruneAge
	if cfg.PrunePercent > 0 {
		prunePct = float64(cfg.PrunePercent)
	}
	if cfg.AlertPercent > 0 {
		alertPct = float64(cfg.AlertPercent)
	}
	if cfg.MinAgeMinutes > 0 {
		minAge = time.Duration(cfg.MinAgeMinutes) * time.Minute
	}
	used, err := t.UsedPercent(ctx)
	if err != nil {
		return []Anomaly{{Key: "tmp:usage", Summary: "cannot measure /tmp usage: " + err.Error()}}
	}
	if used > prunePct {
		if _, err := t.Prune(ctx, now.Add(-minAge)); err != nil {
			return []Anomaly{{Key: "tmp:prune", Summary: "/tmp cleanup failed: " + err.Error()}}
		}
		if used, err = t.UsedPercent(ctx); err != nil {
			return []Anomaly{{Key: "tmp:usage", Summary: "cannot measure /tmp usage: " + err.Error()}}
		}
	}
	if used > alertPct {
		return []Anomaly{{Key: "tmp:full", Summary: fmt.Sprintf("/tmp is still %.0f%% full after cleanup", used)}}
	}
	return nil
}

func statusPass(ctx context.Context, c StatusCollector, now time.Time) (StatusSnapshot, []Anomaly) {
	rep, err := c.Collect(ctx)
	if err != nil {
		return StatusSnapshot{}, []Anomaly{{Key: "status:collect", Summary: "status snapshot failed: " + err.Error()}}
	}
	return StatusSnapshot{GeneratedAt: now.UTC(), SummaryText: rep.SummaryText, Instances: rep.Instances}, rep.Anomalies
}

// heartbeatLoop calls fn every interval until ctx ends. It runs in its own
// goroutine because a slow sink must not stall the orchestrator.
func heartbeatLoop(ctx context.Context, tick Timer, fn HeartbeatFunc, logf func(string, ...any), wg *sync.WaitGroup) {
	defer wg.Done()
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C():
			if err := fn(ctx, now); err != nil && ctx.Err() == nil {
				logf("heartbeat failed: %v", err)
			}
		}
	}
}

// TmpFS is the TmpCleaner for a directory on the temp filesystem. Prune is
// deliberately conservative: it removes only top-level directories named
// pytest-*, tmp* or go-build*, owned by the current user, on the same device
// as Root (a bind mount is never entered), whose whole tree is untouched
// since the cutoff. Symlinks are never followed.
type TmpFS struct {
	Root string
}

// NewTmpFS returns the cleaner for /tmp.
func NewTmpFS() TmpFS { return TmpFS{Root: os.TempDir()} }

// NewTmpFSAt returns the cleaner for the temp filesystem rooted at root.
func NewTmpFSAt(root string) TmpFS { return TmpFS{Root: root} }

var tmpPrunePrefixes = []string{"pytest-", "tmp", "go-build"}

// UsedPercent implements TmpCleaner, measured as df does.
func (t TmpFS) UsedPercent(ctx context.Context) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var st unix.Statfs_t
	if err := unix.Statfs(t.Root, &st); err != nil {
		return 0, fmt.Errorf("statfs %s: %w", t.Root, err)
	}
	used := float64(st.Blocks) - float64(st.Bfree)
	total := used + float64(st.Bavail)
	if total <= 0 {
		return 0, nil
	}
	return used / total * 100, nil
}

// Prune implements TmpCleaner.
func (t TmpFS) Prune(ctx context.Context, cutoff time.Time) (int, error) {
	rootInfo, err := os.Lstat(t.Root)
	if err != nil {
		return 0, err
	}
	rootDev, ok := statDev(rootInfo)
	if !ok {
		return 0, fmt.Errorf("stat %s: no device id", t.Root)
	}
	entries, err := os.ReadDir(t.Root)
	if err != nil {
		return 0, err
	}
	uid := uint32(os.Geteuid())
	removed := 0
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if !e.IsDir() || !hasAnyPrefix(e.Name(), tmpPrunePrefixes) {
			continue
		}
		path := filepath.Join(t.Root, e.Name())
		if !deadTree(ctx, path, rootDev, uid, cutoff) {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

func hasAnyPrefix(name string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func statDev(info fs.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true //nolint:unconvert // Dev's width differs per platform
}

// deadTree reports whether every entry under dir is on dev, owned by uid and
// last modified before cutoff. It stops, reporting false, when ctx ends.
func deadTree(ctx context.Context, dir string, dev uint64, uid uint32, cutoff time.Time) bool {
	dead := true
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			dead = false
			return fs.SkipAll
		}
		info, err := d.Info()
		if err != nil {
			dead = false
			return fs.SkipAll
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || uint64(st.Dev) != dev || st.Uid != uid || !info.ModTime().Before(cutoff) { //nolint:unconvert // Dev's width differs per platform
			dead = false
			return fs.SkipAll
		}
		return nil
	})
	return err == nil && dead
}
