package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/overlay"
)

const lifecycleRepoPath = ".agents/lifecycle.toml"

// verifyLifecycle classifies declaration and ownership refusals separately from
// filesystem errors, which Resolve preserves as wrapped PathErrors.
func verifyLifecycle(root string, overlayRefused bool) (*verifyFinding, error) {
	if overlayRefused {
		// Resolve reads owner registrations from the manifest. After a failed
		// overlay load, do not hand it a symlink or a non-regular manifest
		// (which could be a FIFO), or traverse linked overlay directories.
		for _, p := range []string{".agents", overlay.RootPath, overlay.RootPath + "/overlay.toml"} {
			info, err := os.Lstat(filepath.Join(root, p))
			if errors.Is(err, fs.ErrNotExist) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("lifecycle: %w", err)
			}
			if p == overlay.RootPath+"/overlay.toml" {
				if !info.Mode().IsRegular() {
					return nil, nil
				}
			} else if !info.IsDir() {
				return nil, nil
			}
		}
	}
	_, err := repoLifecycle(root)
	if err == nil {
		return nil, nil
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return nil, fmt.Errorf("lifecycle: %w", err)
	}
	return &verifyFinding{Check: "lifecycle", Detail: err.Error()}, nil
}

// repoLifecycle is optional for repositories that have declared neither an
// overlay nor a repo lifecycle layer. Their status output stays unchanged.
func repoLifecycle(root string) (*lifecycleconfig.Effective, error) {
	for _, p := range []string{lifecycleRepoPath, overlay.RootPath} {
		_, err := os.Lstat(filepath.Join(root, p))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		effective, err := lifecycleconfig.Resolve(root, nil)
		return &effective, err
	}
	return nil, nil
}

func renderLifecycle(e *lifecycleconfig.Effective) string {
	if e == nil {
		return ""
	}
	var out strings.Builder
	out.WriteString("\nlifecycle:")
	line := func(name string, source lifecycleconfig.Source, value any) {
		// All values from the resolver are JSON scalars or containers of scalars.
		data, _ := json.Marshal(value)
		fmt.Fprintf(&out, "\n  %s [%s]: %s", name, source, data)
	}
	line("quality_gates", e.QualityGates.Source, e.QualityGates.Value)
	line("prepare", e.Prepare.Source, e.Prepare.Value)
	line("terminal_gate", e.TerminalGate.Source, e.TerminalGate)
	line("handoff", e.Handoff.Source, e.Handoff)
	line("deploy_adapter", e.DeployAdapter.Source, e.DeployAdapter.Value)
	line("security_trigger", e.SecurityTrigger.Source, e.SecurityTrigger.Value)
	line("release", e.Release.Source, e.Release)
	out.WriteString("\n  package_owners:")
	for _, owner := range e.PackageOwners {
		line("  "+owner.Persona, owner.Source, owner)
	}
	return out.String()
}
