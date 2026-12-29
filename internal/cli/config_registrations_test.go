package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
)

type configRegistrationsDecoded struct {
	Registrations  []map[string]json.RawMessage `json:"registrations"`
	RegistryErrors json.RawMessage              `json:"registry_errors"`
}

func configRegistrationsRun(t *testing.T, repo, state string) (string, configRegistrationsDecoded) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := runConfigSubcommand(nil, options{repo: repo, stateDir: state}, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit = %d, stderr %q", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
	var doc configRegistrationsDecoded
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return stdout.String(), doc
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#config lists registrations
func TestConfigListsRegistrationsWithTheirCutoff(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, minimalSchedulerTOML)
	state := t.TempDir()
	ts := events.FormatTS(events.Utcnow())
	pane := "pane-1"
	zero := 0
	reg := fleets.Registration{Domain: singleFleetRegistryName, TabBase: "Shachar", HomePaneID: &pane, Source: fleets.SourceAttach, MaxPriority: &zero, RegisteredAt: ts, UpdatedAt: ts}
	if _, err := fleets.Register(state, reg); err != nil {
		t.Fatalf("Register %s: %v", reg.Domain, err)
	}

	out, doc := configRegistrationsRun(t, repo, state)
	if len(doc.Registrations) != 1 {
		t.Fatalf("registrations = %d, want 1", len(doc.Registrations))
	}
	if strings.Contains(out, `"fleets"`) {
		t.Errorf("config lists [[fleets]] declarations:\n%s", out)
	}
	for i, entry := range doc.Registrations {
		if len(entry) != 5 {
			t.Errorf("entry %d has %d keys, want 5", i, len(entry))
		}
	}
	want := []struct{ domain, pane, prio string }{
		{`"` + singleFleetRegistryName + `"`, `"pane-1"`, `0`},
	}
	for i, w := range want {
		e := doc.Registrations[i]
		if string(e["domain"]) != w.domain || string(e["home_pane_id"]) != w.pane || string(e["max_priority"]) != w.prio {
			t.Errorf("entry %d = %s/%s/%s, want %s/%s/%s", i, e["domain"], e["home_pane_id"], e["max_priority"], w.domain, w.pane, w.prio)
		}
	}
	if string(doc.RegistryErrors) != "[]" {
		t.Errorf("registry_errors = %s, want []", doc.RegistryErrors)
	}
	u, r, e := strings.Index(out, `"update"`), strings.Index(out, `"registrations"`), strings.Index(out, `"registry_errors"`)
	if u < 0 || u >= r || r >= e {
		t.Errorf("key order wrong: update %d registrations %d registry_errors %d", u, r, e)
	}

	t.Run("a torn file is reported", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(fleets.RegistryDir(state), "broken.json"), []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, doc := configRegistrationsRun(t, repo, state)
		var errs []string
		if err := json.Unmarshal(doc.RegistryErrors, &errs); err != nil {
			t.Fatal(err)
		}
		if len(errs) != 1 || !strings.HasPrefix(errs[0], "broken.json: ") {
			t.Errorf("registry_errors = %q", errs)
		}
		if len(doc.Registrations) != 1 {
			t.Errorf("registrations = %d, want 1", len(doc.Registrations))
		}
	})

	t.Run("a registration without a cutoff", func(t *testing.T) {
		bare := t.TempDir()
		bareReg := fleets.Registration{Domain: singleFleetRegistryName, TabBase: "Shachar", Source: fleets.SourceServe, RegisteredAt: ts, UpdatedAt: ts}
		if _, err := fleets.Register(bare, bareReg); err != nil {
			t.Fatal(err)
		}
		_, doc := configRegistrationsRun(t, repo, bare)
		if len(doc.Registrations) != 1 || string(doc.Registrations[0]["home_pane_id"]) != "null" || string(doc.Registrations[0]["max_priority"]) != "null" {
			t.Errorf("registrations = %v, want one with null pane and cutoff", doc.Registrations)
		}
	})

	t.Run("empty", func(t *testing.T) {
		out, _ := configRegistrationsRun(t, repo, t.TempDir())
		if !strings.Contains(out, `"registrations": []`) || !strings.Contains(out, `"registry_errors": []`) {
			t.Errorf("want empty arrays, got tail %q", out[len(out)-80:])
		}
	})
}
