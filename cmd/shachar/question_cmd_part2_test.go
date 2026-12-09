package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/store"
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
	t.Setenv("TEVEL_SCHEDULER_RUN", "worker-run")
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
	t.Setenv("TEVEL_SCHEDULER_RUN", "worker-run")
	var stdout, stderr bytes.Buffer
	if got := runAnswerSubcommand([]string{"--answer", "x"}, questionOptions(t.TempDir()), &stdout, &stderr); got != exitError {
		t.Fatalf("code=%d stderr=%s", got, stderr.String())
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), config.SchedulerRunID+": no unanswered question") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}
