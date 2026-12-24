package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
)

const (
	supervisorEpicVerb      = "epic"
	supervisorEpicWaiveVerb = "waive"
)

// newWaiveBeadsClient is the local beads client seam for `lotan supervisor epic
// waive --local`; tests may replace it to avoid shelling out to `bd`.
var newWaiveBeadsClient = func(cfg config.Config) beads.Client {
	return beads.NewCLIWithDir(nil, trackerDirFor(cfg))
}

// waiveClock is the clock seam for local waivers; tests may replace it.
var waiveClock = func() time.Time { return time.Now().UTC() }

// runSupervisorEpic dispatches `lotan supervisor epic <subcommand>`.
func runSupervisorEpic(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 && (argv[0] == "-h" || argv[0] == "--help") {
		out := newCommandWriter(stdout)
		supervisorUsage(out)
		if out.failed() {
			return exitUsage
		}
		return exitOK
	}
	if len(argv) == 0 || strings.HasPrefix(argv[0], "-") {
		return refuseUsage(stderr, "supervisor epic needs a subcommand (waive)", supervisorUsage)
	}
	if argv[0] != supervisorEpicWaiveVerb {
		return refuseUsage(stderr, fmt.Sprintf("unknown supervisor epic subcommand %q (want waive)", argv[0]), supervisorUsage)
	}
	return runSupervisorEpicWaive(argv[1:], opts, stdout, stderr)
}

// runSupervisorEpicWaive implements:
//   - Hub mode:   lotan supervisor epic waive --hub-repo R --head-sha SHA --reason TEXT [--json] EPIC_ID
//   - Local mode: lotan supervisor epic waive --local --head-sha SHA --reason TEXT [--json] EPIC_ID
func runSupervisorEpicWaive(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	var hubRepo, headSHA, reason string
	var localMode bool

	fs := newSubcommandFlags(supervisorSubcommand + " " + supervisorEpicVerb + " " + supervisorEpicWaiveVerb)
	fs.BoolVar(&asJSON, "json", opts.json, "print the JSON acceptance state")
	fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id (hub mode)")
	fs.BoolVar(&localMode, "local", false, "update local bead metadata and journal in standalone mode")
	fs.StringVar(&headSHA, "head-sha", "", "exact 40-hex epic branch head commit SHA to waive (required)")
	fs.StringVar(&reason, "reason", "", "justification for waiving epic acceptance (required)")

	if code, ok := parseSubcommand(fs, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}

	epicID, err := oneArg(fs, "EPIC_ID")
	if err != nil {
		return refuseUsage(stderr, fmt.Sprintf("supervisor epic waive: %v", err), supervisorUsage)
	}
	hubRepo = strings.TrimSpace(hubRepo)
	headSHA = strings.TrimSpace(headSHA)
	reason = strings.TrimSpace(reason)

	if localMode && hubRepo != "" {
		return refuseUsage(stderr, "supervisor epic waive: --local and --hub-repo are mutually exclusive", supervisorUsage)
	}
	if !localMode && hubRepo == "" {
		return refuseUsage(stderr, "supervisor epic waive: set --hub-repo or --local", supervisorUsage)
	}
	if !acceptance.IsValidSHA(headSHA) {
		return refuseUsage(stderr, "supervisor epic waive: --head-sha must be a 40-hex commit SHA", supervisorUsage)
	}
	if reason == "" {
		return refuseUsage(stderr, "supervisor epic waive: --reason is required", supervisorUsage)
	}

	if localMode {
		return runSupervisorEpicWaiveLocal(epicID, headSHA, reason, asJSON, opts, stdout, stderr)
	}
	return runSupervisorEpicWaiveHub(hubRepo, epicID, headSHA, reason, asJSON, stdout, stderr)
}

func runSupervisorEpicWaiveHub(hubRepo, epicID, headSHA, reason string, asJSON bool, stdout, stderr io.Writer) int {
	fail := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: supervisor epic waive: %s\n", config.Program, fmt.Sprintf(format, args...))
		return exitHubRefused
	}
	hub, err := newSupervisorActionClient(stderr)
	if err != nil {
		return fail("%v", err)
	}
	act := serverAction{
		method: http.MethodPost,
		path:   repoPath(hubRepo, "epics", epicID, "acceptance", "waive"),
		body: map[string]any{
			"headSha": strings.ToLower(headSHA),
			"reason":  reason,
		},
		render: func(raw []byte) string {
			st := decodeInto[acceptance.State](raw)
			sha := st.HeadSHA
			if sha == "" {
				sha = strings.ToLower(headSHA)
			}
			return fmt.Sprintf("waived acceptance for %s at %s", epicID, sha)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorActionTimeout)
	defer cancel()
	raw, err := hub.call(ctx, act)
	var refused *hubActionError
	if errors.As(err, &refused) {
		if asJSON {
			printCompactJSON(stdout, refused.body)
		}
		return fail("%v", err)
	}
	if err != nil {
		return fail("%v", err)
	}
	if asJSON {
		if !printCompactJSON(stdout, raw) {
			return fail("the hub replied with an unreadable document")
		}
		return exitOK
	}
	_, _ = fmt.Fprintln(stdout, term.ScrubTerminalText(strings.TrimRight(act.render(raw), "\n")))
	return exitOK
}

func runSupervisorEpicWaiveLocal(epicID, headSHA, reason string, asJSON bool, opts options, stdout, stderr io.Writer) int {
	fail := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: supervisor epic waive: %s\n", config.Program, fmt.Sprintf(format, args...))
		return exitError
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return fail("%v", err)
	}
	client := newWaiveBeadsClient(cfg)
	rec, err := client.Show(epicID)
	if err != nil {
		return fail("read epic %s: %v", epicID, err)
	}
	if rec.IssueType != "epic" {
		return fail("%s is a %q, not an epic", epicID, rec.IssueType)
	}
	prev, err := acceptance.ReadState(rec)
	if err != nil {
		return fail("read %s acceptance state: %v", epicID, err)
	}
	actor := strings.TrimSpace(os.Getenv("USER"))
	if actor == "" {
		actor = "local-admin"
	}
	next, err := acceptance.ApplyWaiver(prev, headSHA, actor, acceptance.RoleAdmin, reason, waiveClock())
	if err != nil {
		return fail("%v", err)
	}
	merged, err := acceptance.MergeMetadata(rec.Metadata, next)
	if err != nil {
		return fail("encode %s acceptance metadata: %v", epicID, err)
	}
	if err := client.SetMetadata(epicID, merged); err != nil {
		return fail("write %s metadata: %v", epicID, err)
	}
	st := store.New(cfg, waiveClock)
	if _, err := st.Record(config.SchedulerRunID, events.EpicAcceptanceWaived, map[string]any{
		"epic":      epicID,
		"head_sha":  next.HeadSHA,
		"actor":     next.Waiver.Actor,
		"reason":    next.Waiver.Reason,
		"waived_at": next.Waiver.WaivedAt,
	}, events.ActorHuman); err != nil {
		return fail("journal %s: %v", events.EpicAcceptanceWaived, err)
	}
	if asJSON {
		raw, err := json.Marshal(next)
		if err != nil {
			return fail("encode acceptance state: %v", err)
		}
		_, _ = fmt.Fprintln(stdout, string(raw))
		return exitOK
	}
	_, _ = fmt.Fprintln(stdout, term.ScrubTerminalText(fmt.Sprintf("waived acceptance for %s at %s", epicID, next.HeadSHA)))
	return exitOK
}
