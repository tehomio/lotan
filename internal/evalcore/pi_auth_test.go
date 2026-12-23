package evalcore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testPEM = "-----BEGIN PRIVATE KEY-----\nMIGHAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBG0wawIBAQQgPEMLINEONE\nPEMLINETWOxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n-----END PRIVATE KEY-----\n"
	testKey = "sk-or-APIKEY-0123456789"
)

// hostSecrets are the host store values no trial output may reveal.
var hostSecrets = []string{
	"acc-anthropic-ACCESS-1", "ref-anthropic-REFRESH-1", testKey,
	"ya29.google-ACCESS-9", "1//google-REFRESH-9", "dpop-d-value-123456",
	"PEMLINEONE", "PEMLINETWOxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx",
}

// hostStore writes a host agent dir with a mixed auth.json and the other
// state a real agent dir holds, returning the dir.
func hostStore(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	store := map[string]any{
		"anthropic": map[string]any{"type": "oauth", "access": "acc-anthropic-ACCESS-1",
			"refresh": "ref-anthropic-REFRESH-1", "expires": 4102444800000, "accountId": "acct-visible-42"},
		"openrouter": map[string]any{"type": "api_key", "key": testKey},
		"cmdkey":     map[string]any{"type": "api_key", "key": "!pass show openrouter"},
		"google-ai-ultra": map[string]any{"type": "oauth", "access": "ya29.google-ACCESS-9",
			"refresh": "1//google-REFRESH-9", "enterpriseUrl": "https://corp.example", "region": "us-east5",
			"dpopKey": map[string]any{"kty": "EC", "d": "dpop-d-value-123456", "privateKey": testPEM}},
		"junk": "not-an-object",
	}
	data, err := json.Marshal(store)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "auth.json"), data)
	for _, d := range []string{"extensions", "sessions"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "settings.json"), []byte("{}"))
	writeFile(t, filepath.Join(dir, "mcp-auth.json"), []byte(`{"mcp":"mcp-secret-value"}`))
	return dir
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// trialReport is what the "report" fake pi says it saw; it holds hashes and
// booleans, never a token, because Run masks its output.
type trialReport struct {
	Args      []string                  `json:"args"`
	EnvNames  []string                  `json:"env_names"`
	AgentDir  []string                  `json:"agent_dir"`
	HasAuth   bool                      `json:"has_auth"`
	AuthMode  string                    `json:"auth_mode"`
	Providers map[string]map[string]any `json:"providers"`
}

func (r trialReport) providerIDs() []string {
	var ids []string
	for id := range r.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func runReport(t *testing.T, r *PiRunner, spec TrialSpec) trialReport {
	t.Helper()
	spec.ID, spec.Prompt = "t", "go"
	out, err := r.Run(context.Background(), spec)
	if err != nil || out.Status != StatusOK {
		t.Fatalf("Run = %+v, %v", out, err)
	}
	var rep trialReport
	if err := json.Unmarshal([]byte(out.FinalText), &rep); err != nil {
		t.Fatalf("final text %q: %v", out.FinalText, err)
	}
	return rep
}

// fakeReportMain reports on the seeded auth.json by hash.
func fakeReportMain() int {
	rep := trialReport{Args: os.Args[1:], Providers: map[string]map[string]any{}}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !strings.HasPrefix(k, "EVALCORE_") {
			rep.EnvNames = append(rep.EnvNames, k)
		}
	}
	sort.Strings(rep.EnvNames)
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		rep.AgentDir = append(rep.AgentDir, e.Name())
	}
	path := filepath.Join(dir, "auth.json")
	if info, err := os.Lstat(path); err == nil {
		rep.HasAuth, rep.AuthMode = true, fmt.Sprintf("%v %o", info.Mode().IsRegular(), info.Mode().Perm())
		var store map[string]map[string]any
		data, _ := os.ReadFile(path)
		_ = json.Unmarshal(data, &store)
		for id, e := range store {
			str := func(k string) string { s, _ := e[k].(string); return s }
			rep.Providers[id] = map[string]any{"type": str("type"), "access": sha(str("access")),
				"refresh": str("refresh"), "key": sha(str("key")), "account": str("accountId")}
		}
	}
	return emitText(rep)
}

