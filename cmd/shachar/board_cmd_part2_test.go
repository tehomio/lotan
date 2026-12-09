package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func runBoardRead(t *testing.T, command func([]string, options, io.Writer, io.Writer) int, repo, state string, asJSON bool) []byte {
	t.Helper()
	// status reads the usage-writer record under HOME; never the operator's.
	t.Setenv("HOME", fitHome(t))
	t.Setenv("XDG_CONFIG_HOME", "")
	var stdout, stderr bytes.Buffer
	if code := command(nil, options{repo: repo, stateDir: state, json: asJSON}, &stdout, &stderr); code != exitOK || stderr.Len() != 0 {
		t.Fatalf("Go command: code=%d stderr=%s", code, stderr.String())
	}
	return stdout.Bytes()
}

func snapshotTrees(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			key := filepath.Base(root) + "/" + rel
			snapshot[key] = info.Mode().String()
			if !entry.IsDir() {
				bytes, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				snapshot[key] += ":" + string(bytes)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("snapshot %s: %v", root, err)
		}
	}
	return snapshot
}
