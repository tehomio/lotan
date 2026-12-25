package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/supervisorrun"
)

// TestSupervisorEscalationRecordUpdateResolve drives the store-writing verbs
// through the real command entry point against a private HOME.
func TestSupervisorEscalationRecordUpdateResolve(t *testing.T) {
	t.Setenv("HOME", fitHome(t))

	code, out, errOut := runCapture(t, "supervisor", "escalation", "record", "--kind", "non-transient-exhaustion",
		"--flow", "unblock", "--target", "lotan-1", "--summary", "stuck", "--json")
	if code != exitOK {
		t.Fatalf("record = %d stderr=%q", code, errOut)
	}
	var created struct {
		Schema, Verb string
		Created      bool
		Escalation   struct{ ID string }
	}
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("record JSON: %v (%q)", err, out)
	}
	if created.Schema != "lotan.supervisor.escalation/v1" || created.Verb != "record" || !created.Created {
		t.Fatalf("record document = %+v", created)
	}
	id := created.Escalation.ID

	if code, out, errOut := runCapture(t, "supervisor", "escalation", "record", "--kind", "non-transient-exhaustion",
		"--flow", "unblock", "--target", "lotan-1", "--summary", "stuck again"); code != exitOK || out != "updated "+id+"\n" || errOut != "" {
		t.Fatalf("second record = %d out=%q stderr=%q, want updated %s", code, out, errOut, id)
	}

	if code, out, _ := runCapture(t, "supervisor", "escalation", "list"); code != exitOK || !strings.Contains(out, id+"  unblock/non-transient-exhaustion  lotan-1  stuck") {
		t.Fatalf("list text = %d %q, want flow/kind rendering", code, out)
	}

	if code, out, errOut := runCapture(t, "supervisor", "escalation", "update", "--diagnosis", "root cause", "--action", "clear-exhausted", id); code != exitOK || out != "updated "+id+"\n" {
		t.Fatalf("update = %d out=%q stderr=%q", code, out, errOut)
	}
	code, out, _ = runCapture(t, "supervisor", "escalation", "list", "--json")
	if code != exitOK || !strings.Contains(out, `"diagnosis": "root cause"`) || !strings.Contains(out, `"suggested_action": "clear-exhausted"`) {
		t.Fatalf("list after update = %d %q", code, out)
	}

	if code, out, _ := runCapture(t, "supervisor", "escalation", "resolve", id); code != exitOK || out != "resolved "+id+"\n" {
		t.Fatalf("resolve = %d out=%q", code, out)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--json"); code != exitOK || !strings.Contains(out, `"escalations": []`) {
		t.Fatalf("list after resolve = %d %q, want empty array", code, out)
	}
}

// TestSupervisorEscalationRefusals pins the exit codes and wording: usage
// errors exit 2 with a usage synopsis on stderr; an id that is not open is
// named on stderr. -h prints usage to stdout and exits 0.
func TestSupervisorEscalationRefusals(t *testing.T) {
	t.Setenv("HOME", fitHome(t))

	code, out, errOut := runCapture(t, "supervisor", "escalation", "--help")
	if code != exitOK || !strings.Contains(out, "usage: ") || errOut != "" {
		t.Fatalf("--help = %d out=%q stderr=%q, want usage on stdout and exit 0", code, out, errOut)
	}

	code, out, _ = runCapture(t, "supervisor", "escalation", "record", "--kind", "k", "--summary", "s", "--json")
	if code != exitOK || !strings.Contains(out, `"created": true`) {
		t.Fatalf("record for refusal setup = %d %q", code, out)
	}
	var rec struct{ Escalation struct{ ID string } }
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatalf("record JSON: %v", err)
	}
	id := rec.Escalation.ID
	if code, _, errOut := runCapture(t, "supervisor", "escalation", "resolve", id); code != exitOK {
		t.Fatalf("resolve = %d stderr=%q", code, errOut)
	}

	usageCases := [][]string{
		{"supervisor", "escalation"},
		{"supervisor", "escalation", "bogus"},
		{"supervisor", "escalation", "record", "--kind", "k"},
		{"supervisor", "escalation", "record", "--kind", "k", "--summary", "s", "--action", "nope"},
		{"supervisor", "escalation", "update"},
		{"supervisor", "escalation", "update", "--summary", "x", "--action", "nope", id},
		{"supervisor", "escalation", "update", "--summary", "x", id, "extra"},
		{"supervisor", "escalation", "resolve", id, "extra"},
		{"supervisor", "escalation", "list", "--disposition", "bogus"},
		{"supervisor", "escalation", "park"},
		{"supervisor", "escalation", "unpark"},
		// Over 1 KiB is refused, as the hub's 413, never cut.
		{"supervisor", "escalation", "answer", "--text", strings.Repeat("x", 1025), id},
	}
	for _, argv := range usageCases {
		if code, _, errOut := runCapture(t, argv...); code != exitUsage || !strings.Contains(errOut, "usage:") {
			t.Fatalf("%v = %d stderr=%q, want exit %d with usage:", argv, code, errOut, exitUsage)
		}
	}

	for _, argv := range [][]string{
		{"supervisor", "escalation", "resolve", id},
		{"supervisor", "escalation", "update", "--summary", "x", id},
		{"supervisor", "escalation", "resolve", "esc-000000000000"},
	} {
		if code, _, errOut := runCapture(t, argv...); code != exitError || !strings.Contains(errOut, "is not open") || !strings.Contains(errOut, argv[len(argv)-1]) {
			t.Fatalf("%v = %d stderr=%q, want exit %d naming the id as not open", argv, code, errOut, exitError)
		}
	}
}

