package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/worker"
)

func lastQuestionID(t *testing.T, cfg options, runID string) string {
	t.Helper()
	record := rawQuestionEvent(t, cfg, runID)
	var data map[string]json.RawMessage
	if err := json.Unmarshal(record["data"], &data); err != nil {
		t.Fatal(err)
	}
	return rawString(t, data, "question_id")
}

func TestAnswerUsesNewestPendingPreservesEmptyAndDefaultsToScheduler(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("LOTAN_RUN", "worker-run")
	repo := t.TempDir()
	opts := questionOptions(repo)
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(cfg, nil)
	for _, id := range []string{"old", "new"} {
		if _, err := st.Record(config.SchedulerRunID, events.InputRequested, map[string]any{"question_id": id, "question": "?", "options": []string{}}, events.ActorWorker); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Record(config.SchedulerRunID, events.InputAnswered, map[string]any{"question_id": "old", "answer": "done"}, events.ActorHuman); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if got := runAnswerSubcommand([]string{"--answer", ""}, opts, &stdout, &stderr); got != exitOK {
		t.Fatalf("code=%d stderr=%s", got, stderr.String())
	}
	if stdout.String() != "answered _scheduler/new\n" {
		t.Fatalf("output=%q", stdout.String())
	}
	run, err := st.LoadRun(config.SchedulerRunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Questions[1].Answer == nil || *run.Questions[1].Answer != "" {
		t.Fatalf("empty answer was not recorded as answered: %#v", run.Questions[1])
	}
}

func TestAnswerWithoutPendingQuestionFailsAndIgnoresWorkerEnvironment(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("LOTAN_RUN", "worker-run")
	var stdout, stderr bytes.Buffer
	if got := runAnswerSubcommand([]string{"--answer", "x"}, questionOptions(t.TempDir()), &stdout, &stderr); got != exitError {
		t.Fatalf("code=%d stderr=%s", got, stderr.String())
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), config.SchedulerRunID+": no unanswered question") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func rawJournalLines(t *testing.T, opts options, runID string) []map[string]json.RawMessage {
	t.Helper()
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(store.New(cfg, nil).JournalPath(runID))
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]json.RawMessage
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode journal line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func TestAnswerInSupervisorRuntimeStampsRoleAndRefusesAdminOnly(t *testing.T) {
	t.Run("routine question in supervisor runtime records supervisor role and actor", func(t *testing.T) {
		isolateEnvironment(t)
		t.Setenv(supervisorrun.EnvSupervisorRuntime, "1")
		t.Setenv(supervisor.EnvSupervisorID, "sup-local")
		opts := questionOptions(t.TempDir())
		cfg, err := buildConfig(opts)
		if err != nil {
			t.Fatal(err)
		}
		st := store.New(cfg, nil)
		qid, err := worker.Ask(st.JournalPath("run-1"), "run-1", "continue?", events.ActorWorker, []string{"yes", "no"}, nil)
		if err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		if got := runAnswerSubcommand([]string{"--run", "run-1", "--question-id", qid, "--answer", "yes"}, opts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		lines := rawJournalLines(t, opts, "run-1")
		if len(lines) != 2 {
			t.Fatalf("journal lines = %d, want 2", len(lines))
		}
		var data map[string]json.RawMessage
		if err := json.Unmarshal(lines[1]["data"], &data); err != nil {
			t.Fatal(err)
		}
		if got := rawString(t, data, events.InputAnsweredRoleKey); got != events.RoleSupervisor {
			t.Fatalf("role = %q, want %q", got, events.RoleSupervisor)
		}
		if got := rawString(t, data, events.InputAnsweredByKey); got != "supervisor/sup-local" {
			t.Fatalf("answered_by = %q, want %q", got, "supervisor/sup-local")
		}
	})

	t.Run("admin-only question in supervisor runtime is refused with zero journal write", func(t *testing.T) {
		isolateEnvironment(t)
		t.Setenv(supervisorrun.EnvSupervisorRuntime, "1")
		t.Setenv(supervisor.EnvSupervisorID, "sup-local")
		opts := questionOptions(t.TempDir())
		cfg, err := buildConfig(opts)
		if err != nil {
			t.Fatal(err)
		}
		st := store.New(cfg, nil)
		qid, err := worker.AskAdminOnly(st.JournalPath("run-admin"), "run-admin", "deploy?", events.ActorWorker, []string{"yes", "no"}, nil)
		if err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name string
			argv []string
		}{
			{"implicit newest", []string{"--run", "run-admin", "--answer", "yes"}},
			{"explicit question id", []string{"--run", "run-admin", "--question-id", qid, "--answer", "yes"}},
			{"unknown question id", []string{"--run", "run-admin", "--question-id", "q-unknown", "--answer", "yes"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				if got := runAnswerSubcommand(tc.argv, opts, &stdout, &stderr); got != exitError {
					t.Fatalf("code=%d stdout=%q stderr=%q, want exit %d", got, stdout.String(), stderr.String(), exitError)
				}
				if lines := rawJournalLines(t, opts, "run-admin"); len(lines) != 1 {
					t.Fatalf("journal lines = %d, want 1 (zero writes on refusal)", len(lines))
				}
			})
		}
	})

	t.Run("outside supervisor runtime admin-only question succeeds with no role", func(t *testing.T) {
		isolateEnvironment(t)
		t.Setenv(supervisorrun.EnvSupervisorRuntime, "")
		opts := questionOptions(t.TempDir())
		cfg, err := buildConfig(opts)
		if err != nil {
			t.Fatal(err)
		}
		st := store.New(cfg, nil)
		qid, err := worker.AskAdminOnly(st.JournalPath("run-local-admin"), "run-local-admin", "deploy?", events.ActorWorker, []string{"yes", "no"}, nil)
		if err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		if got := runAnswerSubcommand([]string{"--run", "run-local-admin", "--question-id", qid, "--answer", "yes"}, opts, &stdout, &stderr); got != exitOK {
			t.Fatalf("code=%d stderr=%s", got, stderr.String())
		}
		lines := rawJournalLines(t, opts, "run-local-admin")
		if len(lines) != 2 {
			t.Fatalf("journal lines = %d, want 2", len(lines))
		}
		var data map[string]json.RawMessage
		if err := json.Unmarshal(lines[1]["data"], &data); err != nil {
			t.Fatal(err)
		}
		if _, hasRole := data[events.InputAnsweredRoleKey]; hasRole {
			t.Fatalf("local answer unexpectedly recorded role: %s", data[events.InputAnsweredRoleKey])
		}
	})
}
