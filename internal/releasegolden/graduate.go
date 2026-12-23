package releasegolden

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/bench"
)

// GraduateOptions configures GraduateTask.
type GraduateOptions struct {
	// DatasetRoot is the release-regression dataset directory.
	DatasetRoot string
	// TaskID is the task ID to graduate (tasks/<TaskID>.toml).
	TaskID string
	// GraduatedTest is the permanent unit or integration test symbol covering
	// this regression (e.g. "internal/hubsupervisor.TestFoo" or "IT-HUB-12").
	GraduatedTest string
	// RepoRoot, when non-empty, is passed to bench.Validate.
	RepoRoot string
}

// GraduateResult reports the graduated task state.
type GraduateResult struct {
	TaskID        string `json:"task_id"`
	TaskFile      string `json:"task_file"`
	Status        string `json:"status"`
	GraduatedTest string `json:"graduated_test"`
}

// GraduateTask marks an existing regression task as status = "graduated" with
// graduated_test set, preserving comments/formatting in tasks/<TaskID>.toml,
// and immediately runs bench.Validate.
func GraduateTask(opts GraduateOptions) (GraduateResult, error) {
	if strings.TrimSpace(opts.DatasetRoot) == "" {
		return GraduateResult{}, errors.New("dataset root is required")
	}
	if !taskIDRE.MatchString(opts.TaskID) {
		return GraduateResult{}, fmt.Errorf("task_id %q must match %s", opts.TaskID, taskIDRE)
	}
	testSym := strings.TrimSpace(opts.GraduatedTest)
	if testSym == "" {
		return GraduateResult{}, errors.New("graduated_test is required")
	}

	d, err := bench.Load(opts.DatasetRoot)
	if err != nil {
		return GraduateResult{}, err
	}
	var found *bench.Task
	for i := range d.Tasks {
		if d.Tasks[i].ID == opts.TaskID {
			found = &d.Tasks[i]
			break
		}
	}
	if found == nil {
		return GraduateResult{}, fmt.Errorf("task %q not found in %s", opts.TaskID, opts.DatasetRoot)
	}
	if found.Regression == nil {
		return GraduateResult{}, fmt.Errorf("task %q has no [regression] table", opts.TaskID)
	}

	taskRel := filepath.ToSlash(filepath.Join("tasks", opts.TaskID+".toml"))
	taskPath := filepath.Join(opts.DatasetRoot, "tasks", opts.TaskID+".toml")
	raw, err := os.ReadFile(taskPath)
	if err != nil {
		return GraduateResult{}, err
	}

	updated, err := setRegressionGraduation(string(raw), bench.RegressionStatusGraduated, testSym)
	if err != nil {
		return GraduateResult{}, err
	}
	if err := os.WriteFile(taskPath, []byte(updated), 0o644); err != nil {
		return GraduateResult{}, err
	}

	rep, err := bench.Validate(opts.DatasetRoot, bench.ValidateOptions{RepoRoot: opts.RepoRoot})
	if err != nil {
		_ = os.WriteFile(taskPath, raw, 0o644)
		return GraduateResult{}, fmt.Errorf("validate graduated task: %w", err)
	}
	if !rep.OK() {
		_ = os.WriteFile(taskPath, raw, 0o644)
		msgs := make([]string, len(rep.Issues))
		for i, iss := range rep.Issues {
			msgs[i] = iss.String()
		}
		return GraduateResult{}, fmt.Errorf("graduated task failed validation: %s", strings.Join(msgs, "; "))
	}

	return GraduateResult{
		TaskID:        opts.TaskID,
		TaskFile:      taskRel,
		Status:        bench.RegressionStatusGraduated,
		GraduatedTest: testSym,
	}, nil
}

// setRegressionGraduation updates status and graduated_test inside the
// [regression] TOML table, inserting either key if absent.
func setRegressionGraduation(content, status, graduatedTest string) (string, error) {
	lines := strings.Split(content, "\n")
	regStart := -1
	regEnd := len(lines)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "[regression]" {
			regStart = i
			continue
		}
		if regStart >= 0 && strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			regEnd = i
			break
		}
	}
	if regStart < 0 {
		return "", errors.New("missing [regression] table")
	}

	statusLine := "status = " + strconv.Quote(status)
	gradLine := "graduated_test = " + strconv.Quote(graduatedTest)
	var replacedStatus, replacedGrad bool

	for i := regStart + 1; i < regEnd; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if key, _, ok := strings.Cut(trimmed, "="); ok {
			switch strings.TrimSpace(key) {
			case "status":
				lines[i] = statusLine
				replacedStatus = true
			case "graduated_test":
				lines[i] = gradLine
				replacedGrad = true
			}
		}
	}

	var extra []string
	if !replacedStatus {
		extra = append(extra, statusLine)
	}
	if !replacedGrad {
		extra = append(extra, gradLine)
	}
	if len(extra) > 0 {
		// Insert before any trailing blank lines at the end of the [regression] block.
		insertAt := regEnd
		for insertAt > regStart+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
			insertAt--
		}
		out := make([]string, 0, len(lines)+len(extra))
		out = append(out, lines[:insertAt]...)
		out = append(out, extra...)
		out = append(out, lines[insertAt:]...)
		lines = out
	}

	return strings.Join(lines, "\n"), nil
}
