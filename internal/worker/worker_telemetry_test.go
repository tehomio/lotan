package worker

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

const sampleTraceparent = "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"

func TestEnvNamesTheUsageFileBesideTheJournal(t *testing.T) {
	const want = "/state/runs/r/worker-usage.json"
	got := envValue(t, Env(nil, "r", "/s", "/state/runs/r/journal.jsonl", "/repo", "", nil), EnvUsageFile)
	if got != want {
		t.Fatalf("usage file = %q, want %q", got, want)
	}
	got = envValue(t, Env(nil, "r", "/s", "/state//runs/r/./journal.jsonl", "/repo", "", nil), EnvUsageFile)
	if got != want {
		t.Fatalf("uncleaned journal: usage file = %q, want %q", got, want)
	}
	got = envValue(t, Env(nil, "r", "/s", "/state/runs/r/journal.jsonl", "/repo", "",
		map[string]string{EnvUsageFile: "/elsewhere"}), EnvUsageFile)
	if got != want {
		t.Fatalf("extra overrode the usage file: %q, want %q", got, want)
	}
}

func TestRunTelemetryWinsOverExtraEnv(t *testing.T) {
	var out bytes.Buffer
	extra := map[string]string{"TRACEPARENT": "x", "OTEL_RESOURCE_ATTRIBUTES": "a=b", "EXTRA_ONE": "yes"}
	Run(Options{
		RunID:       "r",
		JournalFile: journalPath(t),
		Argv:        []string{"sh", "-c", `printf '%s|%s|%s' "$TRACEPARENT" "$OTEL_RESOURCE_ATTRIBUTES" "$EXTRA_ONE"`},
		ExtraEnv:    extra,
		Telemetry:   map[string]string{"TRACEPARENT": "y"},
		Clock:       frozen,
		stdout:      &out,
		stderr:      &bytes.Buffer{},
	})
	if out.String() != "y|a=b|yes" {
		t.Fatalf("child saw %q, want y|a=b|yes", out.String())
	}
	if len(extra) != 3 || extra["TRACEPARENT"] != "x" {
		t.Fatalf("ExtraEnv was mutated: %v", extra)
	}
}

func TestRunDropsAnInheritedTraceparentWithoutASession(t *testing.T) {
	t.Setenv("TRACEPARENT", sampleTraceparent)
	cases := []struct {
		name string
		tel  map[string]string
		want string
	}{
		{"non-nil telemetry without TRACEPARENT", map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "k=v"}, "unset"},
		{"nil telemetry", nil, sampleTraceparent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			Run(Options{
				RunID:       "r",
				JournalFile: journalPath(t),
				Argv:        []string{"sh", "-c", `printf '%s' "${TRACEPARENT-unset}"`},
				Telemetry:   tc.tel,
				EnvPolicy:   config.EnvPolicy{Mode: config.EnvPolicyInherit},
				Clock:       frozen,
				stdout:      &out,
				stderr:      &bytes.Buffer{},
			})
			if out.String() != tc.want {
				t.Fatalf("child saw TRACEPARENT=%q, want %q", out.String(), tc.want)
			}
		})
	}
}

// runUsage runs `script` as the child with SpawnToken abcd1234 and returns the
// journal records and the stderr text, asserting the run really happened.
func runUsage(t *testing.T, script string) (records []events.Event, stderr string, code int) {
	t.Helper()
	path := journalPath(t)
	var errBuf bytes.Buffer
	code = Run(Options{
		RunID:       "r",
		JournalFile: path,
		SpawnToken:  "abcd1234",
		Argv:        []string{"sh", "-c", script},
		Clock:       frozen,
		stdout:      &bytes.Buffer{},
		stderr:      &errBuf,
	})
	records = readJournal(t, path)
	recordNamed(t, records, events.WorkerStarted)
	recordNamed(t, records, events.WorkerFinished)
	return records, errBuf.String(), code
}

