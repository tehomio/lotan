package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/throttle"
)

// A config that still carries the retired HTTP-probe [usage] keys loads with
// exactly one warning per key per load (never the value), shows none of them
// in the JSON view, and its throttle runs from the published snapshot
// without a single request reaching the retired endpoint.
func TestServeWithRetiredUsageKeysWarnsAndReadsSnapshot(t *testing.T) {
	lowerUsagePollFloor(t)
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		t.Errorf("retired usage endpoint received a request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "retired", http.StatusGone)
	}))
	defer srv.Close()

	auth := wiringAuthFile(t)
	now := time.Now()
	home := usageHome(t)
	publishSnapshot(t, home, rotationsOf(acctBase), map[string]stateEntry{
		acctBase: {fetchedAt: now, five: win(96, now.Add(3*time.Hour)), seven: win(40, now.Add(48*time.Hour))},
	}, 15*time.Minute, now)
	repo := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	toml := fmt.Sprintf("[usage]\nauth_file = %q\nendpoint = %q\ntimeout_seconds = 5\nhalted_poll_seconds = 60\npoll_seconds = 0.01\n",
		auth, srv.URL+"/secret-path")
	if err := os.WriteFile(cfgPath, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}

	var warnings bytes.Buffer
	old := config.RetiredKeyWarnings
	config.RetiredKeyWarnings = &warnings
	t.Cleanup(func() { config.RetiredKeyWarnings = old })

	// (a) the config view.
	var out, errb bytes.Buffer
	if code := run([]string{"--repo", repo, "--config", cfgPath, "--json", "config"}, &out, &errb); code != exitOK {
		t.Fatalf("config exit %d\nstdout=%s\nstderr=%s", code, out.String(), errb.String())
	}
	loadsInView := 0
	text := warnings.String()
	for _, key := range config.RetiredUsageKeys {
		needle := "usage." + key + " is retired"
		n := strings.Count(text, needle)
		if n == 0 {
			t.Fatalf("no warning names usage.%s:\n%s", key, text)
		}
		if loadsInView == 0 {
			loadsInView = n
		} else if n != loadsInView {
			t.Fatalf("usage.%s warned %d times, other keys %d:\n%s", key, n, loadsInView, text)
		}
	}
	// The explicit layer is the only layer setting the keys, so each load
	// costs exactly one line per key.
	if got, want := strings.Count(text, "\n"), loadsInView*len(config.RetiredUsageKeys); got != want {
		t.Fatalf("%d warning lines, want %d (one per key per load):\n%s", got, want, text)
	}
	for _, secret := range []string{srv.URL, "secret-path", "https://x/y"} {
		if strings.Contains(text, secret) || strings.Contains(out.String(), secret) || strings.Contains(errb.String(), secret) {
			t.Fatalf("a retired key's value %q leaked into an output", secret)
		}
	}
	var view map[string]any
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("config JSON view: %v\n%s", err, out.String())
	}
	usage, ok := view["usage"].(map[string]any)
	if !ok {
		t.Fatalf("JSON view has no usage object: %v", view["usage"])
	}
	if usage["mode"] != config.UsageModeSubscription {
		t.Fatalf("JSON view usage = %v, want mode %q", usage, config.UsageModeSubscription)
	}
	for _, key := range config.RetiredUsageKeys {
		if _, present := usage[key]; present {
			t.Fatalf("JSON view usage carries retired key %q: %v", key, usage)
		}
	}

	// (b) the throttle, from the same config file.
	before := strings.Count(warnings.String(), "\n")
	cfg, err := config.Load(repo, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(warnings.String(), "\n") - before; got != len(config.RetiredUsageKeys) {
		t.Fatalf("one Load warned %d lines, want %d", got, len(config.RetiredUsageKeys))
	}
	if cfg.Usage.APIMode() || cfg.Usage.AuthFile != auth {
		t.Fatalf("loaded usage config = %+v", cfg.Usage)
	}
	w := buildUsageWiring(cfg, nil, nil)
	if w == nil {
		t.Fatal("subscription-mode config built no wiring")
	}
	t.Cleanup(w.stop)
	asFollower(t, w, home, newRotationBox(acctBase))
	reads := countReads(w)

	w.read()
	dec, err := w.controller.Advance(4)
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Detected || !dec.Halted || dec.Level != throttle.LevelHalted || dec.Pct != 96 {
		t.Fatalf("first read of the snapshot: decision %+v, want detected, halted at 96%%", dec)
	}
	w.read()
	w.read()
	if n := reads.count(); n != 3 {
		t.Fatalf("%d snapshot reads, want 3", n)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("the retired endpoint saw %d requests, want 0", n)
	}
}