// TestSupervisorEscalationParkUnpark drives park, unpark, and list --disposition.
func TestSupervisorEscalationParkUnpark(t *testing.T) {
	t.Setenv("HOME", fitHome(t))

	code, out, errOut := runCapture(t, "supervisor", "escalation", "record", "--kind", "k", "--summary", "s", "--json")
	if code != exitOK {
		t.Fatalf("record = %d stderr=%q", code, errOut)
	}
	var rec struct{ Escalation struct{ ID string } }
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		t.Fatalf("record JSON: %v", err)
	}
	id := rec.Escalation.ID

	if code, out, errOut := runCapture(t, "supervisor", "escalation", "park", "--reason", "waiting", "--resume-condition", "ci green", "--json", id); code != exitOK ||
		!strings.Contains(out, `"schema": "lotan.supervisor.escalation/v1"`) ||
		!strings.Contains(out, `"verb": "park"`) ||
		!strings.Contains(out, `"disposition": "parked"`) ||
		!strings.Contains(out, `"parked_reason": "waiting"`) ||
		!strings.Contains(out, `"resume_condition": "ci green"`) {
		t.Fatalf("park = %d out=%q stderr=%q", code, out, errOut)
	}

	if code, out, _ := runCapture(t, "supervisor", "escalation", "list"); code != exitOK || !strings.Contains(out, id) || !strings.Contains(out, "[parked]") {
		t.Fatalf("list all = %d %q, want [parked] tag", code, out)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--disposition", "needs_decision"); code != exitOK || out != "no open escalations\n" {
		t.Fatalf("list needs_decision = %d %q, want empty", code, out)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--disposition", "parked"); code != exitOK || !strings.Contains(out, id) {
		t.Fatalf("list parked = %d %q, want %s", code, out, id)
	}

	if code, out, errOut := runCapture(t, "supervisor", "escalation", "unpark", id); code != exitOK || out != "unparked "+id+"\n" || errOut != "" {
		t.Fatalf("unpark = %d out=%q stderr=%q", code, out, errOut)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--disposition", "needs_decision"); code != exitOK || !strings.Contains(out, id) || strings.Contains(out, "[parked]") {
		t.Fatalf("list after unpark = %d %q", code, out)
	}
}

// TestSupervisorEscalationTriagingDispositionAndEscalate drives `list
// --disposition triaging` and `update --escalate` over a seeded triaging
// escalation: --escalate promotes it to needs_decision, and is a no-op on one
// that is not triaging.
// @spec-ref: openspec/specs/lotan/cli/spec.md#Local supervisor triage extension and escalation promotion CLI controls
func TestSupervisorEscalationTriagingDispositionAndEscalate(t *testing.T) {
	home := fitHome(t)
	t.Setenv("HOME", home)
	id, _ := seedTriage(t, home, time.Now().Add(time.Minute))

	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--disposition", "triaging"); code != exitOK || !strings.Contains(out, id) || !strings.Contains(out, "[triaging]") {
		t.Fatalf("list triaging = %d %q, want %s tagged [triaging]", code, out, id)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--disposition", "needs_decision"); code != exitOK || out != "no open escalations\n" {
		t.Fatalf("list needs_decision = %d %q, want none while triaging", code, out)
	}

	code, out, errOut := runCapture(t, "supervisor", "escalation", "update", "--escalate", "--json", id)
	if code != exitOK || !strings.Contains(out, `"disposition": "needs_decision"`) {
		t.Fatalf("update --escalate = %d out=%q stderr=%q", code, out, errOut)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--disposition", "triaging"); code != exitOK || out != "no open escalations\n" {
		t.Fatalf("list triaging after escalate = %d %q, want none", code, out)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--disposition", "needs_decision"); code != exitOK || !strings.Contains(out, id) {
		t.Fatalf("list needs_decision after escalate = %d %q, want %s", code, out, id)
	}
	// --escalate belongs to update only, and alone satisfies its "something to update".
	if code, _, errOut := runCapture(t, "supervisor", "escalation", "resolve", "--escalate", id); code != exitUsage || !strings.Contains(errOut, "usage:") {
		t.Fatalf("resolve --escalate = %d stderr=%q, want a usage refusal", code, errOut)
	}
}

