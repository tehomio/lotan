package beads

import (
	"errors"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

func TestListCommentsArgvAndDecode(t *testing.T) {
	const out = `[{"id":"6f1c","issue_id":"-x","author":"Ann","text":"hello","created_at":"2026-01-02T03:04:05Z"}]`
	var calls [][]string
	runner := stubRunner(func(argv []string, opts process.Options) (process.CommandResult, error) {
		calls = append(calls, argv)
		return process.CommandResult{Argv: argv, Stdout: out}, nil
	})
	got, err := NewCLI(runner, "").ListComments("-x")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	want := []Comment{{ID: "6f1c", IssueID: "-x", Author: "Ann", Text: "hello", CreatedAt: "2026-01-02T03:04:05Z"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("comments = %+v, want %+v", got, want)
	}
	if wantCalls := [][]string{{"bd", "comments", "--json", "--", "-x"}}; !reflect.DeepEqual(calls, wantCalls) {
		t.Errorf("Calls = %v, want %v", calls, wantCalls)
	}
}

func TestListCommentsEmptyAndMalformed(t *testing.T) {
	for _, tc := range []struct {
		name, stdout string
		wantErr      bool
	}{
		{"empty output", "", false},
		{"empty array", "[]", false},
		{"null", "null", false},
		{"not json", "oops", true},
		{"object not array", `{"id":"x"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := stubRunner(func(argv []string, _ process.Options) (process.CommandResult, error) {
				return process.CommandResult{Argv: argv, Stdout: tc.stdout}, nil
			})
			got, err := NewCLI(runner, "").ListComments("tevel-a1")
			if tc.wantErr {
				if !errors.Is(err, errs.ErrBeads) {
					t.Fatalf("err = %v, want errs.ErrBeads", err)
				}
				return
			}
			if err != nil || got == nil || len(got) != 0 {
				t.Errorf("got %v, %v; want empty non-nil slice", got, err)
			}
		})
	}
}

func TestSetMetadataKeyArgv(t *testing.T) {
	runner := &process.RecordingRunner{}
	if err := NewCLI(runner, "").SetMetadataKey("-x", "eval_budget_usd", "40.5"); err != nil {
		t.Fatalf("err = %v", err)
	}
	want := [][]string{{"bd", "update", "--set-metadata=eval_budget_usd=40.5", "--", "-x"}}
	if !reflect.DeepEqual(runner.Calls, want) {
		t.Errorf("Calls = %v, want %v", runner.Calls, want)
	}
	for _, tc := range []struct{ id, key string }{
		{"", "eval_budget_usd"},
		{"x", ""},
		{"x", "a=b"},
		{"x", "a\nb"},
	} {
		if err := NewCLI(runner, "").SetMetadataKey(tc.id, tc.key, "v"); !errors.Is(err, errs.ErrBeads) {
			t.Errorf("SetMetadataKey(%q, %q) err = %v, want errs.ErrBeads", tc.id, tc.key, err)
		}
	}
	if len(runner.Calls) != 1 {
		t.Errorf("a bad key reached bd: %v", runner.Calls)
	}
}
