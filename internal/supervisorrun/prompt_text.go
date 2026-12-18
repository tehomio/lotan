package supervisorrun

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/term"
)

const (
	// maxPromptFieldBytes caps one untrusted field in a prompt file.
	maxPromptFieldBytes = 1024
	// maxPromptOptions caps the options listed for a question.
	maxPromptOptions = 16
	// maxPromptTextBytes caps a whole prompt file.
	maxPromptTextBytes = 8192
	// maxPromptNameBytes caps a prompt pane's tab or terminal name.
	maxPromptNameBytes = 32
)

// envPromptSupervisorID names the supervisor in a prompt pane, as
// supervisor.EnvSupervisorID does in the supervisor's own pane.
const envPromptSupervisorID = "LOTAN_SUPERVISOR_ID"

// promptStrippedEnv are always unset in a prompt pane, present or not.
var promptStrippedEnv = []string{"LOTAN_SERVER_TOKEN_FILE", "VAULT_TOKEN"}

// withDefaults fills in the default agent command and program name.
func (pc PromptConfig) withDefaults() PromptConfig {
	if len(pc.Command) == 0 {
		pc.Command = config.DefaultSupervisorRuntime().PromptCommand()
	}
	if pc.Program == "" {
		pc.Program = config.Program
	}
	return pc
}

// truncateUTF8 cuts s to at most n bytes on a rune boundary.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// promptField makes one untrusted value safe for a single template line:
// terminal controls are removed, newlines and tabs become spaces, and it is
// capped at max bytes.
func promptField(s string, max int) string {
	s = strings.NewReplacer("\n", " ", "\r", " ", "\t", " ").Replace(term.ScrubTerminalText(s))
	return truncateUTF8(s, max)
}

// shellArg quotes s as one POSIX shell word.
func shellArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// BuildPromptText is the full instruction file of one prompt pane: it tells
// the agent to put the question q, or the approval card a, to the operator
// with its ask_user_question tool, then record the answer with exactly one
// lotan command and exit. Every untrusted field is scrubbed to one bounded
// line, so it cannot forge template lines, and the text is capped at 8 KiB.
func BuildPromptText(supervisorID string, pc PromptConfig, q *PendingQuestion, a *ApprovalRecord) string {
	pc = pc.withDefaults()
	f := func(s string) string { return promptField(s, maxPromptFieldBytes) }
	prog := f(pc.Program)
	var head, item, tail strings.Builder
	fmt.Fprintf(&head, "You are a lotan interactive prompt for supervisor %s.\n\n", f(supervisorID))
	switch {
	case q != nil:
		head.WriteString("A lotan worker is waiting on the question below. Use the ask_user_question tool to put it to the operator: offer the numbered options, and also allow a free-text answer.\n\n")
		repo := q.RepoRoot
		if repo == "" {
			repo = q.ClientID
		}
		fmt.Fprintf(&item, "Repo: %s\nRun: %s\n", f(repo), f(q.RunID))
		if q.AskedBy != "" {
			fmt.Fprintf(&item, "Asked by: %s\n", f(q.AskedBy))
		}
		fmt.Fprintf(&item, "Question: %s\n", f(q.Question))
		if len(q.Options) > 0 {
			item.WriteString("Options:\n")
			for i, o := range q.Options[:min(len(q.Options), maxPromptOptions)] {
				fmt.Fprintf(&item, "%d. %s\n", i+1, f(o))
			}
		}
		var cmd []string
		if q.RepoRoot != "" {
			cmd = []string{prog, "--repo", shellArg(f(q.RepoRoot)), "answer"}
		} else {
			cmd = []string{prog, "supervisor", "answer", "--client", shellArg(f(q.ClientID))}
		}
		if q.RunID != "" && q.RunID != config.SchedulerRunID {
			cmd = append(cmd, "--run", shellArg(f(q.RunID)))
		}
		cmd = append(cmd, "--question-id", shellArg(f(q.QuestionID)), "--answer", "'<answer>'")
		tail.WriteString("\nOnce the operator answers, record the answer by running exactly this one command, with <answer> replaced by the operator's answer (or the chosen option's text) as a single shell-quoted argument:\n\n    ")
		tail.WriteString(strings.Join(cmd, " "))
		tail.WriteString("\n\nThen exit.")
	case a != nil:
		head.WriteString("A lotan approval card is waiting for a decision. Use the ask_user_question tool to present it to the operator with the choices approve and reject, and allow an optional note. Show the details as the blast radius of approving.\n\n")
		fmt.Fprintf(&item, "Approval: %s\nKind: %s\nRepo: %s\nSummary: %s\nBlast radius: %s\n", f(a.ID), f(a.Kind), f(a.Repo), f(a.Summary), f(a.Details))
		for _, verb := range []string{"approve", "reject"} {
			cmd := []string{prog, "supervisor", verb, "--id", shellArg(f(supervisorID)), "[--note '<note>']", shellArg(f(a.ID))}
			fmt.Fprintf(&tail, "\nTo %s, run exactly:\n\n    %s\n", verb, strings.Join(cmd, " "))
		}
		tail.WriteString("\nRun exactly one of these two commands, adding --note '<note>' only when the operator gave a note (shell-quoted as one argument), then exit.")
	}
	tail.WriteString(" If the operator says the item was already answered elsewhere, exit without running anything. Run no other command, and delete nothing: lotan manages this prompt file.\n")
	budget := max(0, maxPromptTextBytes-head.Len()-tail.Len())
	return truncateUTF8(head.String()+truncateUTF8(item.String(), budget)+tail.String(), maxPromptTextBytes)
}

// BuildPromptLaunch builds the launch of one prompt pane: env unsets the
// Vault and Lotan credentials (always VAULT_TOKEN and
// LOTAN_SERVER_TOKEN_FILE, plus every credential name in environ), sets
// LOTAN_SUPERVISOR_ID, and runs the agent command with one short instruction
// naming promptFile. The prompt text itself never rides in argv, so a
// multiplexer that types the command line (herdr) accepts it. A promptFile
// carrying a control character is not repaired here; the launcher's own
// refusal then counts as a failed launch.
func BuildPromptLaunch(supervisorID string, pc PromptConfig, environ []string, key, name, promptFile string) PromptLaunch {
	pc = pc.withDefaults()
	strip := slices.Clone(promptStrippedEnv)
	for _, kv := range environ {
		n, _, _ := strings.Cut(kv, "=")
		if isCredentialEnv(n) && envNameOK(n) {
			strip = append(strip, n)
		}
	}
	slices.Sort(strip)
	strip = slices.Compact(strip)
	argv := []string{"env"}
	for _, n := range strip {
		argv = append(argv, "-u", n)
	}
	argv = append(argv, envPromptSupervisorID+"="+supervisorID)
	argv = append(argv, pc.Command...)
	argv = append(argv, "You are a lotan supervisor prompt. Read the private file "+promptFile+" and follow its instructions exactly.")
	return PromptLaunch{
		Key:        key,
		Name:       promptField(name, maxPromptNameBytes),
		Argv:       argv,
		Cwd:        pc.Cwd,
		PromptFile: promptFile,
	}
}

// envNameOK reports a portable environment variable name, the only kind env
// -u can be handed on a typed command line.
func envNameOK(n string) bool {
	if n == "" {
		return false
	}
	for _, c := range []byte(n) {
		if c != '_' && (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}
