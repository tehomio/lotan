package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	usagepkg "github.com/tehomio/lotan/internal/usage"
)

// fallbackFixture is a temp repo whose local layer is schedulerTOML, under a
// private HOME, with agy reported on PATH. fb runs `lotan <opts> fallback ...`
// and latch is the shared latch file.
type fallbackFixture struct {
	t     *testing.T
	repo  string
	state string
	latch string
}

func newFallbackFixture(t *testing.T, schedulerTOML string) fallbackFixture {
	t.Helper()
	return newFallbackFixtureAt(t, schedulerTOML, false)
}

// newFallbackGitFixture is newFallbackFixture over a Git repository, so the
// directory is inside a repo (layout.GitCommonDir set) rather than outside one.
func newFallbackGitFixture(t *testing.T, schedulerTOML string) fallbackFixture {
	t.Helper()
	return newFallbackFixtureAt(t, schedulerTOML, true)
}

func newFallbackFixtureAt(t *testing.T, schedulerTOML string, git bool) fallbackFixture {
	t.Helper()
	isolateEnvironment(t)
	t.Setenv("HOME", fitHome(t))
	t.Setenv("XDG_CONFIG_HOME", "")
	prevPath, prevNow := agyOnPath, fallbackNow
	t.Cleanup(func() { agyOnPath, fallbackNow = prevPath, prevNow })
	agyOnPath = func() bool { return true }
	fallbackNow = func() time.Time { return time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC) }
	repo := writeTempRepo(t, "")
	if git {
		if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	writeHomeLocal(t, layout, schedulerTOML)
	return fallbackFixture{t: t, repo: repo, state: filepath.Join(t.TempDir(), "state"), latch: layout.AgyFallbackPath}
}

func (f fallbackFixture) run(args ...string) (int, string, string) {
	f.t.Helper()
	argv := append([]string{"--repo", f.repo, "--state-dir", f.state}, args...)
	return runCapture(f.t, argv...)
}

