package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
)

// `lotan repo`: the user-wide repository registry, ~/.lotan/repos.json
// (internal/repos). Runtime commands register a Git repository on their own
// (buildConfig); these verbs inspect the registry and edit what is not
// derived from the checkout: aliases and the autostart flag.

const (
	repoSubcommand = "repo"

	repoListSchema  = "lotan.repo.list/v1"
	repoEntrySchema = "lotan.repo.entry/v1"
)

// repoEntryDocument is one registered repository; aliases print as [] when
// empty, never null.
type repoEntryDocument struct {
	Key          string    `json:"key"`
	Root         string    `json:"root"`
	GitCommonDir string    `json:"git_common_dir"`
	OwnerRepo    string    `json:"owner_repo"`
	Basename     string    `json:"basename"`
	Aliases      []string  `json:"aliases"`
	Autostart    bool      `json:"autostart"`
	LastSeen     time.Time `json:"last_seen"`
}

func newRepoEntryDocument(e repos.Entry) repoEntryDocument {
	return repoEntryDocument{
		Key: e.Key, Root: e.Root, GitCommonDir: e.GitCommonDir, OwnerRepo: e.OwnerRepo, Basename: e.Basename,
		Aliases: nonNilStrings(e.Aliases), Autostart: e.Autostart, LastSeen: e.LastSeen,
	}
}

// repoEntryResult is the lotan.repo.entry/v1 document.
type repoEntryResult struct {
	Schema string            `json:"schema"`
	Repo   repoEntryDocument `json:"repo"`
}

// repoListItem is one row of lotan.repo.list/v1: the entry plus its drain
// daemon state. active_drains is null when the repository could not be read
// (error says why).
type repoListItem struct {
	repoEntryDocument
	Running      bool   `json:"running"`
	PID          int    `json:"pid"`
	ActiveDrains *int   `json:"active_drains"`
	Error        string `json:"error,omitempty"`
}

type repoListDocument struct {
	Schema string         `json:"schema"`
	Repos  []repoListItem `json:"repos"`
}

