package model

import (
	"github.com/tehomio/lotan/internal/events"
	"testing"
)

func TestRefreshHoldReplay(t *testing.T) {
	held := evt(events.RunRefreshHeld, nil)
	release := func(reason any) events.Event { return evt(events.RunRefreshHoldReleased, d{"reason": reason}) }
	tests := []struct {
		name    string
		records []events.Event
		want    bool
	}{
		{"held", []events.Event{held}, true},
		{"released", []events.Event{held, release("x")}, false},
		{"held again", []events.Event{held, release("x"), held}, true},
		{"release alone", []events.Event{release("x")}, false},
		{"missing reason", []events.Event{held, evt(events.RunRefreshHoldReleased, nil)}, true},
		{"blank reason", []events.Event{held, release("  ")}, true},
		{"non-string reason", []events.Event{held, release(7)}, true},
		{"finished held", []events.Event{held, workerEvt(events.WorkerFinished, d{"exit_code": 0})}, true},
		{"finished released", []events.Event{held, release("x"), workerEvt(events.WorkerFinished, d{"exit_code": 0})}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := Replay("tevel-a1", tt.records)
			if state.RefreshHeld != tt.want {
				t.Fatalf("RefreshHeld = %v, want %v", state.RefreshHeld, tt.want)
			}
			if (tt.name == "finished held" || tt.name == "finished released") && state.Phase != "finished" {
				t.Fatalf("Phase = %q, want finished", state.Phase)
			}
		})
	}
}
