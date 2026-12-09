package model

import "testing"

// TestQuestionPending pins that pending means a nil Answer, not an empty one.
func TestQuestionPending(t *testing.T) {
	if !(Question{ID: "q1"}.Pending()) {
		t.Error("a question with a nil Answer must be pending")
	}
	if (Question{ID: "q1", Answer: strp("yes")}).Pending() {
		t.Error("an answered question must not be pending")
	}
	if (Question{ID: "q1", Answer: strp("")}).Pending() {
		t.Error("ANSWERED WITH THE EMPTY STRING is answered: the fold reads it with " +
			"`_str(data, \"answer\", \"\")`, so a pointer to \"\" is a real answer. " +
			"Testing emptiness instead leaves the question waiting forever.")
	}
}

// TestPullRequestMerged pins that only PrMerged counts.
func TestPullRequestMerged(t *testing.T) {
	for _, state := range []PrState{PrOpen, PrClosed, ""} {
		if (PullRequest{State: state}).Merged() {
			t.Errorf("PullRequest{State: %q}.Merged() = true, want false", state)
		}
	}
	if !(PullRequest{State: PrMerged}).Merged() {
		t.Error("PullRequest{State: PrMerged}.Merged() = false, want true")
	}
}

// TestPullRequestAwaitingHuman walks the whole matrix. The two rows that carry a
// reason are the ones an "is CI green?" shortcut would get wrong.
func TestPullRequestAwaitingHuman(t *testing.T) {
	for _, tc := range []struct {
		name string
		pr   PullRequest
		want bool
		why  string
	}{
		{name: "draft", pr: PullRequest{State: PrOpen, CI: CiSuccess, IsDraft: true}, want: false,
			why: "a draft is not waiting on anybody, however green its checks"},
		{name: "merged", pr: PullRequest{State: PrMerged, CI: CiSuccess}, want: false},
		{name: "closed", pr: PullRequest{State: PrClosed, CI: CiSuccess}, want: false},

		{
			name: "open + CHANGES_REQUESTED even with CI failing",
			pr:   PullRequest{State: PrOpen, CI: CiFailure, ReviewDecision: "CHANGES_REQUESTED"},
			want: true,
			why:  "the human has already spoken, so the review decision outranks CI entirely",
		},
		{
			name: "open + CHANGES_REQUESTED with CI pending",
			pr:   PullRequest{State: PrOpen, CI: CiPending, ReviewDecision: "CHANGES_REQUESTED"},
			want: true,
		},
		{name: "open + CI success", pr: PullRequest{State: PrOpen, CI: CiSuccess}, want: true},
		{name: "open + CI pending", pr: PullRequest{State: PrOpen, CI: CiPending}, want: false,
			why: "churning checks are not a person"},
		{name: "open + CI failure", pr: PullRequest{State: PrOpen, CI: CiFailure}, want: false},
		{name: "open + CI unknown", pr: PullRequest{State: PrOpen, CI: CiUnknown}, want: false},
		{
			name: "open + APPROVED but CI pending", pr: PullRequest{State: PrOpen, CI: CiPending, ReviewDecision: "APPROVED"},
			want: false,
			why:  "only CHANGES_REQUESTED short-circuits; every other decision falls through to CI",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.pr.AwaitingHuman(); got != tc.want {
				t.Fatalf("%#v.AwaitingHuman() = %t, want %t%s", tc.pr, got, tc.want, modelWhy(tc.why))
			}
		})
	}
}

// TestSchedulerHealthFailing pins that the presence of a timestamp is the whole
// flag — which is what lets Board.HealthFor read a missing entry as healthy.
func TestSchedulerHealthFailing(t *testing.T) {
	if (SchedulerHealth{}).Failing() {
		t.Error("a zero SchedulerHealth must not be failing")
	}
	if (SchedulerHealth{Error: "boom"}).Failing() {
		t.Error("an error with no FailingSince is not an open episode: " +
			"only FailingSince opens one")
	}
	if !(SchedulerHealth{FailingSince: "2026-07-28T12:00:00Z"}).Failing() {
		t.Error("a FailingSince must read as failing")
	}
}
