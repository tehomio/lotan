// The offline `spec` command family: `spec check` runs the bidirectional
// spec-to-test traceability check of internal/spectrace; `spec standards`,
// `spec lint`, `spec audit`, and `spec export-checker` expose the OpenSpec
// standards manifest, structural linter, auditor, and standalone Python
// checker exporter.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/specaudit"
	"github.com/tehomio/lotan/internal/speclint"
	"github.com/tehomio/lotan/internal/specstd"
	"github.com/tehomio/lotan/internal/spectrace"
	"golang.org/x/sys/unix"
)

const (
	specSubcommand = "spec"

	specCheckAction         = "check"
	specStandardsAction     = "standards"
	specLintAction          = "lint"
	specAuditAction         = "audit"
	specExportCheckerAction = "export-checker"

	// specDefaultDiffBase is the diff base when [worktree] base_ref is empty.
	specDefaultDiffBase = "origin/main"

	specStandardsSchema     = "lotan.spec.standards/v1"
	specExportCheckerSchema = "lotan.spec.export-checker/v1"

	specCheckerPayloadPath = ".lotan/scripts/spec_check.py"
	specCheckerDefaultOut  = "scripts/spec_check.py"
	specCheckerConfigPath  = "openspec/spec-check.toml"
)

// runSpecSubcommand dispatches `spec <action>`. Every action is offline and
// installs no telemetry (see run). Exit 0: clean, warnings only, or skipped;
// 1: error findings or checker drift; 2: usage, configuration, overlay,
// refusal, or operational/git failure.
func runSpecSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: spec: an action is required\n", config.Program)
		specUsage(stderr)
		return exitUsage
	}
	action, rest := argv[0], argv[1:]
	switch action {
	case "-h", "--help":
		specUsage(stdout)
		return exitOK
	case specCheckAction:
		return runSpecCheck(rest, opts, stdout, stderr)
	case specStandardsAction:
		return runSpecStandards(rest, opts, stdout, stderr)
	case specLintAction:
		return runSpecLint(rest, opts, stdout, stderr)
	case specAuditAction:
		return runSpecAudit(rest, opts, stdout, stderr)
	case specExportCheckerAction:
		return runSpecExportChecker(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: spec: unknown action %q\n", config.Program, action)
	specUsage(stderr)
	return exitUsage
}

// specTarget parses a `spec <action> <path>` command line and returns the
// target path. A false third result means the returned exit code is final.
func specTarget(f *skillFlags, argv []string, stdout, stderr io.Writer) (string, int, bool) {
	if code, ok := parseSubcommand(f.fs, argv, specUsage, stdout, stderr); !ok {
		return "", code, false
	}
	if f.fs.NArg() == 0 {
		scrubbedPrintf(stderr, "%s: the following arguments are required: path\n", config.Program)
		specUsage(stderr)
		return "", exitUsage, false
	}
	if code, ok := refuseExtras(f.fs, 1, specUsage, stderr); !ok {
		return "", code, false
	}
	return f.fs.Arg(0), exitOK, true
}

func runSpecCheck(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(specCheckAction)
	diffBase := f.fs.String("diff-base", "", "git ref the diff-scoped checks compare HEAD against (default: [worktree] base_ref in diff mode)")
	all := f.fs.Bool("all", false, "require every requirement to be covered, whatever coverage_mode says")
	requireEvery := f.fs.Bool("require-every-spec", false, "require every spec file to have a linked test or be fully waived")
	specGlob := f.fs.String("spec-glob", "", "repo-relative glob selecting canonical spec files (overrides [spec_tests].spec_glob)")
	testGlobs := f.fs.StringArray("test-glob", nil, "repo-relative glob selecting test files (repeatable; overrides [spec_tests].test_globs)")
	waiverFile := f.fs.String("waiver-file", "", "repo-relative TOML waiver file (overrides [spec_tests].waiver_file)")
	if code, ok := parseNoPositional(f.fs, argv, specUsage, stdout, stderr); !ok {
		return code
	}
	if f.fs.Changed("diff-base") && (strings.TrimSpace(*diffBase) == "" || strings.HasPrefix(*diffBase, "-")) {
		scrubbedPrintf(stderr, "%s: spec check: --diff-base must name a git ref, not %q\n", config.Program, *diffBase)
		return exitUsage
	}
	if f.fs.Changed("spec-glob") && strings.TrimSpace(*specGlob) == "" {
		scrubbedPrintf(stderr, "%s: spec check: --spec-glob must not be empty\n", config.Program)
		return exitUsage
	}
	if f.fs.Changed("test-glob") {
		for _, g := range *testGlobs {
			if strings.TrimSpace(g) == "" {
				scrubbedPrintf(stderr, "%s: spec check: --test-glob must not be empty\n", config.Program)
				return exitUsage
			}
		}
	}
	if f.fs.Changed("waiver-file") && strings.TrimSpace(*waiverFile) == "" {
		scrubbedPrintf(stderr, "%s: spec check: --waiver-file must not be empty\n", config.Program)
		return exitUsage
	}
	cfg, err := resolveConfig(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	lifecycleOpts, err := config.LifecycleOptions(cfg.RepoRoot)
	if err != nil {
		return admissionError(stderr, err)
	}
	policy, err := lifecycleconfig.ResolveSpecTestsLayered(lifecycleOpts)
	if err != nil {
		return admissionError(stderr, err)
	}

	hasOverride := f.fs.Changed("spec-glob") || f.fs.Changed("test-glob") || f.fs.Changed("waiver-file")
	report := spectrace.SkippedReport()
	if policy.Enabled.Value || *all || *requireEvery || hasOverride {
		o := spectrace.Options{
			FS:               os.DirFS(cfg.RepoRoot),
			Git:              spectrace.RepoGit(cfg.RepoRoot),
			SpecGlob:         policy.SpecGlob.Value,
			TestGlobs:        policy.TestGlobs.Value,
			DiffBase:         *diffBase,
			CoverageMode:     policy.CoverageMode.Value,
			RequireEverySpec: policy.RequireEverySpec.Value || *requireEvery,
		}
		if policy.WaiverFile.Value != nil {
			o.WaiverFile = *policy.WaiverFile.Value
		}
		if f.fs.Changed("spec-glob") {
			o.SpecGlob = *specGlob
		}
		if f.fs.Changed("test-glob") {
			o.TestGlobs = append([]string(nil), *testGlobs...)
		}
		if f.fs.Changed("waiver-file") {
			o.WaiverFile = *waiverFile
		}
		if *all {
			o.CoverageMode = spectrace.CoverageAll
		}
		if o.DiffBase == "" && o.CoverageMode == spectrace.CoverageDiff {
			o.DiffBase = cfg.Worktree.BaseRef
			if o.DiffBase == "" {
				o.DiffBase = specDefaultDiffBase
			}
		}
		var checkErr error
		report, checkErr = spectrace.Check(o)
		if checkErr != nil {
			scrubbedPrintf(stderr, "%s: spec check: %v\n", config.Program, checkErr)
		}
	}

	if f.json(opts) {
		out, err := encodeJSONDocument(report)
		if err != nil {
			return admissionError(stderr, err)
		}
		scrubbedPrintf(stdout, "%s\n", out)
	} else if report.ExitCode != spectrace.ExitError {
		scrubbedPrintf(stdout, "%s", specCheckText(report))
	}
	return report.ExitCode
}

func runSpecStandards(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(specStandardsAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	if code, ok := parseNoPositional(f.fs, argv, specUsage, stdout, stderr); !ok {
		return code
	}
	baseDir, err := specBaseDir(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	std, err := specstd.Resolve(baseDir, *standards)
	if err != nil {
		return admissionError(stderr, err)
	}
	if f.json(opts) {
		doc, err := encodeJSONDocument(struct {
			Schema string `json:"schema"`
			*specstd.Standards
		}{specStandardsSchema, std})
		if err != nil {
			return admissionError(stderr, err)
		}
		scrubbedPrintf(stdout, "%s\n", doc)
		return exitOK
	}
	scrubbedPrintf(stdout, "%s", specStandardsText(std))
	return exitOK
}

func runSpecLint(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(specLintAction)
	specGlob := f.fs.String("spec-glob", "", "repo-relative glob selecting canonical spec files in repository mode")
	target, code, ok := specTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	if f.fs.Changed("spec-glob") && strings.TrimSpace(*specGlob) == "" {
		scrubbedPrintf(stderr, "%s: spec lint: --spec-glob must not be empty\n", config.Program)
		return exitUsage
	}
	report, err := speclint.Lint(target, speclint.Options{SpecGlob: *specGlob})
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, report.HasErrors(), stdout, stderr)
}

func runSpecAudit(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(specAuditAction)
	standards := f.fs.String("standards", "", "standards overlay file (default: the repository overlay, if any)")
	specGlob := f.fs.String("spec-glob", "", "repo-relative glob selecting canonical spec files in repository mode")
	waiverFile := f.fs.String("waiver-file", "", "TOML waiver file to audit (default: auto-discovered from repository config)")
	rubric := f.fs.Bool("rubric", false, "include the active rubric criteria and their citations")
	target, code, ok := specTarget(f, argv, stdout, stderr)
	if !ok {
		return code
	}
	if f.fs.Changed("spec-glob") && strings.TrimSpace(*specGlob) == "" {
		scrubbedPrintf(stderr, "%s: spec audit: --spec-glob must not be empty\n", config.Program)
		return exitUsage
	}
	var waiverPath string
	if f.fs.Changed("waiver-file") {
		if strings.TrimSpace(*waiverFile) == "" {
			scrubbedPrintf(stderr, "%s: spec audit: --waiver-file must not be empty\n", config.Program)
			return exitUsage
		}
		absWaiver, err := filepath.Abs(*waiverFile)
		if err != nil {
			return admissionError(stderr, err)
		}
		waiverPath = absWaiver
	}
	report, err := specaudit.Audit(target, specaudit.Options{
		StandardsPath: *standards,
		SpecGlob:      *specGlob,
		WaiverFile:    waiverPath,
		IncludeRubric: *rubric,
	})
	if err != nil {
		return admissionError(stderr, err)
	}
	return finish(f.json(opts), report.Text(), report.JSON, report.HasErrors(), stdout, stderr)
}

type specExportCheckerReport struct {
	Schema     string `json:"schema"`
	Mode       string `json:"mode"`
	Out        string `json:"out"`
	Status     string `json:"status"`
	Version    string `json:"version,omitempty"`
	SHA256     string `json:"sha256"`
	DiskSHA256 string `json:"disk_sha256,omitempty"`
	ConfigPath string `json:"config_path,omitempty"`
	CISnippet  string `json:"ci_snippet,omitempty"`
	ExitCode   int    `json:"exit_code"`
}

func runSpecExportChecker(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(specExportCheckerAction)
	outFlag := f.fs.String("out", specCheckerDefaultOut, "repository-relative output path for the standalone Python checker")
	force := f.fs.Bool("force", false, "overwrite existing output and config files")
	check := f.fs.Bool("check", false, "compare --out against the embedded script (exit 0 match, 1 missing/drifted)")
	initConfig := f.fs.Bool("init-config", false, "also write openspec/spec-check.toml and print a GitHub Actions CI snippet")
	if code, ok := parseNoPositional(f.fs, argv, specUsage, stdout, stderr); !ok {
		return code
	}
	if *check && *initConfig {
		scrubbedPrintf(stderr, "%s: spec export-checker: --check and --init-config cannot be used together\n", config.Program)
		return exitUsage
	}
	baseDir, err := specBaseDir(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	relOut, absOut, err := resolveConfinedRelPath(baseDir, *outFlag)
	if err != nil {
		scrubbedPrintf(stderr, "%s: spec export-checker: %v\n", config.Program, err)
		return exitUsage
	}

	scriptBytes, ok, err := payload.Entry(specCheckerPayloadPath)
	if err != nil {
		return admissionError(stderr, err)
	}
	if !ok {
		return admissionError(stderr, fmt.Errorf("embedded payload is missing %s", specCheckerPayloadPath))
	}
	embeddedSHA := sha256Hex(scriptBytes)
	version := extractSpecCheckerVersion(scriptBytes)

	if *check {
		rep := specExportCheckerReport{
			Schema:  specExportCheckerSchema,
			Mode:    "check",
			Out:     relOut,
			Version: version,
			SHA256:  embeddedSHA,
		}
		diskBytes, readErr := os.ReadFile(absOut)
		switch {
		case errors.Is(readErr, os.ErrNotExist):
			rep.Status = "missing"
			rep.ExitCode = 1
		case readErr != nil:
			return admissionError(stderr, fmt.Errorf("spec export-checker: read %s: %w", relOut, readErr))
		case bytes.Equal(diskBytes, scriptBytes):
			rep.Status = "ok"
			rep.DiskSHA256 = embeddedSHA
			rep.ExitCode = exitOK
		default:
			rep.Status = "drifted"
			rep.DiskSHA256 = sha256Hex(diskBytes)
			rep.ExitCode = 1
		}
		return emitSpecExportCheckerReport(rep, f.json(opts), stdout, stderr)
	}

	if err := checkOverwriteTarget(absOut, relOut, *force); err != nil {
		scrubbedPrintf(stderr, "%s: spec export-checker: %v\n", config.Program, err)
		return exitUsage
	}
	var absConfig string
	if *initConfig {
		var cfgRel string
		cfgRel, absConfig, err = resolveConfinedRelPath(baseDir, specCheckerConfigPath)
		if err != nil {
			scrubbedPrintf(stderr, "%s: spec export-checker: %v\n", config.Program, err)
			return exitUsage
		}
		if err := checkOverwriteTarget(absConfig, cfgRel, *force); err != nil {
			scrubbedPrintf(stderr, "%s: spec export-checker: %v\n", config.Program, err)
			return exitUsage
		}
	}

	if err := os.MkdirAll(filepath.Dir(absOut), 0o755); err != nil {
		return admissionError(stderr, fmt.Errorf("spec export-checker: create directory for %s: %w", relOut, err))
	}
	if err := writeFileNoFollow(absOut, scriptBytes, 0o755); err != nil {
		return admissionError(stderr, fmt.Errorf("spec export-checker: write %s: %w", relOut, err))
	}

	rep := specExportCheckerReport{
		Schema:   specExportCheckerSchema,
		Mode:     "export",
		Out:      relOut,
		Status:   "written",
		Version:  version,
		SHA256:   embeddedSHA,
		ExitCode: exitOK,
	}
	if *initConfig {
		if err := os.MkdirAll(filepath.Dir(absConfig), 0o755); err != nil {
			return admissionError(stderr, fmt.Errorf("spec export-checker: create directory for %s: %w", specCheckerConfigPath, err))
		}
		if err := writeFileNoFollow(absConfig, []byte(defaultSpecCheckConfigTOML()), 0o644); err != nil {
			return admissionError(stderr, fmt.Errorf("spec export-checker: write %s: %w", specCheckerConfigPath, err))
		}
		rep.ConfigPath = specCheckerConfigPath
		rep.CISnippet = specCheckerCISnippet(relOut)
	}
	return emitSpecExportCheckerReport(rep, f.json(opts), stdout, stderr)
}

func emitSpecExportCheckerReport(rep specExportCheckerReport, asJSON bool, stdout, stderr io.Writer) int {
	if asJSON {
		doc, err := encodeJSONDocument(rep)
		if err != nil {
			return admissionError(stderr, err)
		}
		scrubbedPrintf(stdout, "%s\n", doc)
		return rep.ExitCode
	}
	scrubbedPrintf(stdout, "%s", specExportCheckerText(rep))
	return rep.ExitCode
}

func specExportCheckerText(rep specExportCheckerReport) string {
	var b strings.Builder
	ver := rep.Version
	if ver == "" {
		ver = "unknown"
	}
	switch rep.Mode {
	case "check":
		switch rep.Status {
		case "ok":
			fmt.Fprintf(&b, "spec export-checker: %s is up to date (version %s, sha256 %s)\n", rep.Out, ver, rep.SHA256[:12])
		case "missing":
			fmt.Fprintf(&b, "spec export-checker: %s is missing (expected version %s, sha256 %s)\n", rep.Out, ver, rep.SHA256[:12])
		default:
			fmt.Fprintf(&b, "spec export-checker: %s has drifted (disk %s != bundled %s, version %s)\n", rep.Out, rep.DiskSHA256[:12], rep.SHA256[:12], ver)
		}
	default:
		fmt.Fprintf(&b, "wrote %s (version %s, sha256 %s)\n", rep.Out, ver, rep.SHA256[:12])
		if rep.ConfigPath != "" {
			fmt.Fprintf(&b, "wrote %s\n", rep.ConfigPath)
		}
		if rep.CISnippet != "" {
			b.WriteString("\nGitHub Actions CI snippet (copy into your workflow; .github/ was not modified):\n\n")
			b.WriteString(rep.CISnippet)
		}
	}
	return b.String()
}

func specBaseDir(opts options) (string, error) {
	if strings.TrimSpace(opts.repo) != "" {
		return filepath.Abs(opts.repo)
	}
	return os.Getwd()
}

// resolveConfinedRelPath validates that raw is a clean relative path staying
// inside baseDir (refusing absolute paths, ".." traversal, symlink leaves, and
// ancestor symlinks that are broken or escape baseDir).
func resolveConfinedRelPath(baseDir, raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("output path must not be empty")
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", "", fmt.Errorf("output path %q must be relative to the repository root", raw)
	}
	slash := filepath.ToSlash(trimmed)
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return "", "", fmt.Errorf("output path %q escapes the repository root", raw)
		}
	}
	cleaned := path.Clean(slash)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", "", fmt.Errorf("output path %q escapes the repository root", raw)
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", "", err
	}
	realBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		realBase = absBase
	}
	absTarget := filepath.Join(absBase, filepath.FromSlash(cleaned))
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("output path %q escapes the repository root", raw)
	}
	// Refuse any symlink leaf (including dangling symlinks, which EvalSymlinks
	// would otherwise skip as ErrNotExist).
	if info, lstatErr := os.Lstat(absTarget); lstatErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("output path %q must not be a symlink", raw)
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return "", "", lstatErr
	}
	// Walk existing ancestor directories to ensure no symlink is broken or
	// escapes realBase.
	cur := filepath.Dir(absTarget)
	for {
		_, lstatErr := os.Lstat(cur)
		if errors.Is(lstatErr, os.ErrNotExist) {
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
			continue
		}
		if lstatErr != nil {
			return "", "", lstatErr
		}
		resolved, evalErr := filepath.EvalSymlinks(cur)
		if evalErr != nil {
			return "", "", fmt.Errorf("output path %q traverses a broken or unsafe symlink", raw)
		}
		r, relErr := filepath.Rel(realBase, resolved)
		if relErr != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return "", "", fmt.Errorf("output path %q traverses a symlink outside the repository root", raw)
		}
		break
	}
	return cleaned, absTarget, nil
}