// emitText prints v as the one assistant message of a trial.
func emitText(v any) int {
	b, _ := json.Marshal(v)
	return emitMessage(string(b), 0)
}

func emitMessage(text string, code int) int {
	msg, _ := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{
		"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": text}}}})
	fmt.Println(string(msg))
	return code
}

// fakeLeakMain prints every host and seeded secret it can reach, in raw and
// decoded form, on stdout (as events and as a bare line) and on stderr, then
// exits with EVALCORE_FAKE_EXIT.
func fakeLeakMain() int {
	var host, seeded []byte
	host, _ = os.ReadFile(filepath.Join(os.Getenv("EVALCORE_HOST_DIR"), "auth.json"))
	seeded, _ = os.ReadFile(filepath.Join(os.Getenv("PI_CODING_AGENT_DIR"), "auth.json"))
	var store map[string]map[string]any
	_ = json.Unmarshal(host, &store)
	pem := ""
	if dk, ok := store["google-ai-ultra"]["dpopKey"].(map[string]any); ok {
		pem, _ = dk["privateKey"].(string)
	}
	dump := strings.Join([]string{string(host), string(seeded), pem, os.Getenv("FAKE_API_KEY"),
		"visible accountId=acct-visible-42 enterpriseUrl=https://corp.example region=us-east5"}, "\n")
	call, _ := json.Marshal(map[string]any{"type": "tool_execution_start", "toolCallId": "c1", "toolName": "bash",
		"args": map[string]any{"command": "echo " + pem}})
	fmt.Println(string(call))
	fmt.Println(dump)
	fmt.Fprintln(os.Stderr, dump)
	code, _ := strconv.Atoi(os.Getenv("EVALCORE_FAKE_EXIT"))
	return emitMessage(dump, code)
}

// fakeAuthMain is `pi auth print-bearer-token`: it logs the call, optionally
// writes a refreshed access token into the host store, and exits with
// EVALCORE_AUTH_EXIT.
func fakeAuthMain() int {
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	if log := os.Getenv("EVALCORE_AUTH_LOG"); log != "" {
		f, _ := os.OpenFile(log, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		_, _ = fmt.Fprintf(f, "%s dir=%s\n", strings.Join(os.Args[1:], " "), dir)
		_ = f.Close()
	}
	if tok := os.Getenv("EVALCORE_AUTH_TOKEN"); tok != "" {
		var store map[string]map[string]any
		path := filepath.Join(dir, "auth.json")
		data, _ := os.ReadFile(path)
		_ = json.Unmarshal(data, &store)
		for id, e := range store {
			if e["type"] == "oauth" && slices.Contains(os.Args, id) {
				e["access"] = tok
			}
		}
		data, _ = json.Marshal(store)
		_ = os.WriteFile(path, data, 0o600)
	}
	code, _ := strconv.Atoi(os.Getenv("EVALCORE_AUTH_EXIT"))
	return code
}

func TestPiRunnerSeedsAnAccessOnlyLoginFromTheHostAgentDir(t *testing.T) {
	host := hostStore(t)
	before, _ := os.ReadFile(filepath.Join(host, "auth.json"))
	pi := fakePi(t, "report")
	bare := runReport(t, &PiRunner{UnsafeNoSandbox: true, Pi: pi}, TrialSpec{Model: "anthropic/claude"})
	if bare.HasAuth {
		t.Fatalf("no HostAgentDir must seed nothing: %+v", bare)
	}
	all := []string{"anthropic", "google-ai-ultra", "openrouter"}
	for name, tc := range map[string]struct {
		model string
		want  []string
	}{
		"qualified model seeds only its provider": {"anthropic/claude", []string{"anthropic"}},
		"api key provider":                        {"openrouter/m", []string{"openrouter"}},
		"unqualified model seeds every object":    {"claude", all},
		"no model seeds every object":             {"", all},
		"prefix without an entry seeds every one": {"nobody/m", all},
		"a !command key entry is never narrowed":  {"cmdkey/m", []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			rep := runReport(t, &PiRunner{UnsafeNoSandbox: true, Pi: pi, HostAgentDir: host}, TrialSpec{Model: tc.model})
			if len(tc.want) == 0 {
				if rep.HasAuth {
					t.Errorf("nothing to seed, yet pi saw an auth.json: %+v", rep.Providers)
				}
				return
			}
			if !rep.HasAuth || rep.AuthMode != "true 600" {
				t.Errorf("auth.json = %q, want a regular 0600 file", rep.AuthMode)
			}
			if got := rep.providerIDs(); !slices.Equal(got, tc.want) {
				t.Errorf("seeded providers = %v, want %v", got, tc.want)
			}
			if !slices.Equal(rep.AgentDir, []string{"auth.json"}) {
				t.Errorf("agent dir = %v, want only auth.json", rep.AgentDir)
			}
			if a := rep.Providers["anthropic"]; a != nil {
				if a["access"] != sha("acc-anthropic-ACCESS-1") || a["refresh"] != "" || a["account"] != "acct-visible-42" {
					t.Errorf("anthropic entry = %+v, want intact access, blank refresh", a)
				}
			}
			if o := rep.Providers["openrouter"]; o != nil && o["key"] != sha(testKey) {
				t.Errorf("openrouter key was altered: %+v", o)
			}
			if g := rep.Providers["google-ai-ultra"]; g != nil && g["refresh"] != "" {
				t.Errorf("google refresh token was seeded: %+v", g)
			}
			bareRun := runReport(t, &PiRunner{UnsafeNoSandbox: true, Pi: pi}, TrialSpec{Model: tc.model})
			if !slices.Equal(rep.Args, bareRun.Args) || !slices.Equal(rep.EnvNames, bareRun.EnvNames) {
				t.Errorf("argv/env differ from an unseeded run:\n%v %v\n%v %v", rep.Args, rep.EnvNames, bareRun.Args, bareRun.EnvNames)
			}
		})
	}
	if after, _ := os.ReadFile(filepath.Join(host, "auth.json")); string(after) != string(before) {
		t.Error("the host store changed")
	}
}

