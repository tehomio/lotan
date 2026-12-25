package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/term"
)

const (
	releaseOwnerSubcommand = "owner"
	releaseOwnerTakeVerb   = "take"
	releaseOwnerReturnVerb = "return"

	releaseOwnerTimeout = 30 * time.Second
)

type releaseOwnerDocument struct {
	Schema       string   `json:"schema"`
	HubRepoID    string   `json:"hubRepoId"`
	OwnerRole    string   `json:"ownerRole"`
	OwnerName    string   `json:"ownerName"`
	OwnerTokenID string   `json:"ownerTokenId,omitempty"`
	PRs          []int    `json:"prs"`
	Epics        []string `json:"epics"`
	Note         string   `json:"note,omitempty"`
	TakenAt      string   `json:"takenAt,omitempty"`
	LastActiveAt string   `json:"lastActiveAt,omitempty"`
	Generation   int64    `json:"generation"`
}

type releaseOwnerPutBody struct {
	PRs                []int    `json:"prs,omitempty"`
	Epics              []string `json:"epics,omitempty"`
	Note               string   `json:"note,omitempty"`
	ExpectedGeneration *int64   `json:"expectedGeneration,omitempty"`
}

// runReleaseOwner implements `lotan release owner [take|return] ...`:
// reads or changes a repository's recorded release owner on lotan-server.
func runReleaseOwner(argv []string, opts options, stdout, stderr io.Writer) int {
	verb := ""
	if len(argv) > 0 && !strings.HasPrefix(argv[0], "-") {
		verb = argv[0]
		argv = argv[1:]
	}
	switch verb {
	case "", releaseOwnerTakeVerb, releaseOwnerReturnVerb:
	default:
		return refuseUsage(stderr, fmt.Sprintf("unknown release owner subcommand %q (want take or return)", verb), releaseOwnerUsage)
	}

	var (
		hubRepo string
		prs     []int
		epics   []string
		note    string
		expGen  int64
	)
	asJSON := opts.json
	label := releaseSubcommand + " " + releaseOwnerSubcommand
	if verb != "" {
		label += " " + verb
	}
	fs := newSubcommandFlags(label)
	fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id (default: the current repository)")
	fs.BoolVar(&asJSON, "json", opts.json, "print the hub's lotan.release.owner/v1 JSON document")
	if verb == releaseOwnerTakeVerb {
		fs.IntSliceVar(&prs, "pr", nil, "pull request number owned by this release (repeatable)")
		fs.StringArrayVar(&epics, "epic", nil, "epic bead id owned by this release (repeatable)")
		fs.StringVar(&note, "note", "", "optional note describing the release")
		fs.Int64Var(&expGen, "expected-generation", -1, "fail with 409 owner-changed unless the current generation matches")
	}
	if code, ok := parseNoPositional(fs, argv, releaseOwnerUsage, stdout, stderr); !ok {
		return code
	}

	var expectedGen *int64
	if verb == releaseOwnerTakeVerb {
		for _, n := range prs {
			if n <= 0 {
				return refuseUsage(stderr, fmt.Sprintf("release owner take: --pr %d must be a positive pull request number", n), releaseOwnerUsage)
			}
		}
		cleaned := make([]string, 0, len(epics))
		for _, e := range epics {
			e = strings.TrimSpace(e)
			if e == "" {
				return refuseUsage(stderr, "release owner take: --epic must be non-empty", releaseOwnerUsage)
			}
			cleaned = append(cleaned, e)
		}
		epics = cleaned
		if fs.Changed("expected-generation") {
			if expGen < 0 {
				return refuseUsage(stderr, "release owner take: --expected-generation must be non-negative", releaseOwnerUsage)
			}
			g := expGen
			expectedGen = &g
		}
	}

	repoID, err := resolveReleaseOwnerHubRepo(hubRepo, opts)
	if err != nil {
		return refuseUsage(stderr, fmt.Sprintf("%s: %v", label, err), releaseOwnerUsage)
	}

	fail := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: %s: %s\n", config.Program, label, fmt.Sprintf(format, args...))
		return exitHubRefused
	}

	hub, err := newReleaseHubClient(stderr, "release ownership")
	if err != nil {
		return fail("%v", err)
	}

	path := repoPath(repoID, "release-owner")
	act := serverAction{method: http.MethodGet, path: path}
	switch verb {
	case releaseOwnerTakeVerb:
		act.method = http.MethodPut
		act.body = releaseOwnerPutBody{
			PRs:                prs,
			Epics:              epics,
			Note:               note,
			ExpectedGeneration: expectedGen,
		}
	case releaseOwnerReturnVerb:
		act.method = http.MethodDelete
	}

	ctx, cancel := context.WithTimeout(context.Background(), releaseOwnerTimeout)
	defer cancel()
	raw, err := hub.call(ctx, act)
	var refused *hubActionError
	if errors.As(err, &refused) {
		if isUnsupportedReleaseOwnerRoute(refused) {
			return fail("hub does not support release ownership")
		}
		if asJSON && refused.code != "" {
			printCompactJSON(stdout, refused.body)
		}
		return fail("%v", refused)
	}
	if err != nil {
		return fail("%v", err)
	}
	printHubWarnings(stderr, raw)
	if asJSON {
		if !printCompactJSON(stdout, raw) {
			return fail("the hub replied with an unreadable document")
		}
		return exitOK
	}
	var doc releaseOwnerDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fail("the hub replied with an unreadable document")
	}
	_, _ = fmt.Fprintln(stdout, term.ScrubTerminalText(formatReleaseOwnerText(doc)))
	return exitOK
}