// TestSupervisorEscalationSeverityAnswerAndResolveFlags round-trips the
// classification flags, the answer verb, list --severity and resolve
// --reason/--cause-gone through the real command entry point.
func TestSupervisorEscalationSeverityAnswerAndResolveFlags(t *testing.T) {
	t.Setenv("HOME", fitHome(t))
	type escalationDoc struct {
		Escalation struct {
			ID, Severity, Impact, Cause, Disposition, Answer string
			WhatChanged                                      string   `json:"what_changed"`
			CloseReason                                      string   `json:"close_reason"`
			AtRisk                                           []string `json:"at_risk"`
			ConditionRank                                    int      `json:"condition_rank"`
		}
	}
	var doc escalationDoc
	run := func(args ...string) {
		t.Helper()
		code, out, errOut := runCapture(t, append([]string{"supervisor", "escalation"}, append(args, "--json")...)...)
		if code != exitOK {
			t.Fatalf("%v = %d stderr=%q", args, code, errOut)
		}
		doc = escalationDoc{}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("%v JSON: %v (%q)", args, err, out)
		}
	}

	disk := []string{"record", "--kind", "disk-failing", "--repo", "o/r", "--target", "leviathan", "--summary", "disk failing",
		"--at-risk", "redundancy", "--impact", "pool leviathan runs degraded", "--alert-severity", "critical",
		"--condition-rank", "1", "--cause", "alert:truenas|scsi2", "--recommendation", "replace the disk"}
	run(disk...)
	e := doc.Escalation
	if e.Severity != "sev1" || e.Impact != "pool leviathan runs degraded" || e.Cause != "alert:truenas|scsi2" ||
		len(e.AtRisk) != 1 || e.AtRisk[0] != "redundancy" || e.ConditionRank != 1 || e.Disposition != "needs_decision" {
		t.Fatalf("record = %+v", e)
	}
	id := e.ID
	run("record", "--kind", "bump", "--repo", "o/r", "--target", "#12", "--summary", "release stuck", "--at-risk", "release", "--blocking")
	if doc.Escalation.Severity != "sev1" {
		t.Fatalf("release+blocking = %+v, want sev1", doc.Escalation)
	}

	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--severity", "sev1"); code != exitOK || !strings.Contains(out, id) || !strings.Contains(out, "[sev1]") {
		t.Fatalf("list --severity sev1 = %d %q", code, out)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--severity", "sev3"); code != exitOK || out != "no open escalations\n" {
		t.Fatalf("list --severity sev3 = %d %q, want none", code, out)
	}

	run("answer", "--text", "replacement is on the way", "--chore-bead", "c-1", id)
	if doc.Escalation.Disposition != "answered" || doc.Escalation.Answer != "replacement is on the way" {
		t.Fatalf("answer = %+v", doc.Escalation)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--disposition", "answered"); code != exitOK || !strings.Contains(out, id) || !strings.Contains(out, "[answered]") {
		t.Fatalf("list --disposition answered = %d %q", code, out)
	}
	run("update", "--condition-rank", "2", id)
	if doc.Escalation.Disposition != "needs_decision" || doc.Escalation.WhatChanged != "condition 1->2" {
		t.Fatalf("worse update = %+v, want reopened with what_changed", doc.Escalation)
	}

	run("resolve", "--reason", "disk replaced", "--cause-gone", id)
	if doc.Escalation.CloseReason != "disk replaced" {
		t.Fatalf("resolve = %+v, want close_reason %q", doc.Escalation, "disk replaced")
	}
	// --cause-gone forgot the answer: the same subject in its answered state
	// opens needs_decision instead of staying quiet.
	run(disk...)
	if doc.Escalation.Disposition != "needs_decision" {
		t.Fatalf("re-record after --cause-gone = %+v, want needs_decision", doc.Escalation)
	}

	for _, argv := range [][]string{
		{"supervisor", "escalation", "answer", id},
		{"supervisor", "escalation", "answer", "--text", "x"},
		{"supervisor", "escalation", "record", "--kind", "k", "--summary", "s", "--at-risk", "lunch"},
		{"supervisor", "escalation", "record", "--kind", "k", "--summary", "s", "--condition-rank", "-1"},
		{"supervisor", "escalation", "list", "--severity", "sev9"},
		{"supervisor", "escalation", "park", "--cause-gone", id},
	} {
		if code, _, errOut := runCapture(t, argv...); code != exitUsage || !strings.Contains(errOut, "usage:") {
			t.Fatalf("%v = %d stderr=%q, want exit %d with usage:", argv, code, errOut, exitUsage)
		}
	}
}