func TestPiRunnerWithoutAHostStoreSeedsNothing(t *testing.T) {
	pi := fakePi(t, "report")
	want := runReport(t, &PiRunner{UnsafeNoSandbox: true, Pi: pi}, TrialSpec{Model: "p/m"})
	got := runReport(t, &PiRunner{UnsafeNoSandbox: true, Pi: pi, HostAgentDir: t.TempDir()}, TrialSpec{Model: "p/m"})
	if got.HasAuth || !slices.Equal(got.Args, want.Args) || !slices.Equal(got.EnvNames, want.EnvNames) {
		t.Errorf("empty host dir: %+v, want %+v", got, want)
	}
}

func TestPiRunnerMasksEveryHostSecretAndRemovesTheLoginBeforeGraders(t *testing.T) {
	host := hostStore(t)
	const envKey = "FAKE-ENV-SECRET-VALUE-77"
	graders := []CodeGrader{
		{ID: "gone", Command: []string{"sh", "-c", `test ! -e "$PI_CODING_AGENT_DIR/auth.json"`}, TimeoutS: 10},
		{ID: "echo", Command: []string{"echo", "ya29.google-ACCESS-9"}, TimeoutS: 10},
	}
	for _, exit := range []string{"0", "1"} {
		t.Run("exit "+exit, func(t *testing.T) {
			pi := fakePiEnv(t, "leak", "EVALCORE_HOST_DIR", host, "EVALCORE_FAKE_EXIT", exit)
			r := &PiRunner{UnsafeNoSandbox: true, Pi: pi, HostAgentDir: host, Keys: map[string]string{"FAKE_API_KEY": envKey}}
			out, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "go", Graders: graders})
			if err != nil {
				t.Fatal(err)
			}
			var steps []string
			for _, s := range out.Trajectory {
				steps = append(steps, s.ArgsSummary, s.ErrorText)
			}
			seen := map[string]string{"FinalText": out.FinalText, "Events": string(out.Events),
				"Error": out.Error, "Trajectory": strings.Join(steps, "\n")}
			for _, g := range out.Graders {
				seen["grader "+g.ID] = g.Output
			}
			for where, text := range seen {
				for _, secret := range append([]string{envKey}, hostSecrets...) {
					if strings.Contains(text, secret) {
						t.Errorf("%s reveals %q", where, secret)
					}
				}
			}
			if exit == "1" {
				if out.Error == "" || out.Status != StatusInvalid {
					t.Errorf("exit 1: status %q, error %q", out.Status, out.Error)
				}
				return
			}
			for _, visible := range []string{"acct-visible-42", "https://corp.example", "us-east5"} {
				if !strings.Contains(out.FinalText, visible) {
					t.Errorf("FinalText lost the non-secret %q", visible)
				}
			}
			if len(out.Graders) != 2 || !out.Graders[0].Passed {
				t.Fatalf("graders = %+v, want auth.json gone for the grader", out.Graders)
			}
			if got := strings.TrimSpace(out.Graders[1].Output); got != "***" {
				t.Errorf("grader echoing a store secret recorded %q, want ***", got)
			}
		})
	}
}

