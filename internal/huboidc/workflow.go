package huboidc

import (
	"fmt"
	"strings"
)

const (
	// EventWorkflowDispatch is the event_name of a run the hub dispatched.
	EventWorkflowDispatch = "workflow_dispatch"
	// DefaultRef is the ref a WorkflowRun names when it sets none.
	DefaultRef = "refs/heads/main"
)

// WorkflowRun is the trusted identity a token must carry: a run of
// Repository's Workflow file on Ref, triggered by Event.
type WorkflowRun struct {
	// Repository is owner/repo; Workflow the file name under
	// .github/workflows.
	Repository string
	Workflow   string
	// Ref defaults to DefaultRef; Event to EventWorkflowDispatch.
	Ref   string
	Event string
}

func (w WorkflowRun) ref() string {
	if r := strings.TrimSpace(w.Ref); r != "" {
		return r
	}
	return DefaultRef
}

func (w WorkflowRun) event() string {
	if e := strings.TrimSpace(w.Event); e != "" {
		return e
	}
	return EventWorkflowDispatch
}

// WorkflowRef is the workflow_ref claim a run of w carries.
func (w WorkflowRun) WorkflowRef() string {
	return strings.TrimSpace(w.Repository) + "/.github/workflows/" + strings.TrimSpace(w.Workflow) + "@" + w.ref()
}

// workflowRefMatches reports whether ref is w's workflow_ref. Only the
// repository owner/name compares case-insensitively (GitHub treats it so);
// the workflow path and the ref compare exactly.
func (w WorkflowRun) workflowRefMatches(ref string) bool {
	repo := strings.TrimSpace(w.Repository)
	if len(ref) < len(repo) || !strings.EqualFold(ref[:len(repo)], repo) {
		return false
	}
	want := w.WorkflowRef()
	return ref[len(repo):] == want[len(repo):]
}

// Mismatch reports why c is not a run of w, or "" when it is. The
// repository compares case-insensitively; the ref, the workflow path and the
// event compare exactly.
func (w WorkflowRun) Mismatch(c Claims) string {
	switch {
	case strings.TrimSpace(w.Repository) == "" || strings.TrimSpace(w.Workflow) == "":
		return "the target has no configured workflow"
	case !strings.EqualFold(c.Repository, strings.TrimSpace(w.Repository)):
		return fmt.Sprintf("repository %q is not the target's %q", c.Repository, w.Repository)
	case c.Ref != w.ref():
		return fmt.Sprintf("ref %q is not %q", c.Ref, w.ref())
	case !w.workflowRefMatches(c.WorkflowRef):
		return fmt.Sprintf("workflow_ref %q is not %q", c.WorkflowRef, w.WorkflowRef())
	case c.EventName != w.event():
		return fmt.Sprintf("event_name %q is not %q", c.EventName, w.event())
	}
	return ""
}
