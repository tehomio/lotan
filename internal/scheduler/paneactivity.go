// Off-screen pane activity: the signs of work the spawn-budget backstop
// (spawnbudget.go) reads before it ends a pane whose journal has gone quiet.
//
// A pane's journal goes quiet while its agent is busy in ways that report
// nothing: a subagent resolving a merge conflict, a long edit-and-test loop.
// Ending such a pane loses work in flight, so the backstop first looks for
// work it can read without the screen, and a sign of work inside the budget
// counts as activity exactly as a journal record would:
//
//   - a new commit (or checkout, merge, reset) in the run's worktree: the
//     newest entry of the worktree's HEAD reflog, skipping the scheduler's own
//     targeted-refresh sync commits ("lotan refresh:" messages);
//   - changed files in the run's worktree: the newest mtime among the paths
//     `git status` lists (modified, staged or untracked, never ignored),
//     read with --no-optional-locks so the probe itself never rewrites the
//     index;
//   - a growing session file or a running subagent: the newest mtime under
//     any file in the agent's session directory for the worktree — Pi's
//     <agent dir>/sessions/--<cwd>--/ (subagent sessions and artifacts live
//     beneath it) and Claude Code's ~/.claude/projects/<cwd>/.
//
// Every probe is best-effort and bounded: an unreadable worktree, git
// failure or missing session directory is simply no sign, never an error,
// so a really dead pane is still judged on its journal alone.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/worktrees"
)

const (
	// refreshReflogPrefix is the reflog message the scheduler's own targeted
	// refresh writes (refresh.commitSync); such an entry is not pane work.
	refreshReflogPrefix = "lotan refresh:"
	// reflogTailBytes is how much of a reflog's end is read for its newest entry.
	reflogTailBytes = 64 << 10
	// maxChangedPaths caps the `git status` entries whose mtime is read.
	maxChangedPaths = 2000
	// maxSessionEntries caps the entries stat'd under one session directory.
	maxSessionEntries = 5000
	// activityGitTimeout bounds the one `git status` the probe runs.
	activityGitTimeout = 10 * time.Second
)

// paneActivity is one sign of work: when it happened and what it was.
type paneActivity struct {
	at   time.Time
	what string
}

// latestPaneActivity is the newest off-screen sign of work for run, false
// when there is none (no matching worker heartbeat, no worktree on record, or
// nothing readable).
func (s *Scheduler) latestPaneActivity(run model.RunState) (paneActivity, bool) {
	var latest paneActivity
	found := false
	consider := func(a paneActivity, ok bool) {
		if ok && (!found || a.at.After(latest.at)) {
			latest, found = a, true
		}
	}
	consider(s.workerHeartbeatActivity(run))
	worktree := run.Worktree
	if worktree != "" && filepath.IsAbs(worktree) {
		if gitDir, ok := worktreeGitDir(worktree); ok {
			consider(reflogActivity(gitDir))
			consider(s.changedFileActivity(worktree))
		}
		for _, dir := range agentSessionDirs(worktree) {
			consider(newestUnder(dir))
		}
	}
	return latest, found
}

// workerHeartbeatActivity is the last ACP event timestamp recorded in run's
// worker-heartbeat.json for its current spawn token; false when no matching
// heartbeat exists, no event has been recorded yet, or last_event_at is
// unreadable.
func (s *Scheduler) workerHeartbeatActivity(run model.RunState) (paneActivity, bool) {
	hb, ok := s.readMatchingHeartbeat(run)
	if !ok || hb.EventSeq == 0 {
		return paneActivity{}, false
	}
	at, ok := hb.LastEventTime()
	if !ok {
		return paneActivity{}, false
	}
	what := "worker heartbeat activity"
	if hb.LastEventKind != "" {
		what = "worker heartbeat activity (" + hb.LastEventKind + ")"
	}
	return paneActivity{at: at, what: what}, true
}

// worktreeGitDir is the git directory of worktree: <worktree>/.git when it
// is a directory, else the "gitdir:" a linked worktree's .git file names.
func worktreeGitDir(worktree string) (string, bool) {
	dotGit := filepath.Join(worktree, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return "", false
	}
	if info.IsDir() {
		return dotGit, true
	}
	body, err := os.ReadFile(dotGit)
	if err != nil {
		return "", false
	}
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(body)), "gitdir:")
	if !ok {
		return "", false
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", false
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(worktree, dir)
	}
	return dir, true
}

// reflogActivity is the newest HEAD reflog entry in gitDir that the
// scheduler's own refresh did not write.
func reflogActivity(gitDir string) (paneActivity, bool) {
	tail, err := readTail(filepath.Join(gitDir, "logs", "HEAD"), reflogTailBytes)
	if err != nil {
		return paneActivity{}, false
	}
	lines := strings.Split(strings.TrimRight(string(tail), "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		at, msg, ok := parseReflogLine(lines[i])
		if !ok || strings.HasPrefix(msg, refreshReflogPrefix) {
			continue
		}
		return paneActivity{at: at, what: "a new commit in its worktree (" + firstWords(msg) + ")"}, true
	}
	return paneActivity{}, false
}

// readTail reads at most n bytes from the end of path.
func readTail(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	offset := max(0, info.Size()-n)
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(f, n))
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		// Drop the partial first line.
		if i := bytes.IndexByte(body, '\n'); i >= 0 {
			body = body[i+1:]
		}
	}
	return body, nil
}

