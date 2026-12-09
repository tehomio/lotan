package telemetry

import (
	"crypto/rand"
	"crypto/sha256"
	"strconv"

	"go.opentelemetry.io/otel/trace"
)

// Fixed span identities within one telemetry session.
const (
	IdentityRun   = "run"
	IdentityFocus = "focus"
)

// IdentityStage is the span identity of the named stage.
func IdentityStage(name string) string { return "stage:" + name }

// IdentityWorker is the span identity of the worker with the given spawn id.
func IdentityWorker(spawn string) string { return "worker:" + spawn }

// IdentityWait is the span identity of a wait of the given kind that began at
// journal sequence seq.
func IdentityWait(kind string, seq int64) string {
	return "wait:" + kind + ":" + strconv.FormatInt(seq, 10)
}

// IdentityStep is the span identity of the step that began at journal
// sequence seq.
func IdentityStep(seq int64) string { return "step:" + strconv.FormatInt(seq, 10) }

// IdentityWorkflow is the span identity of the workflow molecule mol.
func IdentityWorkflow(mol string) string { return "workflow:" + mol }

// NewTraceID returns a random, valid (non-zero) trace id.
func NewTraceID() trace.TraceID {
	var id trace.TraceID
	for !id.IsValid() {
		// crypto/rand.Read never returns an error on supported platforms.
		_, _ = rand.Read(id[:])
	}
	return id
}

// DeriveSpanID deterministically derives a valid span id for identity within
// the trace traceID: the first eight bytes of
// sha256(traceID || 0x00 || identity), forced non-zero.
func DeriveSpanID(traceID trace.TraceID, identity string) trace.SpanID {
	h := sha256.New()
	h.Write(traceID[:])
	h.Write([]byte{0})
	h.Write([]byte(identity))
	var b [8]byte
	copy(b[:], h.Sum(nil))
	return nonZeroSpanID(b)
}

// nonZeroSpanID returns b as a span id, setting its last byte to 1 when all
// eight bytes are zero (the all-zero span id is invalid).
func nonZeroSpanID(b [8]byte) trace.SpanID {
	if b == [8]byte{} {
		b[7] = 1
	}
	return trace.SpanID(b)
}

// randomSpanID returns a random, valid span id.
func randomSpanID() trace.SpanID {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return nonZeroSpanID(b)
}
