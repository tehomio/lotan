package runrecord

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/BurntSushi/toml"
)

type fixtureStep struct {
	ID          string  `toml:"id"`
	Description string  `json:"description" toml:"description"`
	Phase       *string `json:"phase" toml:"phase,omitempty"`
}

func document(t *testing.T, steps []fixtureStep) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(struct {
		Steps []fixtureStep `toml:"steps"`
	}{steps}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func TestPhaseFixture(t *testing.T) {
	b, err := os.ReadFile("../../.shachar/scripts/testdata/phase_tokens.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name   string            `json:"name"`
			Steps  []fixtureStep     `json:"steps"`
			Tokens map[string]string `json:"tokens"`
			Error  string            `json:"error"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(b, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, c := range fixture.Cases {
		t.Run(c.Name, func(t *testing.T) {
			for i := range c.Steps {
				c.Steps[i].ID = fmt.Sprintf("s%d", i)
			}
			m, err := LoadPhases(map[string][]byte{"fixture.toml": document(t, c.Steps)})
			if c.Error != "" {
				if !errors.Is(err, ErrMissingPhase) && !errors.Is(err, ErrUnknownPhase) && !errors.Is(err, ErrPhaseConflict) {
					t.Fatalf("expected typed error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(m.Tokens(), c.Tokens) {
				t.Fatalf("got %v want %v", m.Tokens(), c.Tokens)
			}
		})
	}
}
func TestPhaseResolution(t *testing.T) {
	ship, plan, review := "ship", "plan", "review"
	content := document(t, []fixtureStep{{ID: "s0", Description: "report_position.py pull-request.create x report_position.py pull-request.end x", Phase: &ship}, {ID: "s1", Description: "report_position.py build.end x report_position.py build.plan x", Phase: &plan}, {ID: "s2", Description: "report_position.py build.end x report_position.py build.plan-review x", Phase: &review}})
	m, err := LoadPhases(map[string][]byte{"z.toml": content})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	want := Declaration{Phase: ship, Path: "z.toml", SHA256: hex.EncodeToString(sum[:])}
	if got, ok := m.Resolve("pull-request.create"); !ok || got != want {
		t.Fatalf("got %#v %v", got, ok)
	}
	for _, token := range []string{"pull-request.end", "build.end", "absent.step"} {
		if got, ok := m.Resolve(token); ok || got.Phase != PhaseUnknown {
			t.Fatalf("%s: %#v %v", token, got, ok)
		}
	}
	if m.Tokens()["build.plan"] != plan || m.Tokens()["build.plan-review"] != review {
		t.Fatal(m.Tokens())
	}
	_, err = LoadPhases(map[string][]byte{"missing": document(t, []fixtureStep{{ID: "s", Description: "report_position.py x.y z"}})})
	if !errors.Is(err, ErrMissingPhase) {
		t.Fatal(err)
	}
}
func TestPhaseFirstDeclaration(t *testing.T) {
	p := "plan"
	b := document(t, []fixtureStep{{ID: "s", Description: "report_position.py build.plan x", Phase: &p}})
	m, err := LoadPhases(map[string][]byte{"z": b, "a": b})
	if err != nil {
		t.Fatal(err)
	}
	d, _ := m.Resolve("build.plan")
	if d.Path != "a" {
		t.Fatal(d)
	}
	tokens := m.Tokens()
	tokens["build.plan"] = "bad"
	if m.Tokens()["build.plan"] != "plan" {
		t.Fatal("Tokens leaked map")
	}
}