// runRepoSubcommand dispatches `lotan repo <verb>`.
func runRepoSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		repoUsage(stderr)
		return exitUsage
	}
	verb, rest := argv[0], argv[1:]
	switch verb {
	case "-h", "--help":
		repoUsage(stdout)
		return exitOK
	case "list":
		return runRepoList(rest, opts, stdout, stderr)
	case "register":
		return runRepoRegister(rest, opts, stdout, stderr)
	case "unregister":
		return runRepoUnregister(rest, opts, stdout, stderr)
	case "alias":
		return runRepoAlias(rest, opts, stdout, stderr)
	case "autostart":
		return runRepoAutostart(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: unknown repo verb %q\n", config.Program, verb)
	repoUsage(stderr)
	return exitUsage
}

// runRepoList is `repo list [--json]`. It never writes.
func runRepoList(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(repoSubcommand + " list")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseNoPositional(fs, argv, repoUsage, stdout, stderr); !ok {
		return code
	}
	home, err := registryHome()
	if err != nil {
		return admissionError(stderr, err)
	}
	entries, err := repos.List(home)
	if err != nil {
		return admissionError(stderr, err)
	}
	doc := repoListDocument{Schema: repoListSchema, Repos: []repoListItem{}}
	for _, e := range entries {
		doc.Repos = append(doc.Repos, repoListRow(e))
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(repoListText(doc)), asJSON)
	return exitOK
}

// repoListRow adds e's daemon state and active drain count, read-only.
func repoListRow(e repos.Entry) repoListItem {
	item := repoListItem{repoEntryDocument: newRepoEntryDocument(e)}
	if fi, err := os.Stat(e.Root); err != nil || !fi.IsDir() {
		item.Error = "repository root is missing"
		return item
	}
	cfg, err := config.Load(e.Root, "")
	if err != nil {
		item.Error = err.Error()
		return item
	}
	if p, err := election.Probe(cfg.StateDir); err == nil {
		item.Running, item.PID = p.Running, p.PID
	}
	list, err := drains.List(store.New(cfg, nil))
	if err != nil {
		item.Error = err.Error()
		return item
	}
	n := len(list)
	item.ActiveDrains = &n
	return item
}

func repoListText(doc repoListDocument) string {
	if len(doc.Repos) == 0 {
		return "no repository is registered"
	}
	var b strings.Builder
	for _, r := range doc.Repos {
		state := "stopped"
		if r.Running {
			state = fmt.Sprintf("running (pid %d)", r.PID)
		}
		drainsText := "?"
		if r.ActiveDrains != nil {
			drainsText = fmt.Sprint(*r.ActiveDrains)
		}
		fmt.Fprintf(&b, "%s  %s  drains=%s", r.Root, state, drainsText)
		if r.OwnerRepo != "" {
			fmt.Fprintf(&b, "  %s", r.OwnerRepo)
		}
		if len(r.Aliases) > 0 {
			fmt.Fprintf(&b, "  aliases=%s", strings.Join(r.Aliases, ","))
		}
		if r.Autostart {
			b.WriteString("  autostart")
		}
		if r.Error != "" {
			fmt.Fprintf(&b, "  error: %s", r.Error)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func repoEntryText(e repos.Entry) string {
	autostart := "off"
	if e.Autostart {
		autostart = "on"
	}
	aliases := strings.Join(e.Aliases, ",")
	if aliases == "" {
		aliases = "-"
	}
	ownerRepo := e.OwnerRepo
	if ownerRepo == "" {
		ownerRepo = "-"
	}
	return fmt.Sprintf("%s\n  key %s\n  owner/repo %s\n  aliases %s\n  autostart %s", e.Root, e.Key, ownerRepo, aliases, autostart)
}

func emitRepoEntry(stdout, stderr io.Writer, e repos.Entry, asJSON bool) {
	doc := repoEntryResult{Schema: repoEntrySchema, Repo: newRepoEntryDocument(e)}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(repoEntryText(e)), asJSON)
}

// runRepoRegister is `repo register [path] [--alias NAME] [--autostart]`.
func runRepoRegister(argv []string, opts options, stdout, stderr io.Writer) int {
	var alias string
	var autostart bool
	asJSON := opts.json
	fs := newSubcommandFlags(repoSubcommand + " register")
	fs.StringVar(&alias, "alias", "", "add an alias for the repository")
	fs.BoolVar(&autostart, "autostart", false, "start its drain daemon on boot and with --all")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseSubcommand(fs, argv, repoUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := refuseExtras(fs, 1, repoUsage, stderr); !ok {
		return code
	}
	if msg := daemonTargetConflict(opts, fs.Args(), false); msg != "" {
		return refuseUsage(stderr, msg, repoUsage)
	}
	var root string
	var err error
	if fs.NArg() == 1 {
		root, err = expandAndResolve(fs.Arg(0), "path")
	} else {
		root, err = discoverRepo(opts.repo)
	}
	if err != nil {
		return admissionError(stderr, err)
	}
	e, home, err := registerRoot(root)
	if err != nil {
		return admissionError(stderr, err)
	}
	if alias != "" {
		if e, err = repos.SetAlias(home, e.Key, alias); err != nil {
			return admissionError(stderr, err)
		}
	}
	if autostart {
		if e, err = repos.SetAutostart(home, e.Key, true); err != nil {
			return admissionError(stderr, err)
		}
	}
	emitRepoEntry(stdout, stderr, e, asJSON)
	return exitOK
}

// registerRoot registers the Git repository at root (an explicit act, so a
// failure is an error) and returns its entry and the registry home.
func registerRoot(root string) (repos.Entry, string, error) {
	layout, err := config.ResolveLayout(root)
	if err != nil {
		return repos.Entry{}, "", err
	}
	if layout.GitCommonDir == "" {
		return repos.Entry{}, "", fmt.Errorf("%s is not a Git repository: only Git repositories are registered", root)
	}
	e, err := repos.Touch(layout, time.Now())
	return e, layout.HomeDir, err
}

// lookupRegistered resolves target to its registry entry. A path that is not
// registered yet is registered when register is set (aliasing or flagging a
// checkout registers it); otherwise it is reported as not registered.
func lookupRegistered(target string, register bool) (e repos.Entry, home string, found bool, err error) {
	home, err = registryHome()
	if err != nil {
		return repos.Entry{}, "", false, err
	}
	res, err := repos.Resolve(home, target)
	if err != nil {
		return repos.Entry{}, home, false, err
	}
	if res.Entry != nil {
		return *res.Entry, home, true, nil
	}
	layout, err := config.ResolveLayout(res.Root)
	if err != nil {
		return repos.Entry{}, home, false, err
	}
	entries, err := repos.List(home)
	if err != nil {
		return repos.Entry{}, home, false, err
	}
	for _, entry := range entries {
		if entry.Key == layout.RepoKey {
			return entry, home, true, nil
		}
	}
	if !register {
		return repos.Entry{Key: layout.RepoKey, Root: res.Root}, home, false, nil
	}
	e, home, err = registerRoot(res.Root)
	return e, home, err == nil, err
}

// runRepoUnregister is `repo unregister <target>`. It removes only the
// registry entry; the checkout and its state are untouched.
func runRepoUnregister(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(repoSubcommand + " unregister")
	fs.BoolVar(&asJSON, "json", opts.json, "print the removed entry as lotan.repo.entry/v1")
	if code, ok := parseSubcommand(fs, argv, repoUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() == 0 {
		return refuseUsage(stderr, "repo unregister needs a target", repoUsage)
	}
	if code, ok := refuseExtras(fs, 1, repoUsage, stderr); !ok {
		return code
	}
	e, home, found, err := lookupRegistered(fs.Arg(0), false)
	if err != nil {
		return admissionError(stderr, err)
	}
	if !found {
		scrubbedPrintf(stdout, "%s is not registered\n", e.Root)
		return exitOK
	}
	if err := repos.Remove(home, e.Key); err != nil {
		return admissionError(stderr, err)
	}
	if asJSON {
		emitRepoEntry(stdout, stderr, e, true)
		return exitOK
	}
	scrubbedPrintf(stdout, "unregistered %s\n", e.Root)
	return exitOK
}

// runRepoAlias is `repo alias <target> <alias> [--remove]`.
func runRepoAlias(argv []string, opts options, stdout, stderr io.Writer) int {
	var remove bool
	asJSON := opts.json
	fs := newSubcommandFlags(repoSubcommand + " alias")
	fs.BoolVar(&remove, "remove", false, "remove the alias instead of adding it")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseSubcommand(fs, argv, repoUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() < 2 {
		return refuseUsage(stderr, "repo alias needs a target and an alias", repoUsage)
	}
	if code, ok := refuseExtras(fs, 2, repoUsage, stderr); !ok {
		return code
	}
	e, home, found, err := lookupRegistered(fs.Arg(0), !remove)
	if err != nil {
		return admissionError(stderr, err)
	}
	if found {
		if remove {
			e, err = repos.RemoveAlias(home, e.Key, fs.Arg(1))
		} else {
			e, err = repos.SetAlias(home, e.Key, fs.Arg(1))
		}
		if err != nil {
			return admissionError(stderr, err)
		}
	}
	emitRepoEntry(stdout, stderr, e, asJSON)
	return exitOK
}

// runRepoAutostart is `repo autostart <target> on|off`.
func runRepoAutostart(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(repoSubcommand + " autostart")
	fs.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseSubcommand(fs, argv, repoUsage, stdout, stderr); !ok {
		return code
	}
	if fs.NArg() < 2 {
		return refuseUsage(stderr, "repo autostart needs a target and on or off", repoUsage)
	}
	if code, ok := refuseExtras(fs, 2, repoUsage, stderr); !ok {
		return code
	}
	var on bool
	switch fs.Arg(1) {
	case "on":
		on = true
	case "off":
	default:
		return refuseUsage(stderr, fmt.Sprintf("repo autostart takes on or off, not %q", fs.Arg(1)), repoUsage)
	}
	e, home, found, err := lookupRegistered(fs.Arg(0), on)
	if err != nil {
		return admissionError(stderr, err)
	}
	if found {
		if e, err = repos.SetAutostart(home, e.Key, on); err != nil {
			return admissionError(stderr, err)
		}
	}
	emitRepoEntry(stdout, stderr, e, asJSON)
	return exitOK
}

func repoUsage(w io.Writer) {
	if _, err := fmt.Fprint(w, "usage: "+config.Program+` repo [-h] {list,register,unregister,alias,autostart} ...

The repository registry (~/.lotan/repos.json). A registered repository can be
named by path, alias, owner/repo or unique basename wherever a target is taken
(--repo, drain start|stop|restart|logs, service, up, down). Runtime commands
register a Git repository automatically.

commands:
  list [--json]             list registered repositories with daemon state
  register [PATH] [--alias NAME] [--autostart] [--json]
                            register a repository (default: --repo or the cwd)
  unregister TARGET [--json]
                            forget a repository; its files are untouched
  alias TARGET ALIAS [--remove] [--json]
                            add (or remove) a globally unique alias
  autostart TARGET on|off [--json]
                            include the repository in boot / --all starts
                            even without an active drain
`); err != nil {
		return
	}
}
