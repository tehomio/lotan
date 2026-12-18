package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"

	"github.com/tehomio/lotan/internal/supervisorrun"
)

func TestSupervisorAttachSelfReleaseSendsControlFrame(t *testing.T) {
	var wire bytes.Buffer
	s := &attachSession{enc: json.NewEncoder(&wire), out: io.Discard, acks: map[string]bool{}}
	if s.command("/self-release") {
		t.Fatal("/self-release detached the session")
	}
	var got supervisorrun.ClientFrame
	if err := json.Unmarshal(wire.Bytes(), &got); err != nil {
		t.Fatalf("decoding the frame %q: %v", wire.String(), err)
	}
	if got.Type != "control" || got.Action != "self_release" {
		t.Fatalf("frame = %+v, want a control self_release", got)
	}
}
