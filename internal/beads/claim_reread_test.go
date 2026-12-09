package beads

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

var (
	claimArgv  = []string{"bd", "update", "--claim", "--", "tevel-x"}
	showArgv   = []string{"bd", "show", "--json", "--", "tevel-x"}
	configArgv = []string{"bd", "config", "get", "actor", "--json"}
)

const invalidConnection = "dolt commit: invalid connection"

// claimRig is a CLI over a RecordingRunner whose claim exits 1 with stderr.
type claimRig struct {
	runner *process.RecordingRunner
	cli    *CLI
}

func newClaimRig(claimStderr string) *claimRig {
	runner := &process.RecordingRunner{}
	runner.Responses = append(runner.Responses, process.Response{
		Prefix: claimArgv,
		Result: process.CommandResult{ReturnCode: 1, Stderr: claimStderr},
	})
	return &claimRig{runner: runner, cli: NewCLI(runner, "/work")}
}

func (r *claimRig) show(status, assignee string) {
	r.runner.Register(showArgv, `[{"id":"tevel-x","status":"`+status+`","assignee":"`+assignee+`"}]`, 0)
}

func (r *claimRig) actor(value string) {
	r.runner.Register(configArgv, `{"key":"actor","value":"`+value+`"}`, 0)
}

func (r *claimRig) assertNothingReleased(t *testing.T) {
	t.Helper()
	if got := r.runner.CallsMatching("bd", "update", "--status"); len(got) != 0 {
		t.Errorf("a release ran: %v", got)
	}
}

func TestClaimThatCommittedDespiteTransportErrorIsAdopted(t *testing.T) {
	rig := newClaimRig(invalidConnection)
	rig.show("in_progress", "sched-bot")
	rig.actor("sched-bot")

	err := rig.cli.Claim("tevel-x")

	for _, target := range []error{ErrClaimAdopted, ErrTransport, errs.ErrBeads} {
		if !errors.Is(err, target) {
			t.Errorf("err = %v, want it to match %v", err, target)
		}
	}
	if want := [][]string{claimArgv, showArgv, configArgv}; !reflect.DeepEqual(rig.runner.Calls, want) {
		t.Errorf("calls = %v, want %v", rig.runner.Calls, want)
	}
	rig.assertNothingReleased(t)
}

func TestClaimRereadCommandsAreBoundedButTheClaimIsNot(t *testing.T) {
	rig := newClaimRig(invalidConnection)
	rig.show("in_progress", "sched-bot")
	rig.actor("sched-bot")

	_ = rig.cli.Claim("tevel-x")

	for _, prefix := range [][]string{{"bd", "show"}, {"bd", "config"}} {
		got := rig.runner.OptionsMatching(prefix...)
		if len(got) != 1 || got[0].Timeout != claimRereadTimeout {
			t.Errorf("%v: %d calls, want one with Timeout %v", prefix, len(got), claimRereadTimeout)
		}
	}
	if got := rig.runner.OptionsMatching("bd", "update"); len(got) != 1 || got[0].Timeout != 0 {
		t.Errorf("claim: %d calls, want one at the default timeout", len(got))
	}
}

func TestClaimHeldByAnotherActorIsLeftAlone(t *testing.T) {
	rig := newClaimRig(invalidConnection)
	rig.show("in_progress", "someone-else")
	rig.actor("sched-bot")

	err := rig.cli.Claim("tevel-x")

	if !errors.Is(err, ErrTransport) || errors.Is(err, ErrClaimAdopted) {
		t.Errorf("err = %v, want transport and not adopted", err)
	}
	if !strings.Contains(err.Error(), `held by "someone-else"`) {
		t.Errorf("err = %q, want it to name the holder", err)
	}
	rig.assertNothingReleased(t)
}

func TestClaimThatDidNotLandIsNotAdoptedAndSkipsActorLookup(t *testing.T) {
	rig := newClaimRig(invalidConnection)
	rig.show("open", "")

	err := rig.cli.Claim("tevel-x")

	if !errors.Is(err, ErrTransport) || errors.Is(err, ErrClaimAdopted) {
		t.Errorf("err = %v, want transport and not adopted", err)
	}
	if !strings.Contains(err.Error(), "did not land") {
		t.Errorf("err = %q, want did not land", err)
	}
	if got := rig.runner.CallsMatching("bd", "config"); len(got) != 0 {
		t.Errorf("config calls = %v, want none", got)
	}
	rig.assertNothingReleased(t)
}

