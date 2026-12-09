package herdr

import (
	"testing"

	"github.com/tehomio/lotan/internal/process"
)

func TestEndpoint(t *testing.T) {
	cases := []struct {
		name    string
		session string
		env     map[string]string
		want    string
	}{
		{"explicit session wins", "A", map[string]string{EnvSession: "B", EnvSocketPath: "/s"}, "session:A"},
		{"env session beats socket", "", map[string]string{EnvSession: "B", EnvSocketPath: "/s"}, "session:B"},
		{"socket", "", map[string]string{EnvSocketPath: "/s"}, "socket:/s"},
		{"default socket", "", map[string]string{}, "socket:"},
		{"nil env", "", nil, "socket:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Endpoint(tc.session, tc.env); got != tc.want {
				t.Errorf("Endpoint = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestEndpointAgreesWithNewCLI pins the shared session resolution: the
// session Endpoint names is the one NewCLI puts on argv, both when the session
// comes from the environment and when an explicit session overrides it.
func TestEndpointAgreesWithNewCLI(t *testing.T) {
	cases := []struct {
		name    string
		session string
		env     map[string]string
		argv    string
		want    string
	}{
		{"env session", "", map[string]string{EnvSession: "B"}, "B", "session:B"},
		{"explicit session over env", "A", map[string]string{EnvSession: "B"}, "A", "session:A"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &process.RecordingRunner{}
			scriptSnapshot(t, r, tc.argv)
			if _, err := NewCLI(r, tc.session, tc.env, 2).Snapshot(); err != nil {
				t.Fatal(err)
			}
			assertCalls(t, r, [][]string{
				prefix(tc.argv, "workspace", "list"),
				prefix(tc.argv, "tab", "list", "--workspace", "w1"),
				prefix(tc.argv, "pane", "list", "--workspace", "w1"),
				prefix(tc.argv, "tab", "list", "--workspace", "w2"),
				prefix(tc.argv, "pane", "list", "--workspace", "w2"),
			})
			if got := Endpoint(tc.session, tc.env); got != tc.want {
				t.Errorf("Endpoint = %q, want %q", got, tc.want)
			}
		})
	}
}
