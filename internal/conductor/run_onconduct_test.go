package conductor

import (
	"errors"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/scheduler"
)

// onConductCounter installs a counting OnConduct and returns the count.
func onConductCounter(w *world, onCall func()) *int {
	n := new(int)
	w.seams.OnConduct = func() {
		*n++
		if onCall != nil {
			onCall()
		}
	}
	return n
}

func TestOnConductFiresOncePerConduct(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	n := onConductCounter(w, nil)

	cycleRun(t, w, 0.0, 2)

	if *n != 1 {
		t.Errorf("OnConduct calls = %d, want 1", *n)
	}
}

func TestOnConductFiresBeforeTheFirstRotation(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	servedAtConduct := -1
	n := onConductCounter(w, func() { servedAtConduct = len(w.rec.domainsServed()) })

	cycleRun(t, w, 0.0, 2)

	if *n != 1 || servedAtConduct != 0 {
		t.Errorf("calls = %d, services before OnConduct = %d, want 1 and 0", *n, servedAtConduct)
	}
	if got := len(w.rec.domainsServed()); got != 2 {
		t.Errorf("services = %d, want 2", got)
	}
}

func TestOnConductNeverFiresForAFollower(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	cycleHold(t, cfg.StateDir)
	cycleBoundSleeps(t, w, 4)
	n := onConductCounter(w, nil)
	w.rec.hooks = append(w.rec.hooks, func() {
		cycleAppendReport(t, cfg, testFleet, "report:"+testFleet)
	})

	if _, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, cycleSelfRegistration(testFleet, testTab)); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if *n != 0 {
		t.Errorf("OnConduct calls = %d for a follower, want 0", *n)
	}
}

func TestOnConductFiresOnPromotion(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	incumbent := cycleHold(t, cfg.StateDir)
	cycleBoundSleeps(t, w, 4)
	n := onConductCounter(w, nil)
	w.rec.hooks = append(w.rec.hooks, func() {
		if *n != 0 {
			t.Errorf("OnConduct fired before the incumbent released")
		}
		if err := incumbent.Release(); err != nil {
			t.Errorf("incumbent release: %v", err)
		}
	})

	if _, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, cycleSelfRegistration(testFleet, testTab)); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if *n != 1 {
		t.Errorf("OnConduct calls = %d after promotion, want 1", *n)
	}
}

func TestOnConductNeverFiresForRotateOnce(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	n := onConductCounter(w, nil)

	if _, err := RotateOnce(cfg, w.store, w.seams, false, false); err != nil {
		t.Fatalf("RotateOnce: %v", err)
	}

	if *n != 0 {
		t.Errorf("OnConduct calls = %d for RotateOnce, want 0", *n)
	}
}

func TestOnConductNotCalledWhenConductStartFails(t *testing.T) {
	cfg := cycleRepo(t)
	refusal := errors.New("no terminal to build a scheduler over")
	w := buildWorld(t, cfg, worldSchedulerFails(refusal))
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	n := onConductCounter(w, nil)

	if _, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, nil); !errors.Is(err, refusal) {
		t.Fatalf("Run() error = %v, want the seam's refusal", err)
	}

	if *n != 0 {
		t.Errorf("OnConduct calls = %d, want 0", *n)
	}
}

// prepareRecorder installs PrepareConduct and OnConduct seams that append
// their names, and a MakeScheduler wrapper that records "conduct-start", to
// order, and returns order. PrepareConduct answers err.
func prepareRecorder(w *world, err error) *[]string {
	order := new([]string)
	w.seams.PrepareConduct = func() error {
		*order = append(*order, "prepare")
		return err
	}
	w.seams.OnConduct = func() { *order = append(*order, "on-conduct") }
	inner := w.seams.MakeScheduler
	w.seams.MakeScheduler = func(c config.Config, probe func() *pressure.Snapshot, scope scheduler.ScopeMemoryFunc) (Fleet, error) {
		*order = append(*order, "conduct-start")
		return inner(c, probe, scope)
	}
	return order
}

func TestPrepareConductRunsOnceBeforeConductStartAndOnConduct(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	order := prepareRecorder(w, nil)

	cycleRun(t, w, 0.0, 2)

	if want := []string{"prepare", "conduct-start", "on-conduct"}; !reflect.DeepEqual(*order, want) {
		t.Errorf("order = %v, want %v", *order, want)
	}
	if got := len(w.rec.domainsServed()); got != 2 {
		t.Errorf("services = %d, want 2", got)
	}
}

// A refusal ends Run with the seam's error before ConductStart, OnConduct or
// any rotation, and is not retried.
func TestPrepareConductRefusalEndsTheRunWithoutConducting(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	refusal := errors.New("usage writer lease contended")
	order := prepareRecorder(w, refusal)

	if _, err := Run(cfg, w.store, w.seams, 0.0, 3, false, false, nil); !errors.Is(err, refusal) {
		t.Fatalf("Run() error = %v, want the seam's refusal", err)
	}

	if want := []string{"prepare"}; !reflect.DeepEqual(*order, want) {
		t.Errorf("order = %v, want %v (one refusal, nothing after it)", *order, want)
	}
	if got := len(w.rec.domainsServed()); got != 0 {
		t.Errorf("services = %d after a refusal, want 0", got)
	}
}

func TestPrepareConductNeverRunsForAFollowerOrRotateOnce(t *testing.T) {
	t.Run("follower", func(t *testing.T) {
		cfg := cycleRepo(t)
		w := buildWorld(t, cfg)
		registerTestFleet(t, cfg, nil, fleets.SourceServe)
		cycleHold(t, cfg.StateDir)
		cycleBoundSleeps(t, w, 4)
		order := prepareRecorder(w, nil)
		w.rec.hooks = append(w.rec.hooks, func() {
			cycleAppendReport(t, cfg, testFleet, "report:"+testFleet)
		})
		if _, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, cycleSelfRegistration(testFleet, testTab)); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(*order) != 0 {
			t.Errorf("a follower ran %v", *order)
		}
	})
	t.Run("rotate once", func(t *testing.T) {
		cfg := cycleRepo(t)
		w := buildWorld(t, cfg)
		registerTestFleet(t, cfg, nil, fleets.SourceServe)
		order := prepareRecorder(w, nil)
		if _, err := RotateOnce(cfg, w.store, w.seams, false, false); err != nil {
			t.Fatalf("RotateOnce: %v", err)
		}
		if want := []string{"conduct-start"}; !reflect.DeepEqual(*order, want) {
			t.Errorf("RotateOnce order = %v, want %v", *order, want)
		}
	})
}

// A promoted follower prepares on its promotion, before it announces itself
// or starts conducting.
func TestPrepareConductRunsOnPromotion(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	incumbent := cycleHold(t, cfg.StateDir)
	cycleBoundSleeps(t, w, 4)
	order := prepareRecorder(w, nil)
	w.rec.hooks = append(w.rec.hooks, func() {
		if len(*order) != 0 {
			t.Errorf("prepared before the incumbent released: %v", *order)
		}
		if err := incumbent.Release(); err != nil {
			t.Errorf("incumbent release: %v", err)
		}
	})

	if _, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, cycleSelfRegistration(testFleet, testTab)); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if want := []string{"prepare", "conduct-start", "on-conduct"}; !reflect.DeepEqual(*order, want) {
		t.Errorf("order after promotion = %v, want %v", *order, want)
	}
}