// TestSupervisorEscalationListShowsANonAdminAnswerer pins that list keeps the
// answerer and role: JSON carries them, and the text line marks an operator's
// answer as information only even once the record is parked, while a local
// (trusted) answer carries no attribution.
func TestSupervisorEscalationListShowsANonAdminAnswerer(t *testing.T) {
	home := fitHome(t)
	t.Setenv("HOME", home)
	ctx := context.Background()
	es := supervisorrun.NewEscalationStore(supervisorrun.NewStore(home), nil)
	rec, _, err := es.Record(ctx, supervisorrun.EscalationFields{Kind: "bump", Repo: "o/r", Target: "#12", Summary: "release stuck"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := es.Answer(ctx, rec.ID, "merge #12", "", "oidc:ada", "operator"); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := runCapture(t, "supervisor", "escalation", "park", "--reason", "waiting", rec.ID); code != exitOK {
		t.Fatalf("park = %d out=%q stderr=%q", code, out, errOut)
	}
	const mark = `answered by "oidc:ada" (operator role, information only)`
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list"); code != exitOK || !strings.Contains(out, "[parked]") || !strings.Contains(out, mark) {
		t.Fatalf("list = %d %q, want the parked record marked %s", code, out, mark)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--json"); code != exitOK ||
		!strings.Contains(out, `"answered_by": "oidc:ada"`) || !strings.Contains(out, `"answer_role": "operator"`) ||
		!strings.Contains(out, `"answer_information_only": true`) {
		t.Fatalf("list --json = %d %q, want the answerer, role and information-only flag", code, out)
	}

	local, _, err := es.Record(ctx, supervisorrun.EscalationFields{Kind: "bump", Repo: "o/r", Target: "#13", Summary: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runCapture(t, "supervisor", "escalation", "answer", "--text", "rerun it", local.ID); code != exitOK {
		t.Fatalf("answer = %d stderr=%q", code, errOut)
	}
	admin, _, err := es.Record(ctx, supervisorrun.EscalationFields{Kind: "bump", Repo: "o/r", Target: "#14", Summary: "another"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := es.Answer(ctx, admin.ID, "ship it", "", "oidc:boss", "admin"); err != nil {
		t.Fatal(err)
	}
	code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--disposition", "answered")
	if code != exitOK || !strings.Contains(out, local.ID) || !strings.Contains(out, admin.ID) || strings.Contains(out, "information only") {
		t.Fatalf("list answered = %d %q, want the local and admin answers not information only", code, out)
	}
	if code, out, _ := runCapture(t, "supervisor", "escalation", "list", "--disposition", "answered", "--json"); code != exitOK ||
		!strings.Contains(out, `"answered_by": "oidc:boss"`) || strings.Contains(out, `"answer_information_only": true`) {
		t.Fatalf("list answered --json = %d %q, want the admin answer not information only", code, out)
	}
}

func TestSupervisorEscalationAnswerPreservesOperatorAttribution(t *testing.T) {
	home := fitHome(t)
	t.Setenv("HOME", home)
	ctx := context.Background()
	es := supervisorrun.NewEscalationStore(supervisorrun.NewStore(home), nil)
	rec, _, err := es.Record(ctx, supervisorrun.EscalationFields{Kind: "bump", Repo: "o/r", Target: "#15", Summary: "release stuck"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := es.Answer(ctx, rec.ID, "yes, ship it", "", "oidc:ada", "operator"); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := runCapture(t, "supervisor", "escalation", "answer", "--text", "noted", "--json", rec.ID)
	if code != exitOK {
		t.Fatalf("answer = %d out=%q stderr=%q", code, out, errOut)
	}
	var doc struct {
		Escalation struct {
			AnsweredBy            string `json:"answered_by"`
			AnswerRole            string `json:"answer_role"`
			AnswerInformationOnly bool   `json:"answer_information_only"`
		} `json:"escalation"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("answer JSON: %v (%q)", err, out)
	}
	if doc.Escalation.AnsweredBy != "oidc:ada" || doc.Escalation.AnswerRole != "operator" || !doc.Escalation.AnswerInformationOnly {
		t.Fatalf("re-answered escalation = %+v, want preserved operator attribution and answer_information_only=true", doc.Escalation)
	}

	if code, out, _ := runCapture(t, "supervisor", "escalation", "list"); code != exitOK || !strings.Contains(out, "information only") {
		t.Fatalf("list = %d %q, want information only cue preserved", code, out)
	}
}
