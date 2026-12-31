package telemetry_test

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/telemetry"
)

type tokensVectors struct {
	Samples map[string]string `json:"samples"`
	SpanIDs []struct {
		TraceID  string `json:"trace_id"`
		Identity string `json:"identity"`
		SpanID   string `json:"span_id"`
	} `json:"span_ids"`
	Details []struct {
		Detail string             `json:"detail"`
		Tokens map[string]*string `json:"tokens"`
	} `json:"details"`
	SafeTokens []struct {
		Token string `json:"token"`
		OK    bool   `json:"ok"`
	} `json:"safe_tokens"`
	Preamble []struct {
		Form   string `json:"form"`
		Detail string `json:"detail"`
	} `json:"preamble_details"`
	Positions []struct {
		Form   string             `json:"form"`
		Line   string             `json:"line"`
		Phase  string             `json:"phase"`
		Tokens map[string]*string `json:"tokens"`
	} `json:"position_lines"`
}

var tokensKeys = []string{"step", "mol", "arm", "parent", "domain", "bead", "outcome"}

func tokensParseDetail(detail string) map[string]*string {
	out := map[string]*string{}
	for _, k := range tokensKeys {
		out[k] = nil
	}
	for _, f := range strings.Fields(detail) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		if _, known := out[k]; !known {
			continue
		}
		if s, ok := telemetry.SafeToken(v); ok {
			out[k] = &s
		}
	}
	return out
}

func TestContractVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/contract-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v tokensVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.SpanIDs) < 8 {
		t.Fatalf("span_ids = %d entries, want >= 8", len(v.SpanIDs))
	}
	for _, e := range v.SpanIDs {
		tid, err := trace.TraceIDFromHex(e.TraceID)
		if err != nil {
			t.Fatalf("trace id %q: %v", e.TraceID, err)
		}
		if got := telemetry.DeriveSpanID(tid, e.Identity).String(); got != e.SpanID {
			t.Errorf("DeriveSpanID(%s,%q) = %s, want %s", e.TraceID, e.Identity, got, e.SpanID)
		}
	}
	for _, e := range v.SafeTokens {
		got, ok := telemetry.SafeToken(e.Token)
		if ok != e.OK {
			t.Errorf("SafeToken(%q) ok = %v, want %v", e.Token, ok, e.OK)
		}
		if ok && got != e.Token {
			t.Errorf("SafeToken(%q) = %q", e.Token, got)
		}
		if !ok && got != "" {
			t.Errorf("SafeToken(%q) rejected but returned %q", e.Token, got)
		}
	}
	t.Run("fixture is self-consistent", func(t *testing.T) {
		check := func(label string, detail string, tokens map[string]*string) {
			if len(tokens) != len(tokensKeys) {
				t.Errorf("%s: %d token keys, want %d", label, len(tokens), len(tokensKeys))
			}
			for _, k := range tokensKeys {
				val, present := tokens[k]
				if !present {
					t.Errorf("%s: missing key %q", label, k)
					continue
				}
				if val != nil {
					if _, ok := telemetry.SafeToken(*val); !ok {
						t.Errorf("%s: %s=%q fails SafeToken", label, k, *val)
					}
				}
			}
			if got := tokensParseDetail(detail); !reflect.DeepEqual(got, tokens) {
				t.Errorf("%s: parser mismatch for %q", label, detail)
			}
		}
		for _, d := range v.Details {
			check("details", d.Detail, d.Tokens)
		}
		if len(v.Details) < 9 {
			t.Errorf("details = %d entries, want >= 9", len(v.Details))
		}
		var emptyParent, emptyDomain, missingArm, unknownKey, outcome, unsafeTok bool
		for _, d := range v.Details {
			for _, f := range strings.Fields(d.Detail) {
				k, val, ok := strings.Cut(f, "=")
				if !ok {
					continue
				}
				known := false
				for _, kk := range tokensKeys {
					known = known || kk == k
				}
				switch {
				case !known:
					unknownKey = true
				case val == "" && k == "parent":
					emptyParent = true
				case val == "" && k == "domain":
					emptyDomain = true
				case val != "" && k == "outcome" && d.Tokens["outcome"] != nil:
					outcome = true
				}
				if known && val != "" {
					if _, safe := telemetry.SafeToken(val); !safe {
						unsafeTok = true
					}
				}
			}
			if !strings.Contains(d.Detail, "arm=") {
				missingArm = true
			}
		}
		for name, seen := range map[string]bool{
			"empty parent=": emptyParent, "empty domain=": emptyDomain, "missing arm": missingArm,
			"unknown key": unknownKey, "outcome token": outcome, "SafeToken-failing token": unsafeTok,
		} {
			if !seen {
				t.Errorf("fixture lacks a details case: %s", name)
			}
		}
		prefixes := map[string]bool{}
		for _, e := range v.SpanIDs {
			switch {
			case e.Identity == "run":
				prefixes["run"] = true
			case strings.HasPrefix(e.Identity, "worker:"):
				prefixes["worker:"] = true
			case strings.HasPrefix(e.Identity, "step:"):
				prefixes["step:"] = true
			case strings.HasPrefix(e.Identity, "workflow:"):
				prefixes["workflow:"] = true
			}
		}
		if len(prefixes) != 4 {
			t.Errorf("span_ids identity prefixes = %v, want run, worker:, step:, workflow:", prefixes)
		}
		forms := map[string]string{}
		for _, p := range v.Preamble {
			forms[p.Form] = p.Detail
		}
		if len(v.Preamble) != 4 || len(forms) != 4 {
			t.Fatalf("preamble_details = %d entries / %d forms, want 4", len(v.Preamble), len(forms))
		}
		for _, f := range []string{"standalone_top", "standalone_nested", "arm", "end_superseded"} {
			if _, ok := forms[f]; !ok {
				t.Errorf("missing preamble form %q", f)
			}
		}
		phase := regexp.MustCompile(`^[a-z][a-z0-9-]*\.[a-z][a-z0-9-]*$`)
		if len(v.Positions) != 4 {
			t.Fatalf("position_lines = %d, want 4", len(v.Positions))
		}
		for _, p := range v.Positions {
			detail, ok := forms[p.Form]
			if !ok {
				t.Errorf("position form %q has no preamble", p.Form)
				continue
			}
			if p.Line != p.Phase+" "+detail {
				t.Errorf("%s: line %q != phase+detail", p.Form, p.Line)
			}
			if !phase.MatchString(p.Phase) {
				t.Errorf("%s: phase %q violates grammar", p.Form, p.Phase)
			}
			check("position "+p.Form, detail, p.Tokens)
		}
	})
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Typed journal derivations are bounded (R11)
func TestTypedDerivationsAreBounded(t *testing.T) {
	long, ok := strings.Repeat("a", 129), strings.Repeat("a", 128)
	strKeys := []string{"persona", "provider", "request_model", "response_model", "effort", "harness_name", "harness_version"}
	over, under := map[string]any{}, map[string]any{}
	for _, k := range strKeys {
		over[k], under[k] = long, ok
	}
	get := func(u telemetry.WorkerUsage) []string {
		return []string{u.Persona, u.Provider, u.RequestModel, u.ResponseModel, u.Effort, u.HarnessName, u.HarnessVersion}
	}
	u, _ := telemetry.ParseWorkerUsage(over)
	for i, s := range get(u) {
		if s != "" {
			t.Errorf("129-byte %s kept", strKeys[i])
		}
	}
	u, _ = telemetry.ParseWorkerUsage(under)
	for i, s := range get(u) {
		if s != ok {
			t.Errorf("128-byte %s dropped", strKeys[i])
		}
	}
	u, _ = telemetry.ParseWorkerUsage(map[string]any{"subagents": []any{
		map[string]any{"workflow": long, "step": long, "arm": long, "persona": long, "count": 3},
	}})
	if len(u.Subagents) != 1 {
		t.Fatalf("subagents = %d", len(u.Subagents))
	}
	s := u.Subagents[0]
	if s.Workflow != "" || s.Step != "" || s.Arm != "" || s.Persona != "" {
		t.Errorf("over-long subagent strings kept: %+v", s)
	}
	if s.Count == nil || *s.Count != 3 {
		t.Errorf("count = %v, want 3", s.Count)
	}

	if _, ok := telemetry.TokenAttr(telemetry.AttrStepBead, "Tevel-Mol-AB1CD"); ok {
		t.Error("bad bead produced an attribute")
	}
	if _, ok := telemetry.TokenAttr(telemetry.AttrStepArm, "pkg/../x"); ok {
		t.Error("bad arm produced an attribute")
	}
	kv, good := telemetry.TokenAttr(telemetry.AttrStepBead, "tevel-t4shj.1")
	if !good || kv.Key != telemetry.AttrStepBead || kv.Value.AsString() != "tevel-t4shj.1" {
		t.Errorf("TokenAttr = %v, %v", kv, good)
	}

	for _, k := range []telemetry.ReleaseKind{telemetry.ReleaseDeadWorker, telemetry.ReleaseThrottleHandoff, telemetry.ReleaseSpawnFailed} {
		if !k.Valid() {
			t.Errorf("ReleaseKind %q invalid", k)
		}
	}
	for _, r := range []telemetry.RunResult{telemetry.RunFailed, telemetry.RunLost, telemetry.RunReleased, telemetry.RunBlocked, telemetry.RunExhausted, telemetry.RunSuperseded, telemetry.RunLanded, telemetry.RunClosedWithoutPR, telemetry.RunAbandoned} {
		if !r.Valid() {
			t.Errorf("RunResult %q invalid", r)
		}
	}
	for _, o := range []telemetry.WorkflowOutcome{telemetry.WorkflowCompleted, telemetry.WorkflowSuperseded, telemetry.WorkflowBlocked, telemetry.WorkflowExhausted, telemetry.WorkflowAbandoned} {
		if !o.Valid() {
			t.Errorf("WorkflowOutcome %q invalid", o)
		}
	}
	for _, bad := range []string{"", "other", "Completed"} {
		if telemetry.ReleaseKind(bad).Valid() || telemetry.RunResult(bad).Valid() || telemetry.WorkflowOutcome(bad).Valid() {
			t.Errorf("%q should be invalid", bad)
		}
	}
}