func (f fallbackFixture) json(args ...string) map[string]any {
	f.t.Helper()
	code, out, errs := f.run(append([]string{"--json"}, args...)...)
	if code != exitOK || errs != "" {
		f.t.Fatalf("%v code=%d stderr=%q stdout=%q", args, code, errs, out)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		f.t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return doc
}

func TestFallbackOnStatusOffClearPersistAcrossInvocations(t *testing.T) {
	f := newFallbackFixture(t, "")
	if doc := f.json("fallback"); doc["active"] != false {
		t.Fatalf("initial status = %v", doc)
	}
	if code, _, errs := f.run("fallback", "on", "--note", "monthly limit"); code != exitOK {
		t.Fatalf("on code=%d stderr=%q", code, errs)
	}
	// The latch survives a "restart": a later invocation sees it.
	doc := f.json("fallback", "status")
	if doc["active"] != true || doc["source"] != "manual" || doc["reason"] != "manual" || doc["note"] != "monthly limit" {
		t.Fatalf("status after on = %v", doc)
	}
	if doc := f.json("fallback", "off"); doc["active"] != false {
		t.Fatalf("off = %v", doc)
	}
	// clear drops an active auto latch.
	if _, _, err := usagepkg.RecordAgyFallback429(f.latch, fallbackNow(), true); err != nil {
		t.Fatal(err)
	}
	if doc := f.json("fallback"); doc["active"] != true || doc["source"] != "auto" {
		t.Fatalf("auto latch status = %v", doc)
	}
	if doc := f.json("fallback", "clear"); doc["active"] != false {
		t.Fatalf("clear of auto latch = %v", doc)
	}
}

func TestFallbackRefusesBadUsage(t *testing.T) {
	f := newFallbackFixture(t, "")
	for _, args := range [][]string{
		{"fallback", "bogus"},
		{"fallback", "status", "--note", "x"},
		{"fallback", "on", "off"},
	} {
		if code, _, errs := f.run(args...); code != exitUsage || errs == "" {
			t.Fatalf("%v code=%d stderr=%q, want exit 2", args, code, errs)
		}
	}
	requireAbsent(t, f.latch)
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#Status reports active agy fallback
func TestStatusSurfacesAgyFallbackOnlyWhenActiveOrForced(t *testing.T) {
	const ultra = "[usage]\nauth_keys = [\"anthropic\", \"google-ai-ultra\"]\n"
	status := func(f fallbackFixture) (string, map[string]json.RawMessage) {
		t.Helper()
		code, text, errs := f.run("status")
		if code != exitOK || errs != "" {
			t.Fatalf("status code=%d stderr=%q", code, errs)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal([]byte(f.jsonText("status")), &doc); err != nil {
			t.Fatal(err)
		}
		return text, doc
	}
	t.Run("inactive omits", func(t *testing.T) {
		text, doc := status(newFallbackFixture(t, ultra))
		if _, has := doc["agy_fallback"]; has || strings.Contains(text, "agy fallback") {
			t.Fatalf("inactive status mentions fallback:\n%s", text)
		}
	})
	t.Run("manual latch shows", func(t *testing.T) {
		f := newFallbackFixture(t, ultra)
		f.json("fallback", "on")
		text, doc := status(f)
		if !strings.Contains(text, "agy fallback: active (manual)") {
			t.Fatalf("text lacks the fallback line:\n%s", text)
		}
		var fb agyFallbackPayload
		if err := json.Unmarshal(doc["agy_fallback"], &fb); err != nil || !fb.Active || fb.Source != "manual" || !fb.Effective {
			t.Fatalf("agy_fallback = %s (%v)", doc["agy_fallback"], err)
		}
	})
	t.Run("auto latch shows its reset", func(t *testing.T) {
		f := newFallbackFixture(t, ultra)
		if _, _, err := usagepkg.RecordAgyFallback429(f.latch, fallbackNow(), true); err != nil {
			t.Fatal(err)
		}
		text, _ := status(f)
		if !strings.Contains(text, "agy fallback: active (auto, quota-exhausted, resets 2027-01-01T00:00:00Z)") {
			t.Fatalf("text = %s", text)
		}
	})
	t.Run("force shows without a latch", func(t *testing.T) {
		text, doc := status(newFallbackFixture(t, ultra+"agy_fallback = \"force\"\n"))
		if !strings.Contains(text, "agy fallback: forced") || doc["agy_fallback"] == nil {
			t.Fatalf("forced status lacks fallback:\n%s", text)
		}
	})
	t.Run("off ignores the latch", func(t *testing.T) {
		f := newFallbackFixture(t, ultra+"agy_fallback = \"off\"\n")
		f.json("fallback", "on")
		if text, doc := status(f); doc["agy_fallback"] != nil || strings.Contains(text, "agy fallback") {
			t.Fatalf("off-mode status mentions fallback:\n%s", text)
		}
	})
	t.Run("api mode omits", func(t *testing.T) {
		f := newFallbackFixture(t, "[usage]\nmode = \"api\"\nauth_keys = [\"anthropic\", \"google-ai-ultra\"]\n")
		f.json("fallback", "on")
		if text, doc := status(f); doc["agy_fallback"] != nil || strings.Contains(text, "agy fallback") {
			t.Fatalf("api-mode status mentions fallback:\n%s", text)
		}
	})
	t.Run("google-ai-ultra unconfigured omits", func(t *testing.T) {
		f := newFallbackFixture(t, "")
		f.json("fallback", "on")
		if text, doc := status(f); doc["agy_fallback"] != nil || strings.Contains(text, "agy fallback") {
			t.Fatalf("status mentions fallback without google-ai-ultra:\n%s", text)
		}
	})
}

// jsonText is `status --json`'s raw output.
func (f fallbackFixture) jsonText(args ...string) string {
	f.t.Helper()
	code, out, errs := f.run(append([]string{"--json"}, args...)...)
	if code != exitOK || errs != "" {
		f.t.Fatalf("%v code=%d stderr=%q", args, code, errs)
	}
	return out
}

// TestFallbackEffectiveReasonNamesWhyNotEffective drives an active latch through
// `fallback --json` and text so each non-effective cause is observed as reported.
// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan fallback status` reports `effective_reason` when an active latch is ineffective
func TestFallbackEffectiveReasonNamesWhyNotEffective(t *testing.T) {
	const ultra = "[usage]\nauth_keys = [\"anthropic\", \"google-ai-ultra\"]\n"
	cases := []struct {
		name, toml string
		agy        bool
		want       string
	}{
		{"api billing mode", "[usage]\nmode = \"api\"\nauth_keys = [\"anthropic\", \"google-ai-ultra\"]\n", true, "api-billing-mode"},
		{"policy off", ultra + "agy_fallback = \"off\"\n", true, "policy-off"},
		{"provider unconfigured", "[usage]\nauth_keys = [\"anthropic\"]\n", true, "provider-unconfigured"},
		{"agy unavailable", ultra, false, "agy-unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFallbackGitFixture(t, tc.toml)
			agyOnPath = func() bool { return tc.agy }
			f.json("fallback", "on")
			doc := f.json("fallback")
			if doc["active"] != true || doc["effective"] != false || doc["effective_reason"] != tc.want {
				t.Fatalf("fallback = %v, want effective_reason %q", doc, tc.want)
			}
			code, text, errs := f.run("fallback")
			if code != exitOK || errs != "" || !strings.Contains(text, "  effective: false (") {
				t.Fatalf("text code=%d stderr=%q:\n%s", code, errs, text)
			}
		})
	}

	t.Run("outside repo names --repo", func(t *testing.T) {
		// No --repo and a cwd outside any Git repository: the auth keys cannot be
		// configured for this directory.
		f := newFallbackFixture(t, "")
		t.Chdir(os.Getenv("HOME"))
		argv := []string{"--state-dir", f.state, "--json", "fallback", "on"}
		if code, _, errs := runCapture(t, argv...); code != exitOK {
			t.Fatalf("on code=%d stderr=%q", code, errs)
		}
		code, out, errs := runCapture(t, "--state-dir", f.state, "--json", "fallback")
		if code != exitOK || errs != "" {
			t.Fatalf("status code=%d stderr=%q", code, errs)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		if doc["effective_reason"] != "outside-repo-unconfigured" {
			t.Fatalf("fallback = %v", doc)
		}
		code, text, errs := runCapture(t, "--state-dir", f.state, "fallback")
		if code != exitOK || errs != "" {
			t.Fatalf("text code=%d stderr=%q:\n%s", code, errs, text)
		}
		if !strings.Contains(text, "effective: false (") || !strings.Contains(text, "--repo") {
			t.Fatalf("text output lacks --repo hint:\n%s", text)
		}
	})

	t.Run("effective omits the reason", func(t *testing.T) {
		f := newFallbackGitFixture(t, ultra)
		if doc := f.json("fallback", "on"); doc["effective"] != true || doc["effective_reason"] != nil {
			t.Fatalf("effective fallback = %v", doc)
		}
	})

	t.Run("inactive omits the reason", func(t *testing.T) {
		f := newFallbackGitFixture(t, "[usage]\nauth_keys = [\"anthropic\"]\n")
		if doc := f.json("fallback"); doc["active"] != false || doc["effective_reason"] != nil {
			t.Fatalf("inactive fallback = %v", doc)
		}
	})
}
