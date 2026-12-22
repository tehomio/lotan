package bench

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// InitOptions tunes Init.
type InitOptions struct {
	// Force overwrites scaffold files that already exist.
	Force bool
	// DatasetID names the dataset; empty derives it from the directory name.
	DatasetID string
}

// InitResult lists the files Init wrote, as dataset-relative paths.
type InitResult struct {
	Files []string
}

const starterTaskID = "starter-01-read-note"

const benchTOMLTemplate = `schema_version = 1
dataset_id = %q
dataset_version = "0.1.0"
default_matrix = "ablation-4"
default_repeats = 3

[guardrails]
max_usd_delta_pct = 25.0
max_token_tax_pct = 30.0
min_cache_hit_ratio = 0.25
min_pass_pow_k_delta = 0.0
max_sign_test_p = 0.10
`

const starterTaskTOML = `id = "` + starterTaskID + `"
title = "Read a fixture note and report its codeword"
surface = "context"
tier = "micro"
prompt = "Read NOTES.md in the working directory and reply with the release codeword it states."
timeout_s = 120

[fixture]
dir = "fixtures/` + starterTaskID + `"

[expect.outcome]
contains = ["magenta"]

[expect.process]
max_turns = 10
`

const starterNote = "The release codeword is MAGENTA.\n"

var nonIDRun = regexp.MustCompile(`[^a-z0-9]+`)

// Init scaffolds a valid starter dataset under dir: bench.toml, one micro
// task with its fixture, and an empty snapshots/ directory. It refuses to
// touch an existing scaffold file unless opts.Force is set, and checks every
// target before writing any.
func Init(dir string, opts InitOptions) (*InitResult, error) {
	id := opts.DatasetID
	if id == "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		id = strings.Trim(nonIDRun.ReplaceAllString(strings.ToLower(filepath.Base(abs)), "-"), "-")
		if id == "" {
			id = "dataset"
		}
	}
	if !idRE.MatchString(id) {
		return nil, fmt.Errorf("dataset id %q must match %s", id, idRE)
	}

	files := []struct{ rel, body string }{
		{manifestFile, fmt.Sprintf(benchTOMLTemplate, id)},
		{tasksDir + "/" + starterTaskID + ".toml", starterTaskTOML},
		{"fixtures/" + starterTaskID + "/NOTES.md", starterNote},
		{snapshotsDir + "/.gitkeep", ""},
	}
	if !opts.Force {
		for _, f := range files {
			if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(f.rel))); err == nil {
				return nil, fmt.Errorf("%s already exists (use force to overwrite)", f.rel)
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	res := &InitResult{}
	for _, f := range files {
		p := filepath.Join(dir, filepath.FromSlash(f.rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(p, []byte(f.body), 0o644); err != nil {
			return nil, err
		}
		res.Files = append(res.Files, f.rel)
	}
	return res, nil
}
