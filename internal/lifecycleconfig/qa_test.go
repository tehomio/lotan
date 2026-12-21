package lifecycleconfig

import (
	"reflect"
	"strings"
	"testing"
)

func TestResolveQADefaultsAreInactive(t *testing.T) {
	got, err := ResolveLayered(layeredFixture(t, "", "", ""))
	if err != nil {
		t.Fatal(err)
	}
	want := QA{
		Enabled:        Point[bool]{false, Core},
		Paths:          Point[[]string]{[]string{}, Core},
		SetupCommand:   Point[*string]{nil, Core},
		ProbeCommand:   Point[*string]{nil, Core},
		PreviewURL:     Point[*string]{nil, Core},
		MaxProbes:      Point[int]{6, Core},
		TimeoutSeconds: Point[int]{300, Core},
		Guidance:       Point[*string]{nil, Core},
	}
	if !reflect.DeepEqual(got.QA, want) {
		t.Fatalf("qa = %+v, want %+v", got.QA, want)
	}
}

func TestResolveQALayersAndClears(t *testing.T) {
	opts := layeredFixture(t,
		"[qa]\nprobe_command = \"global probe\"\nmax_probes = 3\n",
		"[qa]\nenabled = true\npaths = [\"internal/\"]\ntimeout_seconds = 600\n",
		"[qa]\nprobe_command = \"\"\nmax_probes = 20\n")

	got, err := ResolveQALayered(opts)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Enabled.Value || got.Enabled.Source != Repo {
		t.Errorf("enabled = %+v, want true from repo", got.Enabled)
	}
	if got.ProbeCommand.Value != nil || got.ProbeCommand.Source != HomeLocal {
		t.Errorf("probe_command = %+v, want cleared by home-local", got.ProbeCommand)
	}
	if got.MaxProbes.Value != 20 || got.MaxProbes.Source != HomeLocal {
		t.Errorf("max_probes = %+v, want 20 from home-local", got.MaxProbes)
	}
	if got.TimeoutSeconds.Value != 600 || got.TimeoutSeconds.Source != Repo {
		t.Errorf("timeout_seconds = %+v, want 600 from repo", got.TimeoutSeconds)
	}
}

func TestResolveQARefusesEnabledWithoutPaths(t *testing.T) {
	opts := layeredFixture(t, "", "[qa]\nenabled = true\n", "")
	if _, err := ResolveQALayered(opts); err == nil || !strings.Contains(err.Error(), "qa.paths is required") {
		t.Fatalf("ResolveQALayered() error = %v, want enabled-without-paths refusal", err)
	}
}

func TestResolveQARefusesInvalidDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name, repo string
	}{
		{"path traversal", "[qa]\nenabled = true\npaths = [\"../secrets\"]\n"},
		{"absolute path", "[qa]\nenabled = true\npaths = [\"/etc\"]\n"},
		{"unknown key", "[qa]\nenabled = true\npaths = [\"app/\"]\nexec = \"nope\"\n"},
		{"probes out of range", "[qa]\nmax_probes = 21\n"},
		{"timeout out of range", "[qa]\ntimeout_seconds = 29\n"},
		{"preview url userinfo", "[qa]\npreview_url = \"http://user@127.0.0.1:8080\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ResolveQALayered(layeredFixture(t, "", tc.repo, "")); err == nil {
				t.Fatalf("ResolveQALayered(%q) accepted an invalid [qa] table", tc.repo)
			}
		})
	}
}
