//go:build linux

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	usageclient "github.com/tehomio/lotan/internal/usage"
	"github.com/tehomio/lotan/internal/usagewriter"
)

// openTrap counts every open(2) of the watched files through inotify, so a
// row can require that a legacy input was never even opened.
type openTrap struct {
	fd    int
	names map[int]string
}

func newOpenTrap(t *testing.T, paths ...string) *openTrap {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatalf("inotify: %v", err)
	}
	trap := &openTrap{fd: fd, names: map[int]string{}}
	t.Cleanup(func() { _ = unix.Close(fd) })
	for _, p := range paths {
		wd, err := unix.InotifyAddWatch(fd, p, unix.IN_OPEN)
		if err != nil {
			t.Fatalf("watch %s: %v", p, err)
		}
		trap.names[wd] = p
	}
	return trap
}

// proveArmed opens path itself and fails unless the trap reports it: the
// trap's silence elsewhere is then evidence, not a blind watch.
func (o *openTrap) proveArmed(t *testing.T, path string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if got := o.opened(t); len(got) == 0 || got[0] != path {
		t.Fatalf("the trap missed a real open of %s: %v", path, got)
	}
}

// opened drains the events so far and returns the opened paths.
func (o *openTrap) opened(t *testing.T) []string {
	t.Helper()
	var out []string
	buf := make([]byte, 64*1024)
	for {
		n, err := unix.Read(o.fd, buf)
		if errors.Is(err, unix.EAGAIN) {
			return out
		}
		if err != nil {
			t.Fatalf("read inotify: %v", err)
		}
		for off := 0; off+unix.SizeofInotifyEvent <= n; {
			// struct inotify_event: int32 wd, uint32 mask, uint32 cookie, uint32 len, name[len].
			wd := int(int32(binary.NativeEndian.Uint32(buf[off:])))
			nameLen := int(binary.NativeEndian.Uint32(buf[off+12:]))
			out = append(out, o.names[wd])
			off += unix.SizeofInotifyEvent + nameLen
		}
	}
}

// plantLegacyInputs writes a fresh, valid legacy failover cache (a reading at
// 5% that would be headroom if anything read it) beside the auth store, and
// returns its path.
func plantLegacyInputs(t *testing.T, authFile string, at time.Time) string {
	t.Helper()
	path := filepath.Join(filepath.Dir(authFile), usageclient.FailoverStateFileName)
	body := fmt.Sprintf(`{"stateVersion":5,"usageByProvider":{"anthropic":{"fetchedAt":%d,`+
		`"primary":{"windowSeconds":18000,"usedPercent":5,"resetAt":%d}}}}`,
		at.UnixMilli(), at.Add(time.Hour).UnixMilli())
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// With an absent, corrupt or rotation-mismatched snapshot and a fresh valid
// legacy failover cache planted, neither role opens the cache (nor a follower
// the auth store), and no fresh headroom appears; only the valid-snapshot
// control is fresh. No role reads the usage-writer record: a follower never
// opens it, and the holder writes it only at its role boundary (an atomic
// replace, never an open of the record itself) and never opens it on a pass.
func TestUsageWriterRolesNeverOpenTheLegacyCache(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, f *readerFixture)
		fresh bool
	}{
		{"absent", func(*testing.T, *readerFixture) {}, false},
		{"corrupt", func(t *testing.T, f *readerFixture) { f.writeRaw(t, "{not json") }, false},
		{"rotation mismatch", func(t *testing.T, f *readerFixture) {
			publishSnapshot(t, f.home, rotationsOf(acctBase, acct2),
				freshAll(f.clock.now(), map[string]float64{acctBase: 5, acct2: 5}), f.w.stale, f.clock.now())
		}, false},
		{"valid control", func(t *testing.T, f *readerFixture) {
			f.write(t, freshAll(f.clock.now(), map[string]float64{acctBase: 60}))
		}, true},
	}
	for _, c := range cases {
		t.Run("follower "+c.name, func(t *testing.T) {
			f := newReaderFixture(t, 900, unitT0)
			cache := plantLegacyInputs(t, f.auth, unitT0)
			record := filepath.Join(f.home, usagewriter.RecordFileName)
			if err := os.WriteFile(record, []byte(strings.Repeat("a", 64)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			trap := newOpenTrap(t, cache, f.auth, record)
			c.setup(t, f)
			f.w.read()
			f.readAt(unitT0.Add(time.Minute))
			if got := trap.opened(t); len(got) != 0 {
				t.Fatalf("a follower opened %v", got)
			}
			obs := f.w.observe()
			if obs.Fresh != c.fresh || (c.fresh && obs.FreshPct != 60) || (!c.fresh && obs.Detected) {
				t.Fatalf("observation %+v, want fresh=%v and no headroom from the cache", obs, c.fresh)
			}
			trap.proveArmed(t, cache)
		})
	}
	t.Run("writer", func(t *testing.T) {
		usageHome(t)
		sampler := &fakeSampler{pct: 30}
		r := startWriter(t, sampler, nil, newRotationBox(acctBase))
		r.passes.wait(t)
		cache := plantLegacyInputs(t, r.w.authFile, time.Now())
		record := filepath.Join(r.w.home(), usagewriter.RecordFileName)
		trap := newOpenTrap(t, cache, record)
		r.ticks.ch <- time.Now()
		r.passes.wait(t)
		if got := trap.opened(t); len(got) != 0 {
			t.Fatalf("the writer opened %v", got)
		}
		if obs := r.w.observe(); !obs.Fresh || obs.FreshPct != 30 {
			t.Fatalf("writer observation %+v, want its own published 30%%", obs)
		}
		trap.proveArmed(t, cache)
	})
}