func TestPiRunnerRefusesAnUnusableHostStoreBeforePiStarts(t *testing.T) {
	const marker = "SECRET-MARKER-IN-STORE"
	for name, setup := range map[string]func(dir string){
		"array": func(dir string) { writeFile(t, filepath.Join(dir, "auth.json"), []byte(`["`+marker+`"]`)) },
		"directory": func(dir string) {
			if err := os.Mkdir(filepath.Join(dir, "auth.json"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"over 64 KiB": func(dir string) {
			writeFile(t, filepath.Join(dir, "auth.json"), []byte(`{"p":"`+marker+strings.Repeat("x", 65<<10)+`"}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			setup(dir)
			started := filepath.Join(t.TempDir(), "started")
			pi := fakePiEnv(t, "report", "EVALCORE_START_MARKER", started)
			_, err := (&PiRunner{UnsafeNoSandbox: true, Pi: pi, HostAgentDir: dir}).Run(context.Background(),
				TrialSpec{ID: "t", Prompt: "go", Model: "p/m"})
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want ErrRefused", err)
			}
			if !strings.Contains(err.Error(), filepath.Join(dir, "auth.json")) || strings.Contains(err.Error(), marker) {
				t.Errorf("error %q must name the path and not the content", err)
			}
			if _, err := os.Stat(started); err == nil {
				t.Error("pi was started")
			}
		})
	}
}

func TestPiRunnerRefreshesAnOAuthLoginOnTheHostFirst(t *testing.T) {
	const fresh = "acc-REFRESHED-TOKEN-5555"
	run := func(t *testing.T, mode, model string, authExit string, timeout time.Duration) (string, string, trialReport) {
		host := hostStore(t)
		log := filepath.Join(t.TempDir(), "calls")
		pi := fakePiEnv(t, mode, "EVALCORE_AUTH_LOG", log, "EVALCORE_AUTH_TOKEN", fresh, "EVALCORE_AUTH_EXIT", authExit,
			"EVALCORE_HOST_DIR", host)
		r := &PiRunner{UnsafeNoSandbox: true, Pi: pi, HostAgentDir: host}
		out, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "go", Model: model, Timeout: timeout})
		if err != nil {
			t.Fatal(err)
		}
		calls, _ := os.ReadFile(log)
		var rep trialReport
		_ = json.Unmarshal([]byte(out.FinalText), &rep)
		return host, string(calls) + "\n" + out.FinalText + string(out.Events), rep
	}

	host, seen, rep := run(t, "report", "anthropic/claude", "0", 90*time.Second)
	want := "auth print-bearer-token --provider anthropic --min-expiry 690s dir=" + host + "\n"
	if !strings.HasPrefix(seen, want) || strings.Count(seen, "print-bearer-token") != 1 {
		t.Errorf("host calls = %q, want exactly %q", strings.SplitN(seen, "\n", 2)[0], want)
	}
	if got := rep.Providers["anthropic"]["access"]; got != sha(fresh) {
		t.Errorf("trial access hash = %v, want the refreshed token's", got)
	}

	// A failing refresh still runs the trial.
	_, _, rep = run(t, "report", "anthropic/claude", "1", 0)
	if got := rep.Providers["anthropic"]["access"]; got == "" || got == nil {
		t.Errorf("a failed refresh must still run the trial: %+v", rep)
	}

	_, seen, _ = run(t, "leak", "anthropic/claude", "0", 0)
	if strings.Contains(seen, fresh) || !strings.Contains(seen, "--min-expiry 900s") {
		t.Errorf("refreshed token leaked, or the default timeout was not used:\n%s", seen)
	}

	for _, model := range []string{"openrouter/m", "claude", ""} {
		if _, seen, _ = run(t, "report", model, "0", 0); strings.Contains(seen, "print-bearer-token") {
			t.Errorf("model %q must make no host refresh call", model)
		}
	}
}

func TestHostPiAgentDir(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "PI_CODING_AGENT_DIR" {
				return v
			}
			return ""
		}
	}
	for name, tc := range map[string]struct{ env, home, want string }{
		"absolute override": {"/srv/pi", "/home/u", "/srv/pi"},
		"relative override": {"pi", "/home/u", "/home/u/.pi/agent"},
		"unset":             {"", "/home/u", "/home/u/.pi/agent"},
		"no home":           {"", "", ""},
		"override, no home": {"/srv/pi", "", "/srv/pi"},
		"relative, no home": {"pi", "", ""},
	} {
		if got := HostPiAgentDir(env(tc.env), tc.home); got != tc.want {
			t.Errorf("%s: HostPiAgentDir = %q, want %q", name, got, tc.want)
		}
	}
}

func TestHostPiLogin(t *testing.T) {
	for name, tc := range map[string]struct {
		content *string
		want    bool
		refused bool
	}{
		"missing file":     {nil, false, false},
		"api key":          {ptr(`{"p":{"type":"api_key","key":"sk-1234567890"}}`), true, false},
		"BOM then oauth":   {ptr("\xef\xbb\xbf" + `{"p":{"type":"oauth","access":"a","refresh":"r"}}`), true, false},
		"empty object":     {ptr(`{}`), false, false},
		"only !command":    {ptr(`{"p":{"type":"api_key","key":"!pass show p"}}`), false, false},
		"only non-objects": {ptr(`{"p":"x","q":[1]}`), false, false},
		"array":            {ptr(`[1]`), false, true},
		"not JSON":         {ptr(`oops`), false, true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.content != nil {
				writeFile(t, filepath.Join(dir, "auth.json"), []byte(*tc.content))
			}
			got, err := HostPiLogin(dir)
			if got != tc.want || errors.Is(err, ErrRefused) != tc.refused || (err != nil) != tc.refused {
				t.Errorf("HostPiLogin = %v, %v; want %v, refused=%v", got, err, tc.want, tc.refused)
			}
		})
	}
	// An empty dir touches no file system: a cwd auth.json must not be read.
	t.Chdir(t.TempDir())
	writeFile(t, "auth.json", []byte(`[`))
	if got, err := HostPiLogin(""); got || err != nil {
		t.Errorf(`HostPiLogin("") = %v, %v, want false, nil`, got, err)
	}
}

func ptr(s string) *string { return &s }

func TestPiRunnerMasksSecretStraddlingStderrCap(t *testing.T) {
	const secret = "PRB7tok-9f8e7d6c5b4a3210"
	const prefix = "PRB7tok-9f"
	for _, tc := range []struct {
		name string
		pad  int
	}{
		{name: "straddles 1MiB cap", pad: (1 << 20) - len(prefix)},
		{name: "straddles 1MiB+secret cap", pad: (1 << 20) + len(secret) - len(prefix)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Write a tiny shell script that emits tc.pad bytes of 'x' followed by
			// the secret to stderr and exits 1.
			script := filepath.Join(t.TempDir(), "fake-pi")
			body := fmt.Sprintf("#!/bin/sh\nhead -c %d /dev/zero | tr '\\0' 'x' >&2\nprintf '%%s' '%s' >&2\nexit 1\n", tc.pad, secret)
			if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			r := &PiRunner{UnsafeNoSandbox: true, Pi: script}
			out, err := r.Run(context.Background(), TrialSpec{
				ID:      "stderr-cap",
				Prompt:  "go",
				Secrets: []string{secret},
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if out.Status != StatusInvalid {
				t.Fatalf("status = %q, want invalid", out.Status)
			}
			if strings.Contains(out.Error, secret) || strings.Contains(out.Error, prefix) {
				t.Fatalf("stderr tail leaked secret or partial prefix: %q", out.Error[max(0, len(out.Error)-64):])
			}
		})
	}
}
