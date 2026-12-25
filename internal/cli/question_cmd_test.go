package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worker"
)

// questionOptions points the command at an explicit state directory beside the repository (a
// sibling path under the test's own temp root), a deliberate non-legacy state path rather than the
// checkout-local one the legacy guard refuses. The signature is shared with question_cmd_part2_test.go.
func questionOptions(repo string) options {
	return options{repo: repo, stateDir: repo + "-state"}
}

// rawQuestionEvent verifies the on-disk wire record rather than the forgiving
// journal reader. A decoded Event can silently normalize malformed JSON; this
// command must write the complete cross-process question protocol instead.
func rawQuestionEvent(t *testing.T, cfg options, runID string) map[string]json.RawMessage {
	t.Helper()
	resolved, err := buildConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(store.New(resolved, nil).JournalPath(runID))
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(contents))
	var record map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &record); err != nil {
		t.Fatalf("decode raw journal %q: %v", line, err)
	}
	if got, want := sortedRawKeys(record), []string{"actor", "data", "event", "run", "seq", "ts"}; !slices.Equal(got, want) {
		t.Fatalf("journal keys = %v, want %v", got, want)
	}
	return record
}

func sortedRawKeys(record map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(record))
	for key := range record {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func rawString(t *testing.T, record map[string]json.RawMessage, key string) string {
	t.Helper()
	var value string
	if err := json.Unmarshal(record[key], &value); err != nil {
		t.Fatalf("decode %s: %v", key, err)
	}
	return value
}

func TestAskResolutionJournalAndJSONPayload(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	opts := questionOptions(repo)
	t.Setenv("LOTAN_RUN", "worker-run")

	t.Run("worker environment is a worker actor", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if got := runAskSubcommand([]string{"--question", "which?", "--option", "yes", "--option", "no", "--no-wait"}, opts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		record := rawQuestionEvent(t, opts, "worker-run")
		if rawString(t, record, "event") != events.InputRequested || rawString(t, record, "run") != "worker-run" || rawString(t, record, "actor") != events.ActorWorker {
			t.Fatalf("question envelope = %s", record)
		}
		var data map[string]json.RawMessage
		if err := json.Unmarshal(record["data"], &data); err != nil {
			t.Fatal(err)
		}
		if got, want := sortedRawKeys(data), []string{"options", "question", "question_id"}; !slices.Equal(got, want) {
			t.Fatalf("question data keys = %v, want %v", got, want)
		}
		if rawString(t, data, "question") != "which?" || rawString(t, data, "question_id") != strings.TrimSpace(stdout.String()) {
			t.Fatalf("question payload = %s stdout=%q", data, stdout.String())
		}
		var options []string
		if err := json.Unmarshal(data["options"], &options); err != nil || !slices.Equal(options, []string{"yes", "no"}) {
			t.Fatalf("options = %s (%v), want [yes no]", data["options"], err)
		}
	})

	t.Run("explicit run remains worker actor", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if got := runAskSubcommand([]string{"--run", "explicit", "--question", "explicit?", "--no-wait"}, opts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		record := rawQuestionEvent(t, opts, "explicit")
		if rawString(t, record, "run") != "explicit" || rawString(t, record, "actor") != events.ActorWorker {
			t.Fatalf("explicit question record = %s", record)
		}
	})

	t.Run("scheduler ignores raw run and uses scheduler actor", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if got := runAskSubcommand([]string{"--scheduler", "--run", "ignored", "--question", "scheduler?", "--no-wait"}, opts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		record := rawQuestionEvent(t, opts, config.SchedulerRunID)
		if rawString(t, record, "run") != config.SchedulerRunID || rawString(t, record, "actor") != events.ActorScheduler {
			t.Fatalf("scheduler record = %s", record)
		}
	})

	t.Run("explicit scheduler run without scheduler remains worker actor", func(t *testing.T) {
		schedulerOpts := questionOptions(t.TempDir())
		var stdout, stderr bytes.Buffer
		if got := runAskSubcommand([]string{"--run", config.SchedulerRunID, "--question", "worker scheduler?", "--no-wait"}, schedulerOpts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		record := rawQuestionEvent(t, schedulerOpts, config.SchedulerRunID)
		if rawString(t, record, "run") != config.SchedulerRunID || rawString(t, record, "actor") != events.ActorWorker {
			t.Fatalf("worker scheduler record = %s", record)
		}
	})

	t.Run("no wait JSON is precisely a question and run", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if got := runAskSubcommand([]string{"--question", "json?", "--no-wait"}, options{repo: repo, stateDir: opts.stateDir, json: true}, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		var response map[string]string
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if got, want := sortedStringKeys(response), []string{"question_id", "run"}; !slices.Equal(got, want) || response["run"] != "worker-run" || response["question_id"] == "" {
			t.Fatalf("JSON response = %#v", response)
		}
	})
}

func TestAskAdminOnlyFlagsJournalAndWaitsForAdmin(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	opts := questionOptions(repo)

	t.Run("no-wait records admin_only on journal question", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if got := runAskSubcommand([]string{"--run", "admin-run", "--question", "approve deploy?", "--option", "yes", "--option", "no", "--admin-only", "--no-wait"}, opts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		record := rawQuestionEvent(t, opts, "admin-run")
		var data map[string]json.RawMessage
		if err := json.Unmarshal(record["data"], &data); err != nil {
			t.Fatal(err)
		}
		var adminOnly bool
		if err := json.Unmarshal(data[events.InputRequestedAdminOnlyKey], &adminOnly); err != nil || !adminOnly {
			t.Fatalf("admin_only = %s (%v), want true", data[events.InputRequestedAdminOnlyKey], err)
		}

		stdout.Reset()
		stderr.Reset()
		if got := runAskSubcommand([]string{"--run", "routine-run", "--question", "continue?", "--no-wait"}, opts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		cfg, err := buildConfig(opts)
		if err != nil {
			t.Fatal(err)
		}
		run, err := store.New(cfg, nil).LoadRun("routine-run")
		if err != nil {
			t.Fatal(err)
		}
		if len(run.Questions) != 1 || run.Questions[0].AdminOnly {
			t.Fatalf("routine questions = %+v, want AdminOnly=false", run.Questions)
		}
	})

	t.Run("wait skips operator and supervisor answers until an admin answers", func(t *testing.T) {
		oldSleep, oldClock, oldMonotonic := questionSleep, questionClock, questionMonotonic
		t.Cleanup(func() { questionSleep, questionClock, questionMonotonic = oldSleep, oldClock, oldMonotonic })
		questionClock = func() time.Time { return time.Unix(0, 0).UTC() }
		questionMonotonic = func() time.Duration { return 0 }

		type injected struct {
			actor, role, answer string
		}
		steps := []injected{
			{"oidc:ada", "operator", "operator-yes"},
			{"supervisor/s1", events.RoleSupervisor, "supervisor-yes"},
			{"oidc:boss", events.RoleAdmin, "admin-yes"},
		}
		sleeps := 0
		questionSleep = func(time.Duration) {
			if sleeps >= len(steps) {
				t.Fatalf("slept %d times, want at most %d", sleeps+1, len(steps))
			}
			step := steps[sleeps]
			sleeps++
			cfg, err := buildConfig(opts)
			if err != nil {
				t.Fatal(err)
			}
			jpath := store.New(cfg, nil).JournalPath("wait-admin-run")
			run, err := store.New(cfg, nil).LoadRun("wait-admin-run")
			if err != nil || len(run.Questions) == 0 {
				t.Fatalf("LoadRun = %+v, %v", run.Questions, err)
			}
			if err := worker.AnswerBy(jpath, "wait-admin-run", run.Questions[0].ID, step.answer, events.ActorHuman, step.actor, step.role, questionClock); err != nil {
				t.Fatal(err)
			}
		}

		var stdout, stderr bytes.Buffer
		if got := runAskSubcommand([]string{"--run", "wait-admin-run", "--question", "deploy?", "--admin-only", "--timeout", "3"}, opts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		if sleeps != len(steps) || stdout.String() != "admin-yes\n" || stderr.Len() != 0 {
			t.Fatalf("sleeps=%d stdout=%q stderr=%q, want %d sleeps and admin-yes", sleeps, stdout.String(), stderr.String(), len(steps))
		}
	})
}

func sortedStringKeys(record map[string]string) []string {
	keys := make([]string, 0, len(record))
	for key := range record {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func TestAskTimeoutZeroAndAbsentAnswerUseInjectedTime(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	opts := questionOptions(repo)
	t.Setenv("LOTAN_RUN", "run")
	oldSleep, oldClock, oldMonotonic := questionSleep, questionClock, questionMonotonic
	t.Cleanup(func() { questionSleep, questionClock, questionMonotonic = oldSleep, oldClock, oldMonotonic })
	questionClock = func() time.Time { return time.Unix(0, 0).UTC() }

	t.Run("explicit zero expires before sleep", func(t *testing.T) {
		questionSleep = func(time.Duration) { t.Fatal("zero timeout slept") }
		questionMonotonic = func() time.Duration { return 0 }
		var stdout, stderr bytes.Buffer
		if got := runAskSubcommand([]string{"--question", "?", "--timeout", "0"}, opts, &stdout, &stderr); got != exitError {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		if !strings.Contains(stderr.String(), "within 0.0s") {
			t.Fatalf("timeout diagnostic = %q", stderr.String())
		}
	})

	t.Run("positive timeout waits until fake sleep injects an answer", func(t *testing.T) {
		var sleeps []time.Duration
		questionMonotonic = func() time.Duration { return 0 }
		questionSleep = func(duration time.Duration) {
			sleeps = append(sleeps, duration)
			if len(sleeps) != 1 {
				t.Fatalf("positive timeout slept %d times after an injected answer", len(sleeps))
			}
			record := rawQuestionEvent(t, opts, "positive-run")
			if got, want := rawString(t, record, "ts"), "1970-01-01T00:00:00+00:00"; got != want {
				t.Fatalf("question timestamp = %q, want %q", got, want)
			}
			cfg, err := buildConfig(opts)
			if err != nil {
				t.Fatal(err)
			}
			if err := worker.Answer(store.New(cfg, nil).JournalPath("positive-run"), "positive-run", lastQuestionID(t, opts, "positive-run"), "answered", events.ActorHuman, questionClock); err != nil {
				t.Fatal(err)
			}
		}
		var stdout, stderr bytes.Buffer
		if got := runAskSubcommand([]string{"--run", "positive-run", "--question", "wait for injected answer", "--timeout", "3"}, opts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		if !slices.Equal(sleeps, []time.Duration{2 * time.Second}) || stdout.String() != "answered\n" || stderr.Len() != 0 {
			t.Fatalf("sleeps=%v stdout=%q stderr=%q", sleeps, stdout.String(), stderr.String())
		}
	})

	t.Run("absent timeout waits until fake sleep injects an answer", func(t *testing.T) {
		sleeps := 0
		questionMonotonic = func() time.Duration { return 0 }
		questionSleep = func(time.Duration) {
			sleeps++
			if sleeps != 1 {
				t.Fatalf("absent timeout slept %d times after an injected answer", sleeps)
			}
			cfg, err := buildConfig(opts)
			if err != nil {
				t.Fatal(err)
			}
			if err := worker.Answer(store.New(cfg, nil).JournalPath("absent-run"), "absent-run", lastQuestionID(t, opts, "absent-run"), "answered", events.ActorHuman, questionClock); err != nil {
				t.Fatal(err)
			}
		}
		var stdout, stderr bytes.Buffer
		if got := runAskSubcommand([]string{"--run", "absent-run", "--question", "wait for injected answer"}, opts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		if sleeps != 1 || stdout.String() != "answered\n" || stderr.Len() != 0 {
			t.Fatalf("sleeps=%d stdout=%q stderr=%q", sleeps, stdout.String(), stderr.String())
		}
	})

	for _, timeout := range []string{"NaN", "+Inf", "1e300"} {
		t.Run(timeout+" waits until fake sleep injects an answer", func(t *testing.T) {
			runID := "far-future-" + strings.ToLower(strings.TrimPrefix(timeout, "+"))
			sleeps := 0
			questionMonotonic = func() time.Duration { return 0 }
			questionSleep = func(time.Duration) {
				sleeps++
				if sleeps != 1 {
					t.Fatalf("%s timeout slept %d times after an injected answer", timeout, sleeps)
				}
				cfg, err := buildConfig(opts)
				if err != nil {
					t.Fatal(err)
				}
				if err := worker.Answer(store.New(cfg, nil).JournalPath(runID), runID, lastQuestionID(t, opts, runID), "answered", events.ActorHuman, questionClock); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer
			if got := runAskSubcommand([]string{"--run", runID, "--question", "wait for injected answer", "--timeout", timeout}, opts, &stdout, &stderr); got != exitOK {
				t.Fatalf("code=%d stderr=%s", got, stderr.String())
			}
			if sleeps != 1 || stdout.String() != "answered\n" || stderr.Len() != 0 {
				t.Fatalf("sleeps=%d stdout=%q stderr=%q", sleeps, stdout.String(), stderr.String())
			}
		})
	}
}

// requireNoStateWritten fails when stateDir exists and holds any entry.
func requireNoStateWritten(t *testing.T, stateDir string) {
	t.Helper()
	if _, err := os.Stat(stateDir); err != nil {
		return
	}
	entries, _ := os.ReadDir(stateDir)
	if len(entries) != 0 {
		t.Fatalf("refusal wrote state: %v", entries)
	}
}

// TestQuestionArgvGridOnPflag pins the pflag-era argv behaviour of ask and
// answer: residue (including the bare `--` marker), undeclared options,
// help, required-before-residue and missing/invalid values. Every ask row
// carries --no-wait so nothing blocks.
func TestQuestionArgvGridOnPflag(t *testing.T) {
	isolateEnvironment(t)
	askV := []string{"--run", "tevel-a1", "--question", "q", "--no-wait"}
	answerV := []string{"--run", "tevel-a1", "--answer", "a"}
	with := func(base []string, extra ...string) []string {
		return append(append([]string{}, base...), extra...)
	}
	for _, tc := range []struct {
		name   string
		ask    bool
		argv   []string
		code   int
		stderr string // substring; "" for none
		stdout bool
	}{
		{"ask marker", true, with(askV, "--"), exitUsage, "unrecognized arguments: --\n", false},
		{"ask marker extra", true, with(askV, "--", "extra"), exitUsage, "unrecognized arguments: -- extra", false},
		{"ask leading extra", true, append([]string{"extra"}, askV...), exitUsage, "unrecognized arguments: extra", false},
		{"ask undeclared", true, with(askV, "--nope"), exitUsage, "unrecognized arguments: --nope", false},
		{"ask help", true, with(askV, "-h"), exitOK, "", true},
		{"ask required beats residue", true, []string{"--run", "tevel-a1", "--no-wait", "extra"}, exitUsage, "the required flag --question was not provided", false},
		{"ask required only", true, []string{"--run", "tevel-a1", "--no-wait"}, exitUsage, "the required flag --question was not provided", false},
		{"ask missing value", true, []string{"--run", "tevel-a1", "--no-wait", "--question"}, exitUsage, "argument --question: expected one argument", false},
		{"ask bad timeout", true, with(askV, "--timeout", "x"), exitUsage, `invalid argument "x" for "--timeout" flag`, false},
		{"answer marker", false, with(answerV, "--"), exitUsage, "unrecognized arguments: --\n", false},
		{"answer marker extra", false, with(answerV, "--", "extra"), exitUsage, "unrecognized arguments: -- extra", false},
		{"answer leading extra", false, append([]string{"extra"}, answerV...), exitUsage, "unrecognized arguments: extra", false},
		{"answer undeclared", false, with(answerV, "--nope"), exitUsage, "unrecognized arguments: --nope", false},
		{"answer help", false, with(answerV, "-h"), exitOK, "", true},
		{"answer required only", false, []string{"--run", "tevel-a1"}, exitUsage, "the required flag --answer was not provided", false},
		{"answer required beats residue", false, []string{"--run", "tevel-a1", "extra"}, exitUsage, "the required flag --answer was not provided", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := questionOptions(t.TempDir())
			var stdout, stderr bytes.Buffer
			var got int
			if tc.ask {
				got = runAskSubcommand(tc.argv, opts, &stdout, &stderr)
			} else {
				got = runAnswerSubcommand(tc.argv, opts, &stdout, &stderr)
			}
			if got != tc.code {
				t.Fatalf("code = %d, want %d; stderr=%q", got, tc.code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.stderr) {
				t.Fatalf("stderr = %q, want substring %q", stderr.String(), tc.stderr)
			}
			if (stdout.Len() != 0) != tc.stdout {
				t.Fatalf("stdout = %q, want output=%t", stdout.String(), tc.stdout)
			}
			// The command's OWN usage text, not the sibling's: a swapped
			// askUsage/answerUsage call site would pass a bare "usage:" check.
			var wantUsage bytes.Buffer
			if tc.ask {
				askUsage(&wantUsage)
			} else {
				answerUsage(&wantUsage)
			}
			if tc.code == exitUsage && !strings.HasSuffix(stderr.String(), wantUsage.String()) {
				t.Fatalf("stderr = %q, want it to end with the command's usage %q", stderr.String(), wantUsage.String())
			}
			if tc.code == exitOK {
				if stdout.String() != wantUsage.String() {
					t.Fatalf("help stdout = %q, want exactly %q", stdout.String(), wantUsage.String())
				}
				if stderr.Len() != 0 {
					t.Fatalf("help wrote stderr: %q", stderr.String())
				}
			}
			// Nothing journalled on a refusal.
			if tc.code == exitUsage {
				requireNoStateWritten(t, opts.stateDir)
			}
		})
	}
}
