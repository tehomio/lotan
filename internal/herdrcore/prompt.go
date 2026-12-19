package herdrcore

import (
	"sort"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// LaunchPrompt starts argv in a new detached hc terminal for a supervisor's
// prompt pane and returns its address:
//
//	hc run --bg --no-parent --json [--cwd=<cwd>]
//	  --label=lotan.prompt_supervisor=<id> --label=lotan.prompt_key=<key>
//	  --label=task=<name> [--label=herdr.space=<space>]
//	  --label=herdr.tab=<tab-id> -- argv...
//
// Unlike a worker or supervisor it is not started with --no-notify, so
// hc/herdr attention stays on. It never carries lotan.fleet, lotan.bead or
// lotan.supervisor, so it is neither a pane nor a fleet member and takes no
// max_panes slot. An empty or newline-carrying id, key or name is refused, as
// is an empty argv. The terminal's tab is named in herdr-app, best effort.
func (c *CLI) LaunchPrompt(supervisorID, key, name string, argv []string, cwd string) (string, error) {
	if err := checkValue("the prompt supervisor id", supervisorID); err != nil {
		return "", err
	}
	if err := checkValue("the prompt key", key); err != nil {
		return "", err
	}
	if err := checkValue("the prompt task name", name); err != nil {
		return "", err
	}
	if len(argv) == 0 {
		return "", errs.HerdrCoref("no command to run for prompt %s of supervisor %s", key, supervisorID)
	}
	space, err := c.resolveSpace()
	if err != nil {
		return "", err
	}
	tabID, err := c.newTabID()
	if err != nil {
		return "", err
	}
	args := []string{"run", "--bg", "--no-parent", "--json"}
	if cwd != "" {
		args = append(args, "--cwd="+cwd)
	}
	args = append(args,
		"--label="+labelArg(LabelPromptSupervisor, supervisorID),
		"--label="+labelArg(LabelPromptKey, key),
		"--label="+labelArg(LabelTask, name))
	if space != "" {
		args = append(args, "--label="+labelArg(LabelSpace, space))
	}
	args = append(args, "--label="+labelArg(LabelTab, tabID), "--")
	out, hcErr := c.run(append(args, argv...)...)
	if hcErr != nil {
		return "", hcErr.err
	}
	var rec terminalRecord
	if err := decode("run", out, &rec); err != nil {
		return "", err
	}
	if rec.Address == "" {
		return "", errs.HerdrCoref("hc run returned no terminal address")
	}
	c.nameInHerdrApp(multiplexer.TabID(tabID), name)
	return rec.Address, nil
}

// PromptLive reports whether paneID is a terminal hc still has running. A
// terminal that is gone or has finished is (false, nil).
func (c *CLI) PromptLive(paneID string) (bool, error) {
	return c.SupervisorLive(paneID)
}

// ClosePrompt releases a prompt terminal, live or finished. A terminal that
// is already gone is success; one without a non-empty lotan.prompt_key is
// refused and left alone.
func (c *CLI) ClosePrompt(paneID string) error {
	rec, found, err := c.get(paneID)
	if err != nil || !found {
		return err
	}
	if rec.Labels[LabelPromptKey] == "" {
		return errs.HerdrCoref("hc terminal %s is not a prompt terminal (it lacks %s); refusing to close it",
			paneID, LabelPromptKey)
	}
	return c.killAndRemove(paneID, rec.State)
}

// PromptTerminals maps lotan.prompt_key to the address of each local
// terminal labelled lotan.prompt_supervisor=<supervisorID>, live or
// finished (`hc ls --all --json --label=...`, then `hc get` of each), so a
// reconciler can adopt or close finished ones. Entries without a key and
// non-local addresses are skipped. When two terminals share a key the live
// one wins, else the first by address order.
func (c *CLI) PromptTerminals(supervisorID string) (map[string]string, error) {
	if err := checkValue("the prompt supervisor id", supervisorID); err != nil {
		return nil, err
	}
	entries, _, err := c.list("--all", "--label="+labelArg(LabelPromptSupervisor, supervisorID))
	if err != nil {
		return nil, err
	}
	sort.SliceStable(entries, func(i, j int) bool { return addressLess(entries[i].Address, entries[j].Address) })
	out := map[string]string{}
	liveKey := map[string]bool{}
	for _, entry := range entries {
		if !local(entry.Address) {
			continue
		}
		rec, found, err := c.get(entry.Address)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		key := rec.Labels[LabelPromptKey]
		if key == "" {
			continue
		}
		live := rec.State == stateLive
		if _, taken := out[key]; taken && (liveKey[key] || !live) {
			continue
		}
		out[key] = entry.Address
		liveKey[key] = live
	}
	return out, nil
}

// addressLess orders hc addresses ("t2" before "t10"): by number when both
// are "t<digits>", else as strings.
func addressLess(a, b string) bool {
	na, errA := strconv.Atoi(strings.TrimPrefix(a, "t"))
	nb, errB := strconv.Atoi(strings.TrimPrefix(b, "t"))
	if errA == nil && errB == nil && na != nb {
		return na < nb
	}
	return a < b
}
