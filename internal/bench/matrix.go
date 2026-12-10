package bench

import (
	"fmt"
	"slices"
	"strings"
)

const (
	// MatrixAblation4 is the built-in four-arm ablation preset.
	MatrixAblation4 = "ablation-4"

	// Built-in arm names.
	ArmBare         = "bare"
	ArmContextOnly  = "context-only"
	ArmSkillsOnly   = "skills-only"
	ArmFullBaseline = "full-baseline"
	// ArmCandidate is the optional arm that applies a candidate overlay.
	ArmCandidate = "candidate"
)

// Arm is one column of an ablation matrix: which agentic surfaces the
// harness can see in that arm's trials.
type Arm struct {
	Name string `toml:"name"`
	// Context mounts workspace context files (AGENTS.md, CLAUDE.md,
	// GEMINI.md, .agents/docs/) and allows context discovery; false strips
	// them.
	Context bool `toml:"context"`
	// Skills mounts the repository's skills; false strips them.
	Skills bool `toml:"skills"`
	// Persona mounts the task's [persona] prompt, when the task has one.
	Persona bool `toml:"persona"`
	// Overlay is a directory of candidate files applied over the mounted
	// surfaces. It is opaque here; the executor resolves it.
	Overlay string `toml:"overlay"`
}

// Matrix is a named, ordered set of arms.
type Matrix struct {
	Name string `toml:"name"`
	Arms []Arm  `toml:"arms"`
}

// Ablation4 returns the built-in preset: bare, context-only, skills-only and
// full-baseline.
func Ablation4() Matrix {
	return Matrix{Name: MatrixAblation4, Arms: []Arm{
		{Name: ArmBare},
		{Name: ArmContextOnly, Context: true},
		{Name: ArmSkillsOnly, Skills: true},
		{Name: ArmFullBaseline, Context: true, Skills: true, Persona: true},
	}}
}

// Validate refuses a matrix with a bad name, fewer than two arms, or a bad or
// duplicate arm name.
func (m Matrix) Validate() error {
	if !idRE.MatchString(m.Name) {
		return fmt.Errorf("matrix name %q must match %s", m.Name, idRE)
	}
	if len(m.Arms) < 2 {
		return fmt.Errorf("matrix %q needs at least 2 arms, has %d", m.Name, len(m.Arms))
	}
	seen := map[string]bool{}
	for _, a := range m.Arms {
		if !idRE.MatchString(a.Name) {
			return fmt.Errorf("matrix %q: arm name %q must match %s", m.Name, a.Name, idRE)
		}
		if seen[a.Name] {
			return fmt.Errorf("matrix %q: arm %q is declared twice", m.Name, a.Name)
		}
		seen[a.Name] = true
	}
	return nil
}

// ArmNames lists the arm names in matrix order.
func (m Matrix) ArmNames() []string {
	names := make([]string, len(m.Arms))
	for i, a := range m.Arms {
		names[i] = a.Name
	}
	return names
}

// WithCandidate returns a copy of m with a trailing "candidate" arm that
// mounts every surface and applies overlay over them.
func (m Matrix) WithCandidate(overlay string) (Matrix, error) {
	if strings.TrimSpace(overlay) == "" {
		return Matrix{}, fmt.Errorf("candidate overlay directory is required")
	}
	if slices.Contains(m.ArmNames(), ArmCandidate) {
		return Matrix{}, fmt.Errorf("matrix %q already has a %q arm", m.Name, ArmCandidate)
	}
	out := Matrix{Name: m.Name, Arms: append(slices.Clone(m.Arms), Arm{
		Name: ArmCandidate, Context: true, Skills: true, Persona: true, Overlay: overlay,
	})}
	return out, nil
}

// Filter returns a copy of m restricted to the named arms, in matrix order
// (the --arms flag). Unknown or repeated names, and a result of fewer than two
// arms, are refused.
func (m Matrix) Filter(names []string) (Matrix, error) {
	want := map[string]bool{}
	for _, n := range names {
		if want[n] {
			return Matrix{}, fmt.Errorf("arm %q is listed twice", n)
		}
		want[n] = true
	}
	out := Matrix{Name: m.Name}
	for _, a := range m.Arms {
		if want[a.Name] {
			out.Arms = append(out.Arms, a)
			delete(want, a.Name)
		}
	}
	if len(want) > 0 {
		unknown := make([]string, 0, len(want))
		for n := range want {
			unknown = append(unknown, n)
		}
		slices.Sort(unknown)
		return Matrix{}, fmt.Errorf("matrix %q has no arm named %s", m.Name, strings.Join(unknown, ", "))
	}
	if err := out.Validate(); err != nil {
		return Matrix{}, err
	}
	return out, nil
}

// LoadMatrixFile reads a custom matrix from a TOML file: a top-level name and
// one [[arms]] table per arm.
func LoadMatrixFile(path string) (Matrix, error) {
	b, err := readCapped(path)
	if err != nil {
		return Matrix{}, invalidf("matrix %s: %v", path, err)
	}
	var m Matrix
	if err := decodeStrict(b, &m); err != nil {
		return Matrix{}, invalidf("matrix %s: %v", path, err)
	}
	if err := m.Validate(); err != nil {
		return Matrix{}, invalidf("matrix %s: %v", path, err)
	}
	return m, nil
}

// ResolveMatrix resolves a --matrix reference against dataset d: empty means
// the manifest's default_matrix; a reference ending in ".toml" is a matrix
// file; anything else names the built-in preset or a matrix declared in
// bench.toml.
func ResolveMatrix(d *Dataset, ref string) (Matrix, error) {
	if ref == "" {
		ref = d.Manifest.DefaultMatrix
	}
	if strings.HasSuffix(ref, ".toml") {
		return LoadMatrixFile(ref)
	}
	if ref == MatrixAblation4 {
		return Ablation4(), nil
	}
	for _, m := range d.Manifest.Matrices {
		if m.Name == ref {
			if err := m.Validate(); err != nil {
				return Matrix{}, invalidf("%v", err)
			}
			return m, nil
		}
	}
	return Matrix{}, invalidf("unknown matrix %q (built in: %s)", ref, MatrixAblation4)
}
