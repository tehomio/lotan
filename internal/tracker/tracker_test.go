package tracker

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/process"
)

// seqRunner wraps a RecordingRunner so one prefix can answer differently on
// successive calls (first queued answer first); the rest delegates.
type seqRunner struct {
	*process.RecordingRunner
	queues map[string][]process.CommandResult
}

func newRunner() *seqRunner {
	return &seqRunner{RecordingRunner: &process.RecordingRunner{}, queues: map[string][]process.CommandResult{}}
}

func (s *seqRunner) on(stdout string, code int, prefix ...string) *seqRunner {
	s.Register(prefix, stdout, code)
	return s
}

func (s *seqRunner) queue(prefix string, answers ...process.CommandResult) *seqRunner {
	s.queues[prefix] = append(s.queues[prefix], answers...)
	return s
}

func (s *seqRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	key := strings.Join(argv, " ")
	for prefix, q := range s.queues {
		if strings.HasPrefix(key, prefix) && len(q) > 0 {
			s.queues[prefix] = q[1:]
			s.Calls = append(s.Calls, slices.Clone(argv))
			s.CallOptions = append(s.CallOptions, opts)
			a := q[0]
			a.Argv = slices.Clone(argv)
			return a, nil
		}
	}
	return s.RecordingRunner.Run(argv, opts)
}

func out(stdout string, code int) process.CommandResult {
	return process.CommandResult{Stdout: stdout, ReturnCode: code}
}

func errOut(stderr string, code int) process.CommandResult {
	return process.CommandResult{Stderr: stderr, ReturnCode: code}
}

const (
	serverIdentity = "[tracker]\nshape = \"server\"\nserver_host = \"db.example.test\"\nserver_port = 3307\nserver_database = \"beads\"\n"
	localIdentity  = "[tracker]\nshape = \"local\"\n"
	serverProbe    = `{"mode":"external","running":true,"host":"db.example.test","port":3307,"database":"beads"}`
	embeddedProbe  = `{"mode":"embedded"}`
)

func called(r *seqRunner, prefix ...string) int { return len(r.CallsMatching(prefix...)) }

func serverRunner(sql string) *seqRunner {
	return newRunner().on(serverProbe, 0, "bd", "dolt", "status").on(sql, 0, "bd", "sql")
}

func TestParsePoint(t *testing.T) {
	for _, s := range []string{"claim", "handoff", "interval"} {
		if p, err := ParsePoint(s); err != nil || string(p) != s {
			t.Errorf("ParsePoint(%q) = %q, %v", s, p, err)
		}
	}
	for _, s := range []string{"", "Claim", "sync"} {
		if _, err := ParsePoint(s); err == nil || !strings.Contains(err.Error(), "claim, handoff, interval") {
			t.Errorf("ParsePoint(%q) err = %v", s, err)
		}
	}
}

func TestCommitRefusesAbsentIdentity(t *testing.T) {
	r := newRunner()
	res := Commit(r, Request{Point: PointClaim, Message: "msg", Repo: "/repo"})
	if res.Durable || res.Reason != "identity-missing" || len(r.Calls) != 0 {
		t.Errorf("%+v calls=%v", res, r.Calls)
	}
	if len(res.Attempts) != 1 || !strings.Contains(res.Attempts[0], "/repo/.agents/scheduler.toml") {
		t.Errorf("attempts = %q", res.Attempts)
	}
}

func TestCommitConfiguredRefusesAbsentIdentity(t *testing.T) {
	for name, body := range map[string]string{
		"no file":     "",
		"no identity": "[tracker]\ncommit_interval_seconds = 300\n",
	} {
		for _, p := range []Point{PointClaim, PointHandoff, PointInterval} {
			r := newRunner()
			res := CommitConfigured(r, cfgRequest(p, cfgRepo(t, body)))
			if res.Durable || res.Reason != "identity-missing" || res.Point != p || len(r.Calls) != 0 {
				t.Errorf("%s %s: %+v calls=%v", name, p, res, r.Calls)
			}
		}
	}
}

func TestAttemptsScrubbedAndCapped(t *testing.T) {
	long := strings.Repeat("x", 3000)
	r := newRunner().on("boom http://user:pass@host/x "+long+"TAIL", 1, "bd", "dolt", "status")
	res := CommitConfigured(r, cfgRequest(PointClaim, cfgRepo(t, serverIdentity)))
	joined := strings.Join(res.Attempts, "")
	if strings.Contains(joined, "user:pass") {
		t.Error("userinfo leaked")
	}
	if len(res.Attempts) != 1 || !strings.HasSuffix(res.Attempts[0], "TAIL") || len(res.Attempts[0]) > 2100 {
		t.Errorf("not capped to last 2000: len=%d", len(res.Attempts[0]))
	}
	if got := scrub("see http://u:p@host/x"); got != "see http://[redacted]@host/x" {
		t.Errorf("scrub = %q", got)
	}
}

func TestScrubRedactsUserinfoUpToTheLastAt(t *testing.T) {
	for raw, want := range map[string]string{
		"see http://u:p@ss@host/x":                 "see http://[redacted]@host/x",
		"see http://u:pa/ss@host/x":                "see http://[redacted]@host/x",
		"see HTTP://u:p@host":                      "see HTTP://[redacted]@host",
		"see aws://key:secret@bucket/p":            "see aws://[redacted]@bucket/p",
		"see mysql://root@db:3306/t":               "see mysql://[redacted]@db:3306/t",
		"see http://u:p@host/path@x":               "see http://[redacted]@host/path@x",
		"see http://u:p:q@host/x":                  "see http://[redacted]@host/x",
		"see http://h:8080/x@y":                    "see http://[redacted]@y",
		"see http://host/path@x":                   "see http://host/path@x",
		"see http://dolt.prod.rinn.io:50051/tevel": "see http://dolt.prod.rinn.io:50051/tevel",
	} {
		if got := scrub(raw); got != want {
			t.Errorf("scrub(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestEveryShacharCommitCarriesThePointAndBeadPrefix(t *testing.T) {
	cases := map[string]struct {
		identity string
		runner   func() *seqRunner
	}{
		"server": {serverIdentity, func() *seqRunner { return serverRunner(`[{"table_name":"issues"}]`) }},
		"local":  {localIdentity, func() *seqRunner { return newRunner().on(embeddedProbe, 0, "bd", "dolt", "status") }},
	}
	for mode, c := range cases {
		for _, p := range []Point{PointClaim, PointHandoff, PointInterval} {
			for bead, want := range map[string]string{
				"":           "shachar " + string(p) + ": text",
				"tevel-a.10": "shachar " + string(p) + " tevel-a.10: text",
			} {
				r := c.runner()
				CommitConfigured(r, Request{Point: p, Message: "text", Bead: bead, Repo: cfgRepo(t, c.identity)})
				commit := r.CallsMatching("bd", "dolt", "commit")
				if len(commit) != 1 || commit[0][len(commit[0])-1] != want {
					t.Errorf("%s %s bead=%q: commit %v, want message %q", mode, p, bead, commit, want)
				}
			}
		}
	}
}

func TestResultJSONShape(t *testing.T) {
	res := CommitConfigured(serverRunner("[]"), cfgRequest(PointClaim, cfgRepo(t, serverIdentity)))
	b, _ := json.Marshal(res)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	for _, k := range []string{"point", "mode", "durable", "committed", "pushed", "reason", "attempts"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing key %s", k)
		}
	}
	if m["mode"] != "external" || m["reason"] != "nothing-to-commit" {
		t.Errorf("%v", m)
	}
}
