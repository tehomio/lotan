package telemetry_test

import (
	"testing"

	"github.com/tehomio/lotan/internal/telemetry"
)

func TestWorkerEnvMergesResourceAttributes(t *testing.T) {
	tid := sessionTID(t, sessionT1)
	sess := telemetry.Session{TraceID: tid}

	env := telemetry.WorkerEnv(sess, true, "sp1", "B", "R", "D", "E", "ER", "V",
		"service.name=x,tevel.bead.id=old,tevel.component=cli, ,custom=1")
	wantTP := "00-" + sessionT1 + "-" + telemetry.DeriveSpanID(tid, "worker:sp1").String() + "-01"
	if env["TRACEPARENT"] != wantTP {
		t.Fatalf("TRACEPARENT = %q, want %q", env["TRACEPARENT"], wantTP)
	}
	want := "service.name=x,custom=1,tevel.bead.id=B,tevel.run.id=R,tevel.epic.id=E,tevel.epic.root=ER,tevel.shachar.version=V,tevel.component=agent"
	if env["OTEL_RESOURCE_ATTRIBUTES"] != want {
		t.Fatalf("attrs = %q", env["OTEL_RESOURCE_ATTRIBUTES"])
	}
	if len(env) != 2 {
		t.Fatalf("keys = %v", env)
	}

	env = telemetry.WorkerEnv(sess, false, "sp1", "", "", "", "", "", "", "tevel.bead.id=keep")
	if _, has := env["TRACEPARENT"]; has || len(env) != 1 {
		t.Fatalf("env = %v", env)
	}
	if got := env["OTEL_RESOURCE_ATTRIBUTES"]; got != "tevel.bead.id=keep,tevel.component=agent" {
		t.Fatalf("attrs = %q", got)
	}

	env = telemetry.WorkerEnv(sess, false, "sp1", "B", "", "", "", "", "", "")
	if got := env["OTEL_RESOURCE_ATTRIBUTES"]; got != "tevel.bead.id=B,tevel.component=agent" {
		t.Fatalf("attrs = %q", got)
	}

	env = telemetry.WorkerEnv(sess, false, "sp1", "a,b c", "", "", "", "", "", "")
	if got := env["OTEL_RESOURCE_ATTRIBUTES"]; got != "tevel.bead.id=a%2Cb%20c,tevel.component=agent" {
		t.Fatalf("attrs = %q", got)
	}
}

func TestWorkerEnvDropsBareAndSpacedKeysKeepingOrder(t *testing.T) {
	sess := telemetry.Session{TraceID: sessionTID(t, sessionT1)}
	// bare entry equal to a set key, and a key padded with whitespace, are dropped;
	// the rest are kept trimmed in original order.
	existing := "  b = 2 ,tevel.run.id, tevel.run.id =old,a=1 ,tevel.run.id2=keep"
	env := telemetry.WorkerEnv(sess, false, "sp", "", "R", "", "", "", "", existing)
	want := "b = 2,a=1,tevel.run.id2=keep,tevel.run.id=R,tevel.component=agent"
	if got := env["OTEL_RESOURCE_ATTRIBUTES"]; got != want {
		t.Fatalf("attrs = %q, want %q", got, want)
	}
}

func TestWorkerEnvOkWithEmptyExistingAndPerSpawnTraceparent(t *testing.T) {
	tid := sessionTID(t, sessionT1)
	sess := telemetry.Session{TraceID: tid}
	e1 := telemetry.WorkerEnv(sess, true, "sp1", "", "", "", "", "", "", "")
	e2 := telemetry.WorkerEnv(sess, true, "sp2", "", "", "", "", "", "", "")
	if got := e1["OTEL_RESOURCE_ATTRIBUTES"]; got != "tevel.component=agent" || len(e1) != 2 {
		t.Fatalf("env = %v", e1)
	}
	if e1["TRACEPARENT"] == e2["TRACEPARENT"] {
		t.Fatalf("spawn ignored: %q", e1["TRACEPARENT"])
	}
	if want := "00-" + sessionT1 + "-" + telemetry.DeriveSpanID(tid, "worker:sp2").String() + "-01"; e2["TRACEPARENT"] != want {
		t.Fatalf("TRACEPARENT = %q, want %q", e2["TRACEPARENT"], want)
	}
}

func TestWorkerEnvStripsInheritedDomain(t *testing.T) {
	env := telemetry.WorkerEnv(telemetry.Session{}, false, "", "", "", "", "", "", "", "keep=1,tevel."+"domain=x,other=2")
	if got := env["OTEL_RESOURCE_ATTRIBUTES"]; got != "keep=1,other=2,tevel.component=agent" {
		t.Fatalf("attrs = %q", got)
	}
}
