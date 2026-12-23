package hubdispatch

import (
	"fmt"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubstore"
)

// errUnreachable is the incident's error: Dolt restarting under the hub.
var errUnreachable = fmt.Errorf("dolt schema probe: %w", beads.ErrUnreachable)

// outageTracker wraps a tracker whose operations named in fail return that
// error (errUnreachable for an outage). Listings
// (Ready, Unfinished, Children) still answer, so dispatch carries on. It
// hides the wrapped tracker's beads.Creator: use it for builds and
// escalations, not remediation.
type outageTracker struct {
	beads.Client
	fails map[string]error // op name ("StatusOf", "Close", "Release") -> its error
}

func (o *outageTracker) fail(op string) error { return o.fails[op] }

func (o *outageTracker) StatusOf(id string) (string, error) {
	if err := o.fail("StatusOf"); err != nil {
		return "", err
	}
	return o.Client.StatusOf(id)
}

func (o *outageTracker) Close(id, reason string) error {
	if err := o.fail("Close"); err != nil {
		return err
	}
	return o.Client.Close(id, reason)
}

func (o *outageTracker) Release(id, reason string) error {
	if err := o.fail("Release"); err != nil {
		return err
	}
	return o.Client.Release(id, reason)
}

// withOutage routes every tracker through one outageTracker controlled by
// fails.
func withOutage(fails map[string]error) func(*Options) {
	return func(o *Options) {
		orig := o.Trackers
		o.Trackers = func(repo hubstore.Repo) (beads.Client, error) {
			tr, err := orig(repo)
			if err != nil {
				return nil, err
			}
			return &outageTracker{Client: tr, fails: fails}, nil
		}
	}
}