// reflogIdentityTail matches the end of a reflog entry's head:
// "<email> <unix seconds> <zone>".
var reflogIdentityTail = regexp.MustCompile(`> (\d+) [+-]\d{4}$`)

// parseReflogLine reads "<old> <new> <name> <<email>> <ts> <tz>\t<msg>".
func parseReflogLine(line string) (time.Time, string, bool) {
	head, msg, _ := strings.Cut(line, "\t")
	m := reflogIdentityTail.FindStringSubmatch(head)
	if m == nil {
		return time.Time{}, "", false
	}
	secs, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return time.Time{}, "", false
	}
	return time.Unix(secs, 0).UTC(), msg, true
}

// firstWords is msg cut to a short, single-line label for a report.
func firstWords(msg string) string {
	msg = strings.TrimSpace(msg)
	const limit = 60
	if len(msg) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		return msg[:cut] + "…"
	}
	if msg == "" {
		return "no message"
	}
	return msg
}

// changedFileActivity is the newest mtime among the paths `git status`
// lists in worktree. --no-optional-locks keeps the probe from refreshing
// (and so touching) the index; ignored files are never listed.
func (s *Scheduler) changedFileActivity(worktree string) (paneActivity, bool) {
	if s.Runner == nil {
		return paneActivity{}, false
	}
	res, err := s.Runner.Run([]string{
		worktrees.GitBin, "-C", worktree, "--no-optional-locks", "status",
		"--porcelain=v1", "-z", "--untracked-files=all", "--no-renames",
	}, process.Options{NoCheck: true, Timeout: activityGitTimeout})
	if err != nil || !res.OK() {
		return paneActivity{}, false
	}
	var latest time.Time
	path := ""
	for n, entry := range strings.Split(res.Stdout, "\x00") {
		if n >= maxChangedPaths {
			break
		}
		// "XY <path>"; deleted paths have nothing left to stat.
		if len(entry) < 4 {
			continue
		}
		rel := entry[3:]
		info, err := os.Lstat(filepath.Join(worktree, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		if info.ModTime().After(latest) {
			latest, path = info.ModTime(), rel
		}
	}
	if path == "" {
		return paneActivity{}, false
	}
	return paneActivity{at: latest, what: "a changed file in its worktree (" + path + ")"}, true
}

// agentSessionDirs are the session directories an agent working in worktree
// writes: Pi's and Claude Code's, keyed on the agent's working directory.
func agentSessionDirs(worktree string) []string {
	home, _ := os.UserHomeDir()
	var dirs []string
	if pi := piAgentDir(home); pi != "" {
		dirs = append(dirs, filepath.Join(pi, "sessions", piSessionDirName(worktree)))
	}
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".claude", "projects", claudeProjectDirName(worktree)))
	}
	return dirs
}

// piAgentDir is Pi's agent directory: PI_CODING_AGENT_DIR when absolute (the
// worker keeps it in its scrubbed environment), else <home>/.pi/agent.
func piAgentDir(home string) string {
	if d := os.Getenv("PI_CODING_AGENT_DIR"); d != "" && filepath.IsAbs(d) {
		return d
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".pi", "agent")
}

// piSessionDirName is Pi's per-cwd session directory name: the leading
// separator dropped, every separator and colon turned into "-", wrapped in "--".
func piSessionDirName(cwd string) string {
	trimmed := strings.TrimLeft(cwd, `/\`)
	return "--" + strings.NewReplacer("/", "-", `\`, "-", ":", "-").Replace(trimmed) + "--"
}

// claudeNonAlnum is every character Claude Code turns into "-" in a project
// directory name.
var claudeNonAlnum = regexp.MustCompile(`[^a-zA-Z0-9]`)

// claudeProjectDirName is Claude Code's per-cwd project directory name.
func claudeProjectDirName(cwd string) string {
	return claudeNonAlnum.ReplaceAllString(cwd, "-")
}

// newestUnder is the newest mtime of any regular file beneath dir; false
// when dir cannot be read or holds no file. The walk is bounded by
// maxSessionEntries stats and visits each directory's entries newest first,
// so a cap reached in a large session tree drops the oldest sessions and
// subagent artifacts, never the newest (a directory's mtime moves whenever an
// entry is added to it).
func newestUnder(dir string) (paneActivity, bool) {
	budget := maxSessionEntries
	var latest time.Time
	path := ""
	var walk func(d string) error
	walk = func(d string) error {
		entries, err := os.ReadDir(d)
		if err != nil {
			return err
		}
		type entry struct {
			path string
			info fs.FileInfo
		}
		infos := make([]entry, 0, len(entries))
		for _, e := range entries {
			if budget <= 0 {
				break
			}
			budget--
			info, err := e.Info()
			if err != nil {
				continue
			}
			infos = append(infos, entry{filepath.Join(d, e.Name()), info})
		}
		sort.SliceStable(infos, func(i, j int) bool {
			return infos[i].info.ModTime().After(infos[j].info.ModTime())
		})
		for _, e := range infos {
			switch mode := e.info.Mode(); {
			case mode.IsRegular():
				if e.info.ModTime().After(latest) {
					latest, path = e.info.ModTime(), e.path
				}
			case mode.IsDir() && budget > 0:
				_ = walk(e.path) // an unreadable subdirectory is no sign
			}
		}
		return nil
	}
	if err := walk(dir); err != nil || path == "" {
		return paneActivity{}, false
	}
	return paneActivity{at: latest, what: "agent session activity (" + filepath.Base(path) + ")"}, true
}
