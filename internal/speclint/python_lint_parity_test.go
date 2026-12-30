package speclint_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/speclint"
)

type pythonLintFinding struct {
	Severity string `json:"severity"`
	Rule     string `json:"rule"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Message  string `json:"message"`
}

type pythonLintReport struct {
	Schema       string              `json:"schema"`
	LintFindings []pythonLintFinding `json:"lint_findings"`
	ExitCode     int                 `json:"exit_code"`
}

func requirePython311(t *testing.T) string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found on PATH")
	}
	out, err := exec.Command(py, "-c", "import sys; print(f'{sys.version_info.major}.{sys.version_info.minor}')").Output()
	if err != nil {
		t.Skipf("python3 version check failed: %v", err)
	}
	parts := strings.Split(strings.TrimSpace(string(out)), ".")
	if len(parts) < 2 {
		t.Skipf("unexpected python3 version output: %q", string(out))
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || major < 3 || (major == 3 && minor < 11) {
		t.Skipf("python3 >= 3.11 required, found %s", strings.TrimSpace(string(out)))
	}
	return py
}

func specCheckScriptPath(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	script := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".lotan", "scripts", "spec_check.py"))
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("spec_check.py not found at %s: %v", script, err)
	}
	return script
}

func runPythonLintOnly(t *testing.T, py, script, dir string) (pythonLintReport, int, string) {
	t.Helper()
	cmd := exec.Command(py, script, "--lint-only", "--json")
	cmd.Dir = dir
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name != "GIT_DIR" && name != "GIT_WORK_TREE" && name != "GIT_INDEX_FILE" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			t.Fatalf("exec python3 spec_check.py --lint-only: %v", err)
		}
	}
	var rep pythonLintReport
	if stdout.Len() > 0 && exitCode != 2 {
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal python JSON (exit=%d, stderr=%q): %v\nstdout:\n%s", exitCode, stderr.String(), err, stdout.String())
		}
	}
	return rep, exitCode, stderr.String()
}

func writeFixtureFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
}

func sortedErrorRuleSetGo(findings []speclint.Finding) []string {
	var rules []string
	for _, f := range findings {
		if f.Severity == speclint.SeverityError {
			rules = append(rules, f.Rule)
		}
	}
	slices.Sort(rules)
	return slices.Compact(rules)
}

func sortedErrorRuleSetPy(findings []pythonLintFinding) []string {
	var rules []string
	for _, f := range findings {
		if f.Severity == "error" {
			rules = append(rules, f.Rule)
		}
	}
	slices.Sort(rules)
	return slices.Compact(rules)
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Zero-dependency Python standalone checker parity
// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestGoPythonStructuralLintParity(t *testing.T) {
	py := requirePython311(t)
	script := specCheckScriptPath(t)

	// Assemble synthetic secret token at runtime so static secret scanners do
	// not flag this test file.
	fakeGitHubToken := "ghp_" + strings.Repeat("A", 36)

	cases := []struct {
		name      string
		files     map[string]string
		wantExit  int
		wantRules []string
		wantLines []int
	}{
		{
			name: "clean nested spec",
			files: map[string]string{
				"docs/ref.md": "# Reference\n",
				"openspec/specs/domain/sub/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"Defines the capability contract. See [reference](../../../../../docs/ref.md).\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Deterministic output\n\n" +
					"The service SHALL emit deterministic JSON.\n\n" +
					"#### Scenario: Repeated calls\n\n" +
					"- **WHEN** two identical requests run\n" +
					"- **THEN** both responses match byte for byte\n",
			},
			wantExit:  0,
			wantRules: nil,
		},
		{
			name: "missing purpose section",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Token rotation\n\n" +
					"Tokens SHALL rotate on schedule.\n\n" +
					"#### Scenario: Scheduled rotation\n\n" +
					"- **WHEN** the rotation interval elapses\n" +
					"- **THEN** a fresh token is issued\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleSectionsRequired},
		},
		{
			name: "duplicate requirement title",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"Auth rules.\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Token rotation\n\n" +
					"Tokens SHALL rotate.\n\n" +
					"#### Scenario: First\n\n" +
					"- **WHEN** rotated\n" +
					"- **THEN** valid\n\n" +
					"### Requirement: Token   rotation\n\n" +
					"Duplicate normalized title.\n\n" +
					"#### Scenario: Second\n\n" +
					"- **WHEN** duplicated\n" +
					"- **THEN** flagged\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleRequirementTitleUnique},
		},
		{
			name: "missing scenario",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"Auth rules.\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Session timeout\n\n" +
					"Sessions SHALL expire after inactivity.\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleScenarioRequired},
		},
		{
			name: "non-kebab path",
			files: map[string]string{
				"openspec/specs/Domain_One/CapName/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"Contract.\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Valid behavior\n\n" +
					"The service SHALL respond.\n\n" +
					"#### Scenario: Ping\n\n" +
					"- **WHEN** pinged\n" +
					"- **THEN** it replies\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RulePathKebabCase},
		},
		{
			name: "path leak",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"Reads config from /home/alice/project/config.toml.\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Config load\n\n" +
					"The service SHALL load config.\n\n" +
					"#### Scenario: Default\n\n" +
					"- **WHEN** started\n" +
					"- **THEN** config is loaded\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RulePathLeak},
		},
		{
			name: "secret leak",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"Never embed token " + fakeGitHubToken + " in specs.\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Auth header\n\n" +
					"Requests SHALL pass bearer tokens via environment.\n\n" +
					"#### Scenario: Missing token\n\n" +
					"- **WHEN** the token is unset\n" +
					"- **THEN** startup fails\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleSecretLeak},
		},
		{
			name: "broken relative link",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"See [missing doc](../../../docs/does-not-exist.md).\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Link integrity\n\n" +
					"Specs SHALL keep relative links valid.\n\n" +
					"#### Scenario: Check links\n\n" +
					"- **WHEN** lint runs\n" +
					"- **THEN** broken links fail\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleLinksValid},
		},
		{
			name: "requirement directly after purpose without requirements heading",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"### Requirement: Uncovered under purpose\n\n" +
					"The service SHALL validate requests.\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleScenarioRequired, speclint.RuleSectionsRequired},
		},
		{
			name: "nested vendor capability is linted",
			files: map[string]string{
				"openspec/specs/billing/vendor/spec.md": "# Vendor Specification\n\n" +
					"## Purpose\n\n" +
					"Billing vendor contract.\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Vendor payout\n\n" +
					"Payouts SHALL settle daily.\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleScenarioRequired},
		},
		{
			name: "commonmark links valid with parens angle brackets escapes and refs",
			files: map[string]string{
				"docs/foo(1).md": "# Foo\n",
				"docs/ref.md":    "# Ref\n",
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"See [paren](../../../../docs/foo(1).md), [angle](<../../../../docs/foo(1).md>), " +
					"[escaped \\[bracket\\]](../../../../docs/ref.md), [full][ref-doc], [ref-doc][], [shortcut], " +
					"and inline code `[ignored](../../../../docs/missing.md)`.\n\n" +
					"[ref-doc]: ../../../../docs/foo(1).md \"Title (1)\"\n" +
					"[shortcut]: <../../../../docs/ref.md>\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Link parsing\n\n" +
					"The linter SHALL accept valid CommonMark links.\n\n" +
					"#### Scenario: Valid links\n\n" +
					"- **WHEN** lint runs\n" +
					"- **THEN** it exits clean\n",
			},
			wantExit:  0,
			wantRules: nil,
		},
		{
			name: "commonmark broken reference and parenthesized links",
			files: map[string]string{
				"docs/foo.md": "# Foo\n",
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"See [paren](../../../../docs/missing(1).md)\n" +
					"and [broken-ref][ref-miss]\n" +
					"and [short-miss].\n\n" +
					"[ref-miss]: ../../../../docs/no(2).md\n" +
					"[short-miss]: <../../../../docs/no(3).md>\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Link errors\n\n" +
					"The linter SHALL flag broken CommonMark links.\n\n" +
					"#### Scenario: Broken links\n\n" +
					"- **WHEN** lint runs\n" +
					"- **THEN** it reports links-valid\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleLinksValid},
			wantLines: []int{5, 6, 7},
		},
		{
			name: "commonmark nested and tilde fences",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"Inline ```code``` on a line does not open a fence.\n\n" +
					"````markdown\n" +
					"```go\n" +
					"### Requirement: Fake inside four-backtick fence\n" +
					"[broken](../../../docs/missing.md)\n" +
					"```\n" +
					"````\n\n" +
					"~~~text\n" +
					"```\n" +
					"### Requirement: Fake inside tilde fence\n" +
					"[broken2](../../../docs/missing2.md)\n" +
					"~~~\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Real requirement\n\n" +
					"The system SHALL honor CommonMark fences.\n\n" +
					"#### Scenario: Nested fences\n\n" +
					"- **WHEN** lint parses nested fences\n" +
					"- **THEN** inner headings and links are ignored\n",
			},
			wantExit:  0,
			wantRules: nil,
		},
		{
			name: "refdef as paragraph continuation is not a definition",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"See [bar] now.\n" +
					"foo\n" +
					"[bar]: missing.md\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Paragraph continuation\n\n" +
					"The linter SHALL follow CommonMark refdef block rules.\n\n" +
					"#### Scenario: Continuation line\n\n" +
					"- **WHEN** a refdef-shaped line continues a paragraph\n" +
					"- **THEN** it is not treated as a link reference definition\n",
			},
			wantExit:  0,
			wantRules: nil,
		},
		{
			name: "refdef immediately after HTML comment block is a definition",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"See [one]\n" +
					"and [two].\n\n" +
					"<!-- single -->\n" +
					"[one]: missing1.md\n\n" +
					"<!--\n" +
					"multi\n" +
					"-->\n" +
					"[two]: missing2.md\n\n" +
					"## Requirements\n\n" +
					"### Requirement: HTML block terminator\n\n" +
					"The linter SHALL treat refdefs after HTML blocks as definitions.\n\n" +
					"#### Scenario: Comment before refdef\n\n" +
					"- **WHEN** a refdef follows a single-line or multi-line HTML comment\n" +
					"- **THEN** it is parsed as a link reference definition\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleLinksValid},
			wantLines: []int{5, 6},
		},
		{
			name: "four-space indented fence is indented code not a fence opener",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"Defines capability.\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Indented code fence\n\n" +
					"The linter SHALL treat 4-space indented fences as indented code.\n\n" +
					"#### Scenario: Indented fence before broken link\n\n" +
					"- **WHEN** a 4-space indented fence appears before a broken link\n" +
					"- **THEN** the broken link is still reported\n\n" +
					"Example:\n\n" +
					"    ```sh\n" +
					"    echo hi\n\n" +
					"See [the guide](missing-guide.md).\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleLinksValid},
			wantLines: []int{23},
		},
		{
			name: "links inside HTML comment blocks inline comments and indented code are ignored",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"<!-- TODO: old [x](/removed.md) -->\n\n" +
					"    example [y](/example.md)\n\n" +
					"<!--\n" +
					"[multi](/multi.md)\n" +
					"-->\n\n" +
					"Inline <!-- [hidden](/hidden.md) --> note.\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Ignore HTML and indented code\n\n" +
					"The linter SHALL ignore links inside HTML comments and indented code.\n\n" +
					"#### Scenario: Comment and indented code\n\n" +
					"- **WHEN** links appear only in HTML comments or indented code\n" +
					"- **THEN** lint exits clean\n",
			},
			wantExit:  0,
			wantRules: nil,
		},
		{
			name: "list-item fence does not invert fence state",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"Defines capability.\n\n" +
					"## Requirements\n\n" +
					"### Requirement: List item fence\n\n" +
					"The linter SHALL honor fenced code blocks inside list items.\n\n" +
					"#### Scenario: Fence starting on list item line\n\n" +
					"- **WHEN** a list item starts a fenced code block\n" +
					"- **THEN** inner links are ignored and later links are checked\n\n" +
					"- ```sh\n" +
					"  [ignored](missing-inside.md)\n" +
					"  ```\n\n" +
					"See [broken](missing-after.md).\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleLinksValid},
			wantLines: []int{22},
		},
		{
			name: "blockquote fence ignores inner links and closes with blockquote",
			files: map[string]string{
				"openspec/specs/domain/cap/spec.md": "# Cap Specification\n\n" +
					"## Purpose\n\n" +
					"> ```sh\n" +
					"> [ignored](missing-inside.md)\n\n" +
					"See [outside](missing-outside.md).\n\n" +
					"## Requirements\n\n" +
					"### Requirement: Blockquote fence\n\n" +
					"The linter SHALL honor fenced code blocks inside blockquotes.\n\n" +
					"#### Scenario: Unclosed fence inside blockquote\n\n" +
					"- **WHEN** a blockquote containing a fence ends\n" +
					"- **THEN** links inside the fence are ignored and links after are checked\n",
			},
			wantExit:  1,
			wantRules: []string{speclint.RuleLinksValid},
			wantLines: []int{8},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeFixtureFiles(t, root, tc.files)

			goRep, err := speclint.Lint(root, speclint.Options{})
			if err != nil {
				t.Fatalf("Go speclint.Lint error: %v", err)
			}
			goExit := goRep.ExitCode()
			goRules := sortedErrorRuleSetGo(goRep.Findings)

			pyRep, pyExit, pyErr := runPythonLintOnly(t, py, script, root)
			pyRules := sortedErrorRuleSetPy(pyRep.LintFindings)

			if goExit != tc.wantExit {
				t.Errorf("Go exit=%d, want %d (findings=%+v)", goExit, tc.wantExit, goRep.Findings)
			}
			if pyExit != tc.wantExit {
				t.Errorf("Python exit=%d, want %d (stderr=%q, findings=%+v)", pyExit, tc.wantExit, pyErr, pyRep.LintFindings)
			}
			if goExit != pyExit {
				t.Errorf("exit mismatch: Go=%d Python=%d", goExit, pyExit)
			}
			if !slices.Equal(goRules, tc.wantRules) {
				t.Errorf("Go error rules=%v, want %v (findings=%+v)", goRules, tc.wantRules, goRep.Findings)
			}
			if !slices.Equal(pyRules, tc.wantRules) {
				t.Errorf("Python error rules=%v, want %v (findings=%+v)", pyRules, tc.wantRules, pyRep.LintFindings)
			}
			if !slices.Equal(goRules, pyRules) {
				t.Errorf("error rule mismatch: Go=%v Python=%v", goRules, pyRules)
			}
			if tc.wantLines != nil {
				var goLines, pyLines []int
				for _, f := range goRep.Findings {
					if f.Severity == speclint.SeverityError {
						goLines = append(goLines, f.Line)
					}
				}
				for _, f := range pyRep.LintFindings {
					if f.Severity == "error" {
						pyLines = append(pyLines, f.Line)
					}
				}
				slices.Sort(goLines)
				slices.Sort(pyLines)
				if !slices.Equal(goLines, tc.wantLines) || !slices.Equal(pyLines, tc.wantLines) {
					t.Errorf("error lines mismatch: Go=%v Python=%v want=%v", goLines, pyLines, tc.wantLines)
				}
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#Zero-dependency Python standalone checker parity
func TestGoPythonStructuralLintFailClosedWalkParity(t *testing.T) {
	py := requirePython311(t)
	script := specCheckScriptPath(t)

	t.Run("broken symlink matching spec glob fails closed", func(t *testing.T) {
		root := t.TempDir()
		specDir := filepath.Join(root, "openspec", "specs", "domain", "cap")
		if err := os.MkdirAll(specDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(specDir, "does-not-exist.md"), filepath.Join(specDir, "spec.md")); err != nil {
			t.Fatal(err)
		}

		if _, err := speclint.Lint(root, speclint.Options{}); err == nil {
			t.Fatal("Go speclint.Lint succeeded on broken symlink, want error")
		}
		_, pyExit, pyErr := runPythonLintOnly(t, py, script, root)
		if pyExit != 2 {
			t.Fatalf("Python exit=%d (stderr=%q), want 2 on broken symlink", pyExit, pyErr)
		}
	})

	t.Run("unreadable directory fails closed", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 000 permission enforcement requires non-root POSIX")
		}
		root := t.TempDir()
		locked := filepath.Join(root, "openspec", "specs", "domain", "locked")
		if err := os.MkdirAll(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

		if _, err := speclint.Lint(root, speclint.Options{}); err == nil {
			t.Fatal("Go speclint.Lint succeeded on chmod 000 dir, want error")
		}
		_, pyExit, pyErr := runPythonLintOnly(t, py, script, root)
		if pyExit != 2 {
			t.Fatalf("Python exit=%d (stderr=%q), want 2 on chmod 000 dir", pyExit, pyErr)
		}
	})
}
