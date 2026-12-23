package events

import "testing"

// requireKnown fails for every name the journal vocabulary does not register.
func requireKnown(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		if !IsKnownEvent(name) {
			t.Errorf("IsKnownEvent(%q) = false, want a registered event", name)
		}
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Research request events
func TestResearchRequestEventsAreKnownWithTheirWireNamesAndKeys(t *testing.T) {
	for got, want := range map[string]string{
		ResearchRequested:      "research.requested",
		ResearchDispatched:     "research.dispatched",
		ResearchWithdrawn:      "research.withdrawn",
		ResearchBeadKey:        "bead",
		ResearchTitleKey:       "title",
		ResearchDomainKey:      "domain",
		ResearchRequestedByKey: "requested_by",
		ResearchRunKey:         "run",
		ResearchReasonKey:      "reason",
	} {
		if got != want {
			t.Errorf("constant = %q, want %q", got, want)
		}
	}
	requireKnown(t, ResearchRequested, ResearchDispatched, ResearchWithdrawn)
	for _, name := range []string{ResearchRequested, ResearchDispatched, ResearchWithdrawn} {
		if !contains(KnownEvents(), name) {
			t.Errorf("KnownEvents() lacks %q", name)
		}
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Worker sandbox event
func TestWorkerSandboxIsAKnownWorkerEvent(t *testing.T) {
	if WorkerSandbox != "worker.sandbox" {
		t.Fatalf("WorkerSandbox = %q, want worker.sandbox", WorkerSandbox)
	}
	requireKnown(t, WorkerSandbox)
	if !IsWorkerEvent(WorkerSandbox) {
		t.Error("IsWorkerEvent(worker.sandbox) = false, want true: the wrapper writes it as actor worker")
	}
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#API budget and backoff events
func TestAPIBudgetAndBackoffEventsAreKnown(t *testing.T) {
	requireKnown(t, BudgetWarn, BudgetExceeded, UsageAPIBackoff)
	for got, want := range map[string]string{
		BudgetWarn: "budget.warn", BudgetExceeded: "budget.exceeded", UsageAPIBackoff: "usage.api_backoff",
	} {
		if got != want {
			t.Errorf("wire name = %q, want %q", got, want)
		}
	}
}

func contains(list []string, name string) bool {
	for _, item := range list {
		if item == name {
			return true
		}
	}
	return false
}