func TestClaimWhoseRereadFailsIsOutcomeUnknown(t *testing.T) {
	rig := newClaimRig(invalidConnection)
	rig.runner.Responses = append(rig.runner.Responses, process.Response{
		Prefix: showArgv, Result: process.CommandResult{ReturnCode: 1, Stderr: "boom"},
	})

	err := rig.cli.Claim("tevel-x")

	if !errors.Is(err, ErrTransport) || errors.Is(err, ErrClaimAdopted) {
		t.Errorf("err = %v, want transport and not adopted", err)
	}
	if !strings.Contains(err.Error(), "claim outcome unknown") {
		t.Errorf("err = %q, want outcome unknown", err)
	}
}

func TestClaimRefusalIsNotReread(t *testing.T) {
	rig := newClaimRig("already claimed by bob")

	err := rig.cli.Claim("tevel-x")

	if errors.Is(err, ErrTransport) {
		t.Errorf("err = %v, must not match ErrTransport", err)
	}
	if want := [][]string{claimArgv}; !reflect.DeepEqual(rig.runner.Calls, want) {
		t.Errorf("calls = %v, want only the claim", rig.runner.Calls)
	}
	result := process.CommandResult{Argv: claimArgv, ReturnCode: 1, Stderr: "already claimed by bob"}
	if want := errs.Beadsf("%s", result.Describe()).Error(); err.Error() != want {
		t.Errorf("err = %q, want the pre-change text %q", err, want)
	}
}

func TestClaimKilledAtItsTimeoutIsRead(t *testing.T) {
	rig := newClaimRig("")
	rig.runner.Responses[0].Result = process.CommandResult{ReturnCode: 127, TimedOutAfter: time.Second}
	rig.show("open", "")

	err := rig.cli.Claim("tevel-x")

	if !errors.Is(err, ErrTransport) {
		t.Errorf("err = %v, want ErrTransport", err)
	}
	if got := rig.runner.CallsMatching("bd", "show"); len(got) != 1 {
		t.Errorf("show calls = %v, want the re-read", got)
	}
}

func TestClaimNotedTextInArgvDoesNotClassifyAsTransport(t *testing.T) {
	runner := &process.RecordingRunner{}
	argv := []string{"bd", "update", "--claim", "--", "tevel-timeout"}
	runner.Responses = append(runner.Responses, process.Response{
		Prefix: argv, Result: process.CommandResult{ReturnCode: 1, Stderr: "refused"},
	})

	err := NewCLI(runner, "/work").Claim("tevel-timeout")

	if err == nil || errors.Is(err, ErrTransport) {
		t.Errorf("err = %v, want a plain refusal (the argv must not classify)", err)
	}
}

func TestClaimActorFallsBackToEnvThenGit(t *testing.T) {
	t.Run("BEADS_ACTOR", func(t *testing.T) {
		t.Setenv("BEADS_ACTOR", "env-bot")
		rig := newClaimRig(invalidConnection)
		rig.show("in_progress", "env-bot")
		rig.actor("")
		if err := rig.cli.Claim("tevel-x"); !errors.Is(err, ErrClaimAdopted) {
			t.Errorf("err = %v, want adopted via BEADS_ACTOR", err)
		}
	})
	t.Run("git user.name", func(t *testing.T) {
		t.Setenv("BEADS_ACTOR", "")
		rig := newClaimRig(invalidConnection)
		rig.show("in_progress", "git-bot")
		rig.actor("")
		rig.runner.Register([]string{"git", "config", "user.name"}, "git-bot\n", 0)

		if err := rig.cli.Claim("tevel-x"); !errors.Is(err, ErrClaimAdopted) {
			t.Errorf("err = %v, want adopted via git user.name", err)
		}
		got := rig.runner.OptionsMatching("git", "config")
		if len(got) != 1 || got[0].Cwd != "/work" || got[0].Timeout != claimRereadTimeout {
			t.Errorf("git: %d calls, want one with Cwd /work and Timeout %v", len(got), claimRereadTimeout)
		}
	})
	t.Run("USER", func(t *testing.T) {
		t.Setenv("BEADS_ACTOR", "")
		t.Setenv("USER", "login-bot")
		rig := newClaimRig(invalidConnection)
		rig.show("in_progress", "login-bot")
		rig.actor("")
		rig.runner.Responses = append(rig.runner.Responses, process.Response{
			Prefix: []string{"git", "config", "user.name"}, Result: process.CommandResult{ReturnCode: 1},
		})
		if err := rig.cli.Claim("tevel-x"); !errors.Is(err, ErrClaimAdopted) {
			t.Errorf("err = %v, want adopted via $USER", err)
		}
	})
}

