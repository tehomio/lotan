package tracker

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

// Reason values CommitConfigured adds to Result.Reason.
const (
	reasonShapeMismatch   = "shape-mismatch"
	reasonIdentityInvalid = "identity-invalid"
)

// CommitConfigured makes req's tracker state durable the way the repository's
// tracker identity says (config.ReadTrackerIdentity: the shape, server_host and
// server_port from the user configuration layers such as
// ~/.lotan/overlay/config.toml, local by default, and the server shape's
// database from dolt_database in .beads/metadata.json); runner nil means
// process.Default and an empty req.Repo means the working directory.
//
// A server-shape identity commits only when bd reports server mode and names
// that very host, port and database, running: one `bd dolt commit`, gated on
// dolt_status, with a transport-class error re-read through the same gate. The
// hosts localhost, 127.0.0.1 and ::1 are one machine and match each other;
// every other host matches only by identical text. A local-shape identity
// commits only when bd reports embedded mode: a best-effort `bd dolt commit`,
// durable even when that commit fails. A probe that contradicts the shape is
// shape-mismatch (or server-mismatch when the server or database differs) and
// commits nothing. Nothing is ever pushed, pulled or replicated.
//
// An INVALID or unreadable identity is identity-invalid with no command run.
func CommitConfigured(runner process.Runner, req Request) Result {
	if runner == nil {
		runner = process.Default
	}
	if req.Repo == "" {
		if wd, err := os.Getwd(); err == nil {
			req.Repo = wd
		}
	}
	id, err := config.ReadTrackerIdentity(req.Repo)
	if err != nil {
		c := newConfiguredCommitter(runner, req)
		c.note(fmt.Sprintf("the tracker identity for %s (shape, server_host and server_port from the user layers such as %s; the database from dolt_database in %s) is unreadable or invalid: %v. Nothing committed.",
			req.Repo, config.UserTrackerConfigHint, config.TrackerMetadataRelPath, err))
		return c.fail(reasonIdentityInvalid)
	}
	return commitIdentity(runner, req, id)
}

func newConfiguredCommitter(runner process.Runner, req Request) *committer {
	return &committer{runner: runner, req: req, res: Result{Point: req.Point, Attempts: []string{}}}
}

// commitIdentity commits for a resolved identity.
func commitIdentity(runner process.Runner, req Request, id config.TrackerIdentity) Result {
	c := newConfiguredCommitter(runner, req)
	if id.Shape != config.TrackerShapeServer && id.Shape != config.TrackerShapeLocal {
		c.note(fmt.Sprintf("unknown tracker shape %q. Nothing committed.", id.Shape))
		return c.fail(reasonIdentityInvalid)
	}
	status, ok := c.probeStatus()
	if !ok {
		return c.fail(reasonProbeFailed)
	}
	mode, _ := status["mode"].(string)
	c.res.Mode = mode
	if id.Shape == config.TrackerShapeServer {
		switch mode {
		case ModeServer:
			return c.configuredServer(status, id)
		case ModeEmbedded:
			c.note(fmt.Sprintf("the tracker identity is the server shape (%s:%d, database %s; set in %s or a per-repository user layer) but bd reports embedded mode on this machine; point bd at that server, or set [tracker] shape = %q there. Nothing committed.",
				id.ServerHost, id.ServerPort, id.ServerDatabase, config.UserTrackerConfigHint, config.TrackerShapeLocal))
			return c.fail(reasonShapeMismatch)
		}
		return c.fail(reasonProbeFailed)
	}
	switch mode {
	case ModeEmbedded:
		return c.localCommit()
	case ModeServer:
		c.note(fmt.Sprintf("the tracker identity is the local shape but bd reports server mode on this machine; set [tracker] shape = %q with server_host and server_port in %s (or a per-repository user layer). Nothing committed.",
			config.TrackerShapeServer, config.UserTrackerConfigHint))
		return c.fail(reasonShapeMismatch)
	}
	return c.fail(reasonProbeFailed)
}

// probeStatus runs `bd dolt status --json`. ok is false when the command
// failed or its output is not a JSON object: the same rule as Commit's probe.
func (c *committer) probeStatus() (status map[string]any, ok bool) {
	probe := c.bd(0, "", "dolt", "status", "--json")
	if !probe.ok() {
		return nil, false
	}
	if json.Unmarshal([]byte(probe.stdout), &status) != nil || status == nil {
		return nil, false
	}
	return status, true
}

// configuredServer handles server mode under a server-shape identity: the
// server already holds the writes, so at most one `bd dolt commit` is needed.
func (c *committer) configuredServer(status map[string]any, id config.TrackerIdentity) Result {
	if !matchesServer(status, id) {
		c.note(fmt.Sprintf("bd reports server mode but not the configured tracker server %s:%d, database %s (dolt_database in %s), running; check BEADS_DOLT_SERVER_HOST/PORT and --database. Nothing committed.",
			id.ServerHost, id.ServerPort, id.ServerDatabase, config.TrackerMetadataRelPath))
		return c.fail(reasonServerMismatch)
	}
	if dirty, known := c.dirty(); known && !dirty {
		c.res.Durable = true
		return c.fail(reasonNothing)
	}
	commit := c.commitArgs("")
	if commit.ok() {
		c.res.Durable, c.res.Committed = true, true
		return c.res
	}
	if commit.code == exitRunnerError || hasAny(strings.ToLower(commit.output), transportMarkers) {
		if dirty, known := c.dirty(); known && !dirty {
			c.res.Durable, c.res.Committed = true, true
			return c.fail(reasonDespiteError)
		}
	}
	return c.fail(reasonCommitFailed)
}

// matchesServer reports whether bd's status names the configured server and
// database, running. The port matches only as a JSON number (decoded as
// float64) equal to the configured port: 3307, 3307.0 and 3.307e3 match 3307;
// "3307", true and 3307.5 do not.
func matchesServer(status map[string]any, id config.TrackerIdentity) bool {
	port, isNum := status["port"].(float64)
	running, _ := status["running"].(bool)
	host, _ := status["host"].(string)
	database, _ := status["database"].(string)
	return running && isNum && port == float64(id.ServerPort) && database == id.ServerDatabase && sameHost(host, id.ServerHost)
}

// sameHost reports whether two hosts name the same machine: identical text, or
// both one of the loopback names.
func sameHost(probed, configured string) bool {
	return probed == configured || (isLoopback(probed) && isLoopback(configured))
}

// isLoopback reports whether h is exactly localhost, 127.0.0.1 or ::1. No case
// folding, bracket stripping or DNS lookup.
func isLoopback(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// localCommit handles embedded mode under a local-shape identity: one
// best-effort `bd dolt commit`. The local write is already durable, so a failed
// commit is reported as commit-failed but stays Durable. It runs no remote,
// push, pull or git command and reads no credential; Pushed is always false.
func (c *committer) localCommit() Result {
	c.res.Durable = true
	if !c.commitArgs("").ok() {
		return c.fail(reasonCommitFailed)
	}
	c.res.Committed = true
	return c.res
}
