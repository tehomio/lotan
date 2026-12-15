package herdrcore

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/term"
)

// errorCap caps hc-supplied text interpolated into an error, in code points.
const errorCap = 200

// The hc error kinds this package acts on.
const (
	kindNotFound  = "not_found"
	kindNameTaken = "name_taken"
	kindLive      = "live"
)

// hcError is a failed hc verb: kind is hc's error kind ("" when stderr was
// not hc's JSON error), err the errs.HerdrCoref to return.
type hcError struct {
	kind string
	err  error
}

// run runs `hc <args...>` with zero-valued Options (checked, default timeout,
// inherited environment) and returns its stdout. A failure carrying hc's JSON
// error becomes errs.HerdrCoref("hc <verb>: <message> (<kind>)"), message and
// kind scrubbed and capped because hc echoes caller text there; any other
// non-zero exit becomes errs.HerdrCoref with the result's Describe text; any
// other runner error is wrapped with errs.KindHerdrCore. The kind is returned
// so a caller can tolerate one without matching message text.
func (c *CLI) run(args ...string) (string, *hcError) {
	verb := args[0]
	argv := append([]string{Bin}, args...)
	result, err := c.runner.Run(argv, process.Options{})
	if err == nil {
		return result.Stdout, nil
	}
	var failed *process.CommandFailed
	if !errors.As(err, &failed) {
		return "", &hcError{err: errs.Wrap(errs.KindHerdrCore, err, "hc %s failed", verb)}
	}
	var reply struct {
		Error *struct {
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(failed.Result.Stderr), &reply) == nil && reply.Error != nil && reply.Error.Kind != "" {
		return "", &hcError{kind: reply.Error.Kind, err: errs.HerdrCoref("hc %s: %s (%s)", verb,
			term.Head(term.ScrubName(reply.Error.Message), errorCap),
			term.Head(term.ScrubName(reply.Error.Kind), errorCap))}
	}
	return "", &hcError{err: errs.HerdrCoref("%s", failed.Result.Describe())}
}

// decode unmarshals one hc JSON reply into into. A reply that is not JSON,
// carries trailing data or does not fit is refused (json.Unmarshal, never a
// streaming decoder, which would ignore trailing data).
func decode(verb, stdout string, into any) error {
	if err := json.Unmarshal([]byte(stdout), into); err != nil {
		return errs.HerdrCoref("hc %s returned a reply shachar cannot read: %v (%q)", verb, err,
			term.Head(stdout, errorCap))
	}
	return nil
}

// terminalRecord is the part of an `hc get --json` (or `hc run --json`)
// terminal object this package reads.
type terminalRecord struct {
	Address string            `json:"address"`
	State   string            `json:"state"`
	Labels  map[string]string `json:"labels"`
	// lotan is set by get: the terminal carries lotan.fleet, and Labels has
	// been normalized (normalizeLabels).
	lotan bool
}

// stateLive is a terminal whose program still runs.
const stateLive = "live"

// get reads one terminal. found is false when hc reports it gone.
func (c *CLI) get(address string) (rec terminalRecord, found bool, err error) {
	out, hcErr := c.run("get", "--json", "--", address)
	if hcErr != nil {
		if hcErr.kind == kindNotFound {
			return terminalRecord{}, false, nil
		}
		return terminalRecord{}, false, hcErr.err
	}
	if err := decode("get", out, &rec); err != nil {
		return terminalRecord{}, false, err
	}
	if rec.Address == "" {
		return terminalRecord{}, false, errs.HerdrCoref("hc get %s returned no address", address)
	}
	rec.Labels, rec.lotan = normalizeLabels(rec.Labels)
	return rec, true, nil
}

// randomHex is n random bytes as lowercase hex.
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", errs.Wrap(errs.KindHerdrCore, err, "no randomness for an hc id")
	}
	return hex.EncodeToString(b), nil
}

// randomName is a worker terminal name: "sh-" + 12 lowercase hex digits,
// inside hc's 1-32 of [a-z0-9_-].
func randomName() (string, error) {
	h, err := randomHex(6)
	if err != nil {
		return "", err
	}
	return "sh-" + h, nil
}

// randomTabID is a tab id: "tab-" + 16 lowercase hex digits, never decimal.
func randomTabID() (string, error) {
	h, err := randomHex(8)
	if err != nil {
		return "", err
	}
	return "tab-" + h, nil
}

// labelArg is one key=value argument of hc label or hc run --label.
func labelArg(key, value string) string {
	return key + "=" + value
}
