package usage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// writeGlobalPolicy writes an agent directory holding a global multi-pass.json
// and returns the directory.
func writeGlobalPolicy(t *testing.T, body string) string {
	t.Helper()
	agent := t.TempDir()
	if err := os.WriteFile(filepath.Join(agent, PolicyFileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return agent
}

// TestNoPoolPolicyPublishesBothBaseLoginsEndToEnd runs the whole pipeline for
// an operator whose multi-pass.json has no pools: resolve, sample, publish,
// read back and match.
//
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Subscription accounts come from effective stock rotations
func TestNoPoolPolicyPublishesBothBaseLoginsEndToEnd(t *testing.T) {
	ctx := context.Background()
	clock := &fakeClock{t: t0}
	agent := writeGlobalPolicy(t, `{"pools":[]}`)
	project := t.TempDir()

	rotations, err := ResolveRotations(ctx, project, NewStockPolicy(agent))
	if err != nil {
		t.Fatal(err)
	}
	if want := rots([]string{"anthropic"}, []string{"openai-codex"}); !reflect.DeepEqual(rotations, want) {
		t.Fatalf("rotations = %+v, want both base logins", rotations)
	}

	// Only the anthropic base login is usable; there is no Codex entry.
	net := newFakeNet()
	reset5, reset7 := t0.Add(3*time.Hour), t0.Add(48*time.Hour)
	net.on("tok-claude", ok(claudeBody(cWin("42.5", reset5), cWin("17", reset7))))
	auth := writeAuthStore(t, map[string]any{"anthropic": oauth("tok-claude", t0.Add(time.Hour), nil)})
	snap, err := newTestSampler(auth, clock, net).Poll(ctx, rotations, nil, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	home := lotanHome(t)
	if err := WriteSnapshot(home, snap, clock.Now()); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSnapshot(home, clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	again, err := ResolveRotations(ctx, project, NewStockPolicy(agent))
	if err != nil {
		t.Fatal(err)
	}
	if err := got.Match(again); err != nil {
		t.Fatalf("the published snapshot must match an independent resolution: %v", err)
	}

	claude := member(t, got, Anthropic, "anthropic")
	if claude.Status != StatusFresh || claude.Sample == nil ||
		!claude.Sample.FiveHour.Present || claude.Sample.FiveHour.Utilization != 42.5 || !claude.Sample.FiveHour.ResetsAt.Equal(reset5) ||
		!claude.Sample.SevenDay.Present || claude.Sample.SevenDay.Utilization != 17 || !claude.Sample.SevenDay.ResetsAt.Equal(reset7) {
		t.Fatalf("anthropic member = %+v", claude)
	}
	codex := member(t, got, Codex, "openai-codex")
	if codex.Status != StatusUnavailable || codex.Sample != nil {
		t.Fatalf("openai-codex member = %+v", codex)
	}
	if tokens := net.tokens(); !reflect.DeepEqual(tokens, []string{"tok-claude"}) {
		t.Fatalf("requests = %v, want only the anthropic base login's", tokens)
	}

	// A generation built for an explicit-pool policy is not this rotation.
	poolAgent := writeGlobalPolicy(t, `{"subscriptions":[{"provider":"anthropic","index":2}],"pools":[{"name":"c","baseProvider":"anthropic","enabled":true,"members":["anthropic","anthropic-2"]}]}`)
	pooled, err := ResolveRotations(ctx, project, NewStockPolicy(poolAgent))
	if err != nil {
		t.Fatal(err)
	}
	poolNet := newFakeNet()
	poolNet.on("c1", ok(claudeBody(cWin("1", time.Time{}), "")))
	poolNet.on("c2", ok(claudeBody(cWin("2", time.Time{}), "")))
	poolAuth := writeAuthStore(t, map[string]any{"anthropic": oauth("c1", t0.Add(time.Hour), nil), "anthropic-2": oauth("c2", t0.Add(time.Hour), nil)})
	poolSnap, err := newTestSampler(poolAuth, clock, poolNet).Poll(ctx, pooled, nil, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := poolSnap.Match(rotations); !errors.Is(err, ErrRotationMismatch) {
		t.Fatalf("an explicit-pool generation matched the no-pool rotations: %v", err)
	}
	if err := got.Match(pooled); !errors.Is(err, ErrRotationMismatch) {
		t.Fatalf("the no-pool generation matched the explicit-pool rotations: %v", err)
	}
}