func usageRecords(records []events.Event) []events.Event {
	var out []events.Event
	for _, r := range records {
		if r.Event == telemetry.WorkerUsageEvent {
			out = append(out, r)
		}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Worker usage summary event (R6)
func TestRunAppendsWorkerUsageFromTheFile(t *testing.T) {
	records, stderr, _ := runUsage(t, `printf '%s' '{"persona":"p","input_tokens":9007199254740993,"spawn":"forged","subagents":[{"persona":"s","count":2}]}' > "$LOTAN_USAGE_FILE"`)
	usage := usageRecords(records)
	if len(usage) != 1 {
		t.Fatalf("worker.usage records = %d, want 1 (%v)", len(usage), eventNames(records))
	}
	if stderr != "" {
		t.Fatalf("unexpected diagnostics: %q", stderr)
	}
	u := usage[0]
	if u.Actor != events.ActorWorker {
		t.Fatalf("actor = %q", u.Actor)
	}
	started := recordNamed(t, records, events.WorkerStarted)
	finished := recordNamed(t, records, events.WorkerFinished)
	if started.Seq >= u.Seq || u.Seq >= finished.Seq {
		t.Fatalf("seq started=%d usage=%d finished=%d: usage must sit strictly between", started.Seq, u.Seq, finished.Seq)
	}
	usageCheckParsed(t, u.Data)
}

func usageCheckParsed(t *testing.T, data map[string]any) {
	t.Helper()
	parsed, ok := telemetry.ParseWorkerUsage(data)
	if !ok {
		t.Fatal("ParseWorkerUsage rejected the data")
	}
	if parsed.Persona != "p" {
		t.Fatalf("persona = %q", parsed.Persona)
	}
	if parsed.InputTokens == nil || *parsed.InputTokens != 9007199254740993 {
		t.Fatalf("input_tokens = %v, want 9007199254740993 exactly", parsed.InputTokens)
	}
	if parsed.Spawn != "abcd1234" {
		t.Fatalf("spawn = %q, want the wrapper's token", parsed.Spawn)
	}
	if len(parsed.Subagents) != 1 || parsed.Subagents[0].Count == nil || *parsed.Subagents[0].Count != 2 {
		t.Fatalf("subagents = %+v", parsed.Subagents)
	}
}

// paddedObject returns a valid JSON object of exactly size bytes.
func paddedObject(size int) string {
	const head, tail = `{"pad":"`, `"}`
	return head + strings.Repeat("x", size-len(head)-len(tail)) + tail
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Worker usage summary event (R6)
func TestRunIgnoresAnOversizedOrMalformedUsageFile(t *testing.T) {
	tmp := t.TempDir()
	write := func(name, body string) string {
		p := tmp + "/" + name
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := []struct {
		name     string
		body     string
		accepted bool
	}{
		{"oversized", paddedObject(usageFileMaxSize + 1), false},
		{"exactly the limit", paddedObject(usageFileMaxSize), true},
		{"not json", "not json", false},
		{"array", "[1,2]", false},
		{"null", "null", false},
		{"trailing data", `{"a":1} {"b":2}`, false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := write(fmt.Sprintf("case%d", i), tc.body)
			records, stderr, code := runUsage(t, fmt.Sprintf(`cat %s > "$LOTAN_USAGE_FILE"; exit 3`, src))
			if code != 3 {
				t.Fatalf("exit code = %d, want the child's 3", code)
			}
			usage := usageRecords(records)
			if tc.accepted {
				if len(usage) != 1 || stderr != "" {
					t.Fatalf("usage records = %d, stderr = %q; want 1 and none", len(usage), stderr)
				}
				return
			}
			if len(usage) != 0 {
				t.Fatalf("rejected file produced %d worker.usage records", len(usage))
			}
			if n := strings.Count(stderr, "\n"); n != 1 || !strings.Contains(stderr, "ignored usage file") {
				t.Fatalf("stderr = %q, want exactly one 'ignored usage file' line", stderr)
			}
		})
	}
}

func TestRunRefusesASymlinkOrFIFOUsageFile(t *testing.T) {
	target := tmpFile(t, `{"persona":"p"}`)
	cases := map[string]string{
		"symlink": fmt.Sprintf(`ln -s %s "$LOTAN_USAGE_FILE"`, target),
		"fifo":    `mkfifo "$LOTAN_USAGE_FILE"`,
	}
	for name, script := range cases {
		t.Run(name, func(t *testing.T) {
			type result struct {
				records []events.Event
				stderr  string
			}
			done := make(chan result, 1)
			go func() {
				records, stderr, _ := runUsage(t, script)
				done <- result{records, stderr}
			}()
			select {
			case r := <-done:
				if n := len(usageRecords(r.records)); n != 0 {
					t.Fatalf("%d worker.usage records, want none", n)
				}
				if c := strings.Count(r.stderr, "\n"); c != 1 || !strings.Contains(r.stderr, "ignored usage file") {
					t.Fatalf("stderr = %q, want exactly one line", r.stderr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not return within 5s")
			}
		})
	}
}

func tmpFile(t *testing.T, body string) string {
	t.Helper()
	p := t.TempDir() + "/valid.json"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunClearsAStaleUsageFileBeforeTheSpawn(t *testing.T) {
	path := journalPath(t)
	stale := UsageFilePath(path)
	if err := os.WriteFile(stale, []byte(`{"persona":"stale"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	Run(Options{
		RunID: "r", JournalFile: path, SpawnToken: "abcd1234",
		Argv: []string{"sh", "-c", "exit 0"}, Clock: frozen,
		stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
	})
	records := readJournal(t, path)
	recordNamed(t, records, events.WorkerStarted)
	recordNamed(t, records, events.WorkerFinished)
	if n := len(usageRecords(records)); n != 0 {
		t.Fatalf("stale file folded: %d worker.usage records", n)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale usage file still present (err=%v)", err)
	}
}

func TestRunWithoutAUsageFileWritesNoEventAndNoDiagnostic(t *testing.T) {
	records, stderr, _ := runUsage(t, "exit 0")
	if n := len(usageRecords(records)); n != 0 {
		t.Fatalf("%d worker.usage records, want none", n)
	}
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
}

// workerChildEnv runs `env` as the worker child under opts and returns what it saw.
func workerChildEnv(t *testing.T, opts Options) map[string]string {
	t.Helper()
	var out bytes.Buffer
	opts.RunID = "r"
	opts.JournalFile = journalPath(t)
	opts.Argv = []string{"env"}
	opts.Clock = frozen
	opts.stdout = &out
	opts.stderr = &bytes.Buffer{}
	Run(opts)
	got := map[string]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			got[k] = v
		}
	}
	return got
}

func TestWorkerChildDoesNotInheritAmbientSecretsByDefault(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIA")
	t.Setenv("VAULT_TOKEN", "tok")
	t.Setenv("MY_SECRET", "shh")
	t.Setenv("SSH_AUTH_SOCK", "/sock")
	t.Setenv("KUBECONFIG", "/kube")
	t.Setenv("HTTPS_PROXY", "http://proxy:3128")
	t.Setenv("ALLOWED_ONE", "yes")

	got := workerChildEnv(t, Options{
		EnvPolicy: config.EnvPolicy{Mode: config.EnvPolicyScrub, Allow: []string{"ALLOWED_ONE"}},
		ExtraEnv:  map[string]string{"AWS_PROFILE": "from-worker-env"},
	})
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "VAULT_TOKEN", "MY_SECRET", "SSH_AUTH_SOCK", "KUBECONFIG"} {
		if v, ok := got[name]; ok {
			t.Errorf("child inherited %s=%q", name, v)
		}
	}
	for name, want := range map[string]string{"HTTPS_PROXY": "http://proxy:3128", "ALLOWED_ONE": "yes", "AWS_PROFILE": "from-worker-env", EnvRun: "r"} {
		if got[name] != want {
			t.Errorf("child %s = %q, want %q", name, got[name], want)
		}
	}
	if got["PATH"] == "" {
		t.Error("child lost PATH")
	}
}

func TestWorkerChildInheritModeKeepsAmbientMinusDeny(t *testing.T) {
	t.Setenv("MY_SECRET", "shh")
	t.Setenv("VAULT_TOKEN", "tok")
	got := workerChildEnv(t, Options{EnvPolicy: config.EnvPolicy{Mode: config.EnvPolicyInherit, Deny: []string{"VAULT_*"}}})
	if got["MY_SECRET"] != "shh" {
		t.Errorf("inherit mode dropped MY_SECRET: %q", got["MY_SECRET"])
	}
	if _, ok := got["VAULT_TOKEN"]; ok {
		t.Error("inherit mode kept a denied variable")
	}
}

func TestWorkerTelemetryOffDisablesTheSDKAndStripsExporterVariables(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector")
	t.Setenv("TRACEPARENT", sampleTraceparent)
	got := workerChildEnv(t, Options{
		TelemetryOff: true,
		EnvPolicy:    config.EnvPolicy{Mode: config.EnvPolicyInherit},
		ExtraEnv:     map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "a=b", "LOTAN_OTLP_CONFIG_FILE": "/x"},
		Telemetry:    map[string]string{"TRACEPARENT": sampleTraceparent},
	})
	if got["OTEL_SDK_DISABLED"] != "true" {
		t.Errorf("OTEL_SDK_DISABLED = %q, want true", got["OTEL_SDK_DISABLED"])
	}
	for name := range got {
		if name == "TRACEPARENT" || name == "LOTAN_OTLP_CONFIG_FILE" || strings.HasPrefix(name, "OTEL_EXPORTER_OTLP_") {
			t.Errorf("telemetry-off child still carries %s", name)
		}
	}
}

func TestWorkerExportsGitPolicyAndExternalRef(t *testing.T) {
	policy := config.GitPolicy{MergeStrategy: "rebase", CommitSigning: "human-handoff", Signoff: true, CoAuthoredBy: "omit"}
	got := workerChildEnv(t, Options{Git: &policy, ExternalRef: "PROJ-1"})
	for name, want := range map[string]string{
		EnvGitMergeStrategy: "rebase", EnvGitCommitSigning: "human-handoff", EnvGitSignoff: "true",
		EnvGitCoAuthoredBy: "omit", EnvExternalRef: "PROJ-1", "GIT_CONFIG_PARAMETERS": "'commit.gpgsign=false'",
	} {
		if got[name] != want {
			t.Errorf("child %s = %q, want %q", name, got[name], want)
		}
	}

	policy.CommitSigning = "auto"
	got = workerChildEnv(t, Options{Git: &policy})
	if v, ok := got["GIT_CONFIG_PARAMETERS"]; ok {
		t.Errorf("signing auto must not touch GIT_CONFIG_PARAMETERS, got %q", v)
	}
	if _, ok := got[EnvExternalRef]; ok {
		t.Error("empty external ref must not be exported")
	}
}
