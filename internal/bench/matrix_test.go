package bench_test

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/bench"
)

func TestAblation4MountsSurfacesPerArm(t *testing.T) {
	m := bench.Ablation4()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	want := map[string]bench.Arm{
		"bare":          {Name: "bare"},
		"context-only":  {Name: "context-only", Context: true},
		"skills-only":   {Name: "skills-only", Skills: true},
		"full-baseline": {Name: "full-baseline", Context: true, Skills: true, Persona: true},
	}
	if got := m.ArmNames(); !reflect.DeepEqual(got, []string{"bare", "context-only", "skills-only", "full-baseline"}) {
		t.Fatalf("arms = %v", got)
	}
	for _, a := range m.Arms {
		if a != want[a.Name] {
			t.Errorf("arm %s = %+v, want %+v", a.Name, a, want[a.Name])
		}
	}
}

func TestCandidateArmAppendsWithoutMutatingPreset(t *testing.T) {
	base := bench.Ablation4()
	m, err := base.WithCandidate("/tmp/overlay")
	if err != nil {
		t.Fatal(err)
	}
	last := m.Arms[len(m.Arms)-1]
	if last.Name != "candidate" || !last.Context || !last.Skills || !last.Persona || last.Overlay != "/tmp/overlay" {
		t.Fatalf("candidate arm = %+v", last)
	}
	if len(bench.Ablation4().Arms) != 4 || len(base.Arms) != 4 {
		t.Fatal("WithCandidate mutated its receiver")
	}
	if _, err := m.WithCandidate("/x"); err == nil {
		t.Fatal("second candidate arm accepted")
	}
	if _, err := base.WithCandidate(" "); err == nil {
		t.Fatal("empty overlay accepted")
	}
}

func TestFilterKeepsMatrixOrderAndRefusesBadSelections(t *testing.T) {
	m := bench.Ablation4()
	got, err := m.Filter([]string{"full-baseline", "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.ArmNames(), []string{"bare", "full-baseline"}) {
		t.Fatalf("arms = %v", got.ArmNames())
	}
	for name, sel := range map[string][]string{
		"unknown":   {"bare", "ghost"},
		"duplicate": {"bare", "bare"},
		"too few":   {"bare"},
	} {
		if _, err := m.Filter(sel); err == nil {
			t.Errorf("%s selection accepted", name)
		}
	}
}

func TestResolveMatrixBuiltInDeclaredAndFile(t *testing.T) {
	root := newDataset(t, nil)
	write(t, root, "bench.toml", manifest+`default_matrix = "lean"
[[matrices]]
name = "lean"
[[matrices.arms]]
name = "off"
[[matrices.arms]]
name = "on"
context = true
skills = true
`)
	d, err := bench.Load(root)
	if err != nil {
		t.Fatal(err)
	}

	def, err := bench.ResolveMatrix(d, "")
	if err != nil || def.Name != "lean" || !reflect.DeepEqual(def.ArmNames(), []string{"off", "on"}) || !def.Arms[1].Skills {
		t.Fatalf("default = %+v err=%v", def, err)
	}
	if m, err := bench.ResolveMatrix(d, "ablation-4"); err != nil || len(m.Arms) != 4 {
		t.Fatalf("built-in = %+v err=%v", m, err)
	}

	file := filepath.Join(t.TempDir(), "m.toml")
	write(t, filepath.Dir(file), "m.toml", `name = "mine"
[[arms]]
name = "a"
[[arms]]
name = "b"
persona = true
overlay = "ov"
`)
	m, err := bench.ResolveMatrix(d, file)
	if err != nil || m.Name != "mine" || m.Arms[1].Overlay != "ov" || !m.Arms[1].Persona {
		t.Fatalf("file matrix = %+v err=%v", m, err)
	}

	if _, err := bench.ResolveMatrix(d, "ghost"); !errors.Is(err, bench.ErrInvalid) {
		t.Fatalf("unknown matrix err = %v", err)
	}
}

func TestLoadMatrixFileRefusesBadMatrices(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"one arm":   "name = \"m\"\n[[arms]]\nname = \"a\"\n",
		"dup arms":  "name = \"m\"\n[[arms]]\nname = \"a\"\n[[arms]]\nname = \"a\"\n",
		"bad name":  "name = \"m\"\n[[arms]]\nname = \"A b\"\n[[arms]]\nname = \"c\"\n",
		"unknown":   "name = \"m\"\nfoo = 1\n[[arms]]\nname = \"a\"\n[[arms]]\nname = \"b\"\n",
		"no name":   "[[arms]]\nname = \"a\"\n[[arms]]\nname = \"b\"\n",
		"malformed": "name = ",
	}
	for name, body := range cases {
		write(t, dir, strings.ReplaceAll(name, " ", "_")+".toml", body)
		_, err := bench.LoadMatrixFile(filepath.Join(dir, strings.ReplaceAll(name, " ", "_")+".toml"))
		if !errors.Is(err, bench.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}