func TestClaimWithNoResolvableActorIsNotAdopted(t *testing.T) {
	t.Setenv("BEADS_ACTOR", "")
	t.Setenv("USER", "")
	rig := newClaimRig(invalidConnection)
	rig.show("in_progress", "someone")
	rig.actor("")

	err := rig.cli.Claim("tevel-x")

	if !errors.Is(err, ErrTransport) || errors.Is(err, ErrClaimAdopted) {
		t.Errorf("err = %v, want transport and not adopted", err)
	}
	if !strings.Contains(err.Error(), "could not be resolved") {
		t.Errorf("err = %q, want actor-unresolved text", err)
	}
}

func TestClaimRereadWithObjectShapedAssigneeIsNotAdopted(t *testing.T) {
	rig := newClaimRig(invalidConnection)
	rig.runner.Register(showArgv, `[{"id":"tevel-x","status":"in_progress","assignee":{"id":"x"}}]`, 0)
	rig.actor("sched-bot")

	err := rig.cli.Claim("tevel-x")

	if !errors.Is(err, ErrTransport) || errors.Is(err, ErrClaimAdopted) {
		t.Errorf("err = %v, want transport and not adopted", err)
	}
}

func TestClaimRereadAcceptsABareObject(t *testing.T) {
	rig := newClaimRig(invalidConnection)
	rig.runner.Register(showArgv, `{"id":"tevel-x","status":"in_progress","assignee":"sched-bot"}`, 0)
	rig.actor("sched-bot")
	if err := rig.cli.Claim("tevel-x"); !errors.Is(err, ErrClaimAdopted) {
		t.Errorf("err = %v, want adopted", err)
	}
}

// A failed `bd config get actor` leaves the actor unresolved even when every
// fallback source names the assignee: a transport outage fails the config
// read together with the claim, so a fallback name was never used by bd.
func TestClaimWithFailedActorReadIsNotAdoptedDespiteFallbacks(t *testing.T) {
	t.Setenv("BEADS_ACTOR", "someone")
	t.Setenv("USER", "someone")
	rig := newClaimRig(invalidConnection)
	rig.show("in_progress", "someone")
	rig.runner.Responses = append(rig.runner.Responses, process.Response{
		Prefix: configArgv, Result: process.CommandResult{ReturnCode: 1, Stderr: invalidConnection},
	})
	rig.runner.Register([]string{"git", "config", "user.name"}, "someone\n", 0)

	err := rig.cli.Claim("tevel-x")

	if !errors.Is(err, ErrTransport) || errors.Is(err, ErrClaimAdopted) {
		t.Errorf("err = %v, want transport and not adopted", err)
	}
	if !strings.Contains(err.Error(), "could not be resolved") {
		t.Errorf("err = %q, want actor-unresolved text", err)
	}
}

// Each fallback source outranks the next: with both set to different names,
// only the higher-ranked one is the actor.
func TestClaimActorFallbackPrecedence(t *testing.T) {
	cases := []struct {
		name                   string
		config, env, git, user string
		winner                 string
	}{
		{"config over BEADS_ACTOR", "cfg-bot", "env-bot", "", "", "cfg-bot"},
		{"BEADS_ACTOR over git", "", "env-bot", "git-bot", "", "env-bot"},
		{"git over USER", "", "", "git-bot", "login-bot", "git-bot"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BEADS_ACTOR", tc.env)
			t.Setenv("USER", tc.user)
			rig := newClaimRig(invalidConnection)
			rig.show("in_progress", tc.winner)
			rig.actor(tc.config)
			rig.runner.Register([]string{"git", "config", "user.name"}, tc.git+"\n", 0)
			if err := rig.cli.Claim("tevel-x"); !errors.Is(err, ErrClaimAdopted) {
				t.Errorf("err = %v, want adopted as %q", err, tc.winner)
			}
		})
	}
}

func TestShowBoundedCapsTheReadButShowDoesNot(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register(showArgv, `[{"id":"tevel-x","status":"in_progress"}]`, 0)
	cli := NewCLI(runner, "/work")

	record, err := cli.ShowBounded("tevel-x")
	if err != nil || record.ID != "tevel-x" || record.Status != "in_progress" {
		t.Fatalf("ShowBounded = %+v, %v, want the in_progress record", record, err)
	}
	if _, err := cli.Show("tevel-x"); err != nil {
		t.Fatalf("Show: %v", err)
	}
	got := runner.OptionsMatching("bd", "show")
	if len(got) != 2 || got[0].Timeout != claimRereadTimeout || got[1].Timeout != 0 {
		timeouts := make([]time.Duration, len(got))
		for i, o := range got {
			timeouts[i] = o.Timeout
		}
		t.Errorf("show timeouts = %v, want ShowBounded at %v then Show at the default", timeouts, claimRereadTimeout)
	}
}