// resolveReleaseOwnerHubRepo returns the trimmed --hub-repo flag when set,
// else resolves the current repository's canonical hub repository id.
func resolveReleaseOwnerHubRepo(flag string, opts options) (string, error) {
	if id := strings.TrimSpace(flag); id != "" {
		return id, nil
	}
	cfg, err := resolveConfig(opts)
	if err != nil {
		return "", errors.New("--hub-repo is required outside a repository")
	}
	id, err := hubRepoIDFor(cfg)
	if err != nil {
		return "", fmt.Errorf("--hub-repo is required (%v)", err)
	}
	return id, nil
}

// isUnsupportedReleaseOwnerRoute reports an HTTP error from an older hub that
// predates /api/v1/repos/{repoId}/release-owner (plain 404/405 with no JSON
// error code, or 501). A new hub's unknown-repository 404 carries error code
// "not-found" and is not treated as unsupported.
func isUnsupportedReleaseOwnerRoute(e *hubActionError) bool {
	if e.status == http.StatusNotImplemented {
		return true
	}
	return (e.status == http.StatusNotFound || e.status == http.StatusMethodNotAllowed) && e.code == ""
}

// newReleaseHubClient builds the hub HTTP client for `lotan release owner` and
// `lotan release run` (feature names what needs lotan-server in the refusal).
// Outside the supervisor runtime it uses the admin token order unchanged;
// inside the runtime it uses the supervisor token (so reads carry supervisor
// identity and the human-only writes are refused by the hub).
func newReleaseHubClient(stderr io.Writer, feature string) (*hubAPIClient, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	server, err := config.LoadServer(home)
	if err != nil {
		return nil, err
	}
	if !server.Enabled {
		return nil, fmt.Errorf("[server] is not enabled: %s requires lotan-server", feature)
	}
	base, err := supervisorHubURL(server.Address)
	if err != nil {
		return nil, err
	}
	inRuntime := isSupervisorRuntime()
	token, err := resolveSupervisorHubToken(server, inRuntime, stderr)
	if err != nil {
		return nil, err
	}
	return &hubAPIClient{
		base:       base,
		token:      func() string { return token },
		actor:      supervisorDeclaredActor(stderr, inRuntime, ""),
		http:       netutil.NewHTTPClient(releaseOwnerTimeout, true),
		deniedRead: deniedReadRecorder(inRuntime, stderr),
	}, nil
}

func formatReleaseOwnerText(doc releaseOwnerDocument) string {
	repo := doc.HubRepoID
	if repo == "" {
		repo = "repository"
	}
	if doc.OwnerRole == "" || doc.OwnerRole == "supervisor" {
		return fmt.Sprintf("release owner for %s: supervisor", repo)
	}
	var b strings.Builder
	name := doc.OwnerName
	if name == "" {
		name = doc.OwnerRole
	}
	fmt.Fprintf(&b, "release owner for %s: %s (%s, generation %d)", repo, name, doc.OwnerRole, doc.Generation)
	if len(doc.PRs) > 0 {
		nums := make([]string, len(doc.PRs))
		for i, n := range doc.PRs {
			nums[i] = "#" + strconv.Itoa(n)
		}
		fmt.Fprintf(&b, "\nprs: %s", strings.Join(nums, ", "))
	}
	if len(doc.Epics) > 0 {
		fmt.Fprintf(&b, "\nepics: %s", strings.Join(doc.Epics, ", "))
	}
	if doc.Note != "" {
		fmt.Fprintf(&b, "\nnote: %s", doc.Note)
	}
	if doc.TakenAt != "" {
		fmt.Fprintf(&b, "\ntaken: %s", doc.TakenAt)
	}
	return b.String()
}

func releaseOwnerUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s release owner [--hub-repo R] [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s release owner take [--hub-repo R] [--pr N]... [--epic ID]... [--note T] [--expected-generation N] [--json]\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "       %s release owner return [--hub-repo R] [--json]\n", config.Program); err != nil {
		return
	}
}
