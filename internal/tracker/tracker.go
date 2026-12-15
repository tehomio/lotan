// Package tracker makes tracker state durable at a commit point as the
// repository's tracker identity prescribes (CommitConfigured, reading [tracker]
// of the committed policy (.agents/lotan.toml, or the legacy .agents/scheduler.toml) or, when that declares none, of the
// home-local config layer, through config.ReadTrackerIdentity). The
// server shape needs bd in mode external on the configured host, port and
// database (localhost, 127.0.0.1 and ::1 are one host) and runs the dirty-gated
// commit with a transport re-read; the local shape needs bd in mode embedded
// and is durable once written locally, with a best-effort local commit. Nothing
// is ever pushed. A missing identity is refused (identity-missing), an invalid
// one is identity-invalid, a contradicting probe is shape-mismatch.
//
// It is a pure bd driver — no state directory, lock or pane — so a hand-started
// run can use it exactly like the scheduler loop does; bead_tracker.py's
// replicate delegates to `shachar tracker commit`.
package tracker

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

// Point names why a commit is being made.
type Point string

// The three commit points.
const (
	PointClaim    Point = "claim"
	PointHandoff  Point = "handoff"
	PointInterval Point = "interval"
)

// ParsePoint accepts exactly "claim", "handoff" or "interval".
func ParsePoint(s string) (Point, error) {
	switch p := Point(s); p {
	case PointClaim, PointHandoff, PointInterval:
		return p, nil
	}
	return "", fmt.Errorf("invalid point %q: want one of claim, handoff, interval", s)
}

// The bd modes `bd dolt status --json` reports that Commit acts on.
const (
	ModeServer   = "external"
	ModeEmbedded = "embedded"
)

// Reason values carried in Result.Reason.
const (
	reasonNothing         = "nothing-to-commit"
	reasonDespiteError    = "committed-despite-error"
	reasonCommitFailed    = "commit-failed"
	reasonProbeFailed     = "mode-probe-failed"
	reasonServerMismatch  = "server-mismatch"
	reasonIdentityMissing = "identity-missing"
)

// Fixed inputs and limits of the procedure.
const (
	outputCap       = 2000
	exitRunnerError = 127 // the command did not run or was killed (missing binary, timeout)
	networkTimeout  = 120 * time.Second
	gateQuery       = "SELECT table_name FROM dolt_status WHERE table_name <> 'config'"
)

// Request is one commit to make.
type Request struct {
	Point   Point
	Message string
	Bead    string
	Repo    string
}

// Result is the outcome. Durable is the only field callers branch on.
type Result struct {
	Point     Point    `json:"point"`
	Mode      string   `json:"mode"`
	Durable   bool     `json:"durable"`
	Committed bool     `json:"committed"`
	Pushed    bool     `json:"pushed"`
	Reason    string   `json:"reason"`
	Attempts  []string `json:"attempts"`
}

var (
	// Userinfo of any `scheme://` URL. Without a `:` before the first `/`,
	// only an `@` ahead of that `/` counts, so a plain URL's path is never
	// eaten. A `user:password@` form (the user part stops at the first `:`,
	// so the two parts never overlap) lets the password carry `/`; that
	// branch also fires on an authority with a port, so `http://h:8080/x@y`
	// redacts through `x@` -- an accepted over-redaction, in the safe
	// direction. Identical to the helper's _URL_USERINFO (RE2 is linear, so
	// Go needs no input bound; the helper scrubs only a bounded tail).
	urlUserinfo = regexp.MustCompile(`(?i)([a-z][a-z0-9+.\-]*://)(?:[^\s/@:]*:[^\s@]*@(?:[^\s/@]*@)*|[^\s/]*@)`)
)

// transportMarkers is pinned equal to the helper's _TRANSPORT_MARKERS.
var transportMarkers = []string{"invalid connection", "i/o timeout", "connection reset", "broken pipe", "unexpected eof", "circuit breaker", "context deadline exceeded", "deadline exceeded", "timeout"}

// scrub redacts URL userinfo, trims, and keeps the last outputCap characters.
func scrub(text string) string {
	text = strings.TrimSpace(urlUserinfo.ReplaceAllString(text, "${1}[redacted]@"))
	r := []rune(text)
	if len(r) > outputCap {
		r = r[len(r)-outputCap:]
	}
	return string(r)
}

// run is one finished command: the result plus its combined output.
type run struct {
	code   int
	stdout string
	output string
	text   string // describe()-style, scrubbed
}

func (r run) ok() bool { return r.code == 0 }

type committer struct {
	runner process.Runner
	req    Request
	res    Result
}

func (c *committer) exec(timeout time.Duration, argv ...string) run {
	res, err := c.runner.Run(argv, process.Options{Cwd: c.req.Repo, Timeout: timeout, NoCheck: true})
	code, stderr := res.ReturnCode, res.Stderr
	if err != nil && code == 0 {
		code, stderr = exitRunnerError, stderr+err.Error()
	}
	out := res.Stdout + stderr
	r := run{code: code, stdout: res.Stdout, output: out}
	head := urlUserinfo.ReplaceAllString(strings.Join(argv, " "), "${1}[redacted]@")
	r.text = fmt.Sprintf("$ %s\nexit %d\n%s", head, code, scrub(out))
	return r
}

func (c *committer) bd(timeout time.Duration, dir string, args ...string) run {
	argv := []string{"bd"}
	if dir != "" {
		argv = append(argv, "-C", dir)
	}
	r := c.exec(timeout, append(argv, args...)...)
	c.res.Attempts = append(c.res.Attempts, r.text)
	return r
}

// note records explanatory text (never a command) in attempts.
func (c *committer) note(text string) {
	c.res.Attempts = append(c.res.Attempts, scrub(text))
}

func (c *committer) fail(reason string) Result {
	c.res.Reason = reason
	return c.res
}

// Commit is what CommitConfigured does with an ABSENT identity, and it
// refuses: reason identity-missing, no command run, nothing committed. The
// runner is unused.
func Commit(_ process.Runner, req Request) Result {
	repo := req.Repo
	if repo == "" {
		if wd, err := os.Getwd(); err == nil {
			repo = wd
		}
	}
	c := &committer{req: req, res: Result{Point: req.Point, Attempts: []string{}}}
	c.note("no tracker identity is committed in " + config.CommittedPolicyPath(repo) +
		" or set in the home-local config layer (shachar config --paths): set [tracker] shape = \"local\", or shape = \"server\" with server_host, server_port and server_database. Nothing committed.")
	return c.fail(reasonIdentityMissing)
}

// commitMessage is the one place a shachar commit message is built: every
// commit shachar issues reads `shachar <point> <bead>: <message>` when the
// request names a bead, `shachar <point>: <message>` otherwise, so
// `mise run beads:commit-count` can tell them from bd's own commits and count
// a run's commits by its goal bead (pinned by beads_metrics_pin_test.go).
func commitMessage(p Point, bead, message string) string {
	if bead == "" {
		return "shachar " + string(p) + ": " + message
	}
	return "shachar " + string(p) + " " + bead + ": " + message
}

func (c *committer) commitArgs(dir string) run {
	return c.bd(networkTimeout, dir, "dolt", "commit", "-m", commitMessage(c.req.Point, c.req.Bead, c.req.Message))
}

// TransportOutput reports whether a failed bd command's output carries a
// transport marker: the write's result is unknown, not refused.
func TransportOutput(output string) bool {
	return hasAny(strings.ToLower(output), transportMarkers)
}

func hasAny(text string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(text, m) {
			return true
		}
	}
	return false
}