func checkOverwriteTarget(absPath, relPath string, force bool) error {
	info, err := os.Lstat(absPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", relPath)
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a directory", relPath)
	}
	if !force {
		return fmt.Errorf("%s already exists (pass --force to overwrite)", relPath)
	}
	return nil
}

func writeFileNoFollow(filePath string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(filePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm) //nolint:gosec // path validated by resolveConfinedRelPath
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func extractSpecCheckerVersion(data []byte) string {
	const prefix = "# spec-checker-version:"
	sc := bufio.NewScanner(bytes.NewReader(data))
	for i := 0; i < 16 && sc.Scan(); i++ {
		line := strings.TrimSpace(sc.Text())
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

func defaultSpecCheckConfigTOML() string {
	return `# Standalone OpenSpec traceability and structural lint configuration
# for scripts/spec_check.py (Python 3.11+ stdlib only).

spec_glob = "openspec/specs/**/spec.md"
test_globs = [
  "tests/**/*_test.*",
  "tests/**/test_*.*",
]
coverage_mode = "diff"
require_every_spec = false
lint = true
waiver_categories = [
  "external-repo:",
  "ci-workflow:",
  "infra-or-deploy:",
  "non-runtime-doc:",
  "meta-or-migration:",
]
`
}

func specCheckerCISnippet(scriptRel string) string {
	return fmt.Sprintf(`- name: Check OpenSpec traceability and structure
  run: |
    if [ "$GITHUB_EVENT_NAME" = "pull_request" ]; then
      python3 %[1]s --diff-base "origin/${GITHUB_BASE_REF}"
    else
      python3 %[1]s
    fi
`, scriptRel)
}

func specCheckText(r spectrace.Report) string {
	if r.Skipped {
		return "spec check: skipped ([spec_tests] is disabled; pass --all, --require-every-spec, or an override flag to run it)\n"
	}
	var b strings.Builder
	for _, f := range r.Findings {
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		fmt.Fprintf(&b, "%s [%s] %s: %s\n", f.Severity, f.Rule, loc, f.Message)
	}
	base := r.DiffBase
	if base == "" {
		base = "none"
	}
	fmt.Fprintf(&b, "spec check (coverage %s, diff base %s): %d/%d requirements covered (%d waived), %d/%d spec files covered (%d waived), %d findings\n",
		r.CoverageMode, base, r.RequirementsCovered, r.RequirementsTotal, r.RequirementsWaived,
		r.SpecsCovered, r.SpecsTotal, r.SpecsWaived, len(r.Findings))
	return b.String()
}

func specStandardsText(s *specstd.Standards) string {
	var b strings.Builder
	fmt.Fprintf(&b, "standards %s (schema %d)", s.StandardsVersion, s.SchemaVersion)
	if s.Overlay != "" {
		fmt.Fprintf(&b, ", overlay %s", s.Overlay)
	}
	l := s.Limits
	fmt.Fprintf(&b, "\nlimits: path depth %d..%d, spec <= %d lines / %d requirements, requirement <= %d chars, README <= %d bytes, files <= %d bytes\n",
		l.MinPathDepth, l.MaxPathDepth, l.MaxSpecLines, l.MaxRequirementsPerSpec, l.MaxRequirementChars, l.MaxReadmeBytes, l.MaxFileBytes)
	fmt.Fprintf(&b, "waiver categories: %s\n", strings.Join(s.WaiverCategories, ", "))
	b.WriteString("rules:\n")
	for _, r := range s.Rules {
		state := r.Severity
		if r.Suppressed {
			state = "suppressed"
		}
		fmt.Fprintf(&b, "  %-26s %-8s %-10s %s\n", r.ID, r.Mode, state, r.Summary)
	}
	b.WriteString("sources:\n")
	for _, src := range s.Sources {
		fmt.Fprintf(&b, "  %-18s %s, %s (%d) %s\n", src.ID, src.Org, src.Title, src.Year, src.Ref)
	}
	return b.String()
}

func specUsage(w io.Writer) {
	text := fmt.Sprintf(`usage: %[1]s spec check [--diff-base REF] [--all] [--require-every-spec]
                        [--spec-glob GLOB] [--test-glob GLOB]... [--waiver-file PATH] [--json]
       %[1]s spec standards [--standards FILE] [--json]
       %[1]s spec lint <path> [--spec-glob GLOB] [--json]
       %[1]s spec audit <path> [--standards FILE] [--spec-glob GLOB] [--waiver-file PATH] [--rubric] [--json]
       %[1]s spec export-checker [--out PATH] [--force] [--check] [--init-config] [--json]

Check bidirectional spec-to-test traceability, inspect active OpenSpec
standards, lint or audit canonical specifications, and export or drift-check
the standalone zero-dependency Python checker (default --out %[3]s).
--diff-base defaults to [worktree] base_ref in diff mode, else %[2]s.
--json is accepted before the subcommand and after the action.
Exit 0: clean, warnings only, or skipped; 1: error findings or checker drift;
2: usage, invalid overlay, configuration, refusal, or operational/git error.
`, config.Program, specDefaultDiffBase, specCheckerDefaultOut)
	_, _ = io.WriteString(w, text)
}
