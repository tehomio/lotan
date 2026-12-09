package herdrcore

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/process"
)

// fakeValueFlags take a value; fakeBoolFlags do not. Any other option is a
// usage error, as in hc.
var (
	fakeValueFlags = map[string]bool{
		"name": true, "cwd": true, "label": true, "on": true, "parent": true, "timeout": true,
		"lines": true, "if": true,
	}
	fakeBoolFlags = map[string]bool{
		"json": true, "all": true, "bg": true, "no-parent": true, "no-notify": true, "outlive-parent": true,
		"rm": true, "keep": true, "force": true, "wait": true,
	}
	// fakeNameShape is hc's rule for a terminal name.
	fakeNameShape = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
)

// fakeArgs is one parsed hc command line.
type fakeArgs struct {
	values      map[string][]string
	bools       map[string]bool
	positionals []string
}

// parseFakeArgs parses options and positionals. "--" ends options; for run,
// so does the first positional (its argv is everything after).
func parseFakeArgs(verb string, args []string) (fakeArgs, error) {
	p := fakeArgs{values: map[string][]string{}, bools: map[string]bool{}}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			p.positionals = append(p.positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "--") || arg == "-" {
			p.positionals = append(p.positionals, arg)
			if verb == "run" {
				p.positionals = append(p.positionals, args[i+1:]...)
				break
			}
			continue
		}
		key, value, hasValue := strings.Cut(arg[2:], "=")
		switch {
		case fakeBoolFlags[key] && !hasValue:
			p.bools[key] = true
		case fakeValueFlags[key] && hasValue:
			p.values[key] = append(p.values[key], value)
		case fakeValueFlags[key] && i+1 < len(args):
			i++
			p.values[key] = append(p.values[key], args[i])
		default:
			return p, fmt.Errorf("unexpected argument '%s' found", arg)
		}
	}
	return p, nil
}

// fakeLabel splits one K=V at its first "="; an empty key is refused.
func fakeLabel(arg string) (string, string, error) {
	key, value, ok := strings.Cut(arg, "=")
	if !ok || key == "" {
		return "", "", fmt.Errorf("invalid value '%s' for '--label <K=V>': expected key=value, got %q", arg, arg)
	}
	return key, value, nil
}

// fakeErrorBody is the object under "error" in hc's failure reply.
type fakeErrorBody struct {
	Hint    string `json:"hint"`
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// fakeError is hc's failure reply: its JSON error on stderr.
func fakeError(code int, kind, message, hint string) process.CommandResult {
	return process.CommandResult{ReturnCode: code, Stderr: fakeJSON(struct {
		Error fakeErrorBody `json:"error"`
	}{fakeErrorBody{Hint: hint, Kind: kind, Message: message}})}
}

func fakeUsage(message string) process.CommandResult {
	return fakeError(2, "usage", message, "see `hc --help`")
}

// fakeNotFound is hc's measured reply for a terminal that does not exist.
func fakeNotFound(ref string) process.CommandResult {
	return fakeError(3, "not_found", fmt.Sprintf("no terminal %q", ref), "see `hc ls --all`")
}

func fakeOK(v any) process.CommandResult {
	return process.CommandResult{Stdout: fakeJSON(v)}
}

// fakeTerminalJSON is a terminal as `hc get --json` prints it.
type fakeTerminalJSON struct {
	Address       string            `json:"address"`
	Argv          []string          `json:"argv"`
	Cwd           string            `json:"cwd"`
	DieWithParent bool              `json:"die_with_parent"`
	Labels        map[string]string `json:"labels"`
	Name          *string           `json:"name"`
	Notify        bool              `json:"notify"`
	Parent        *string           `json:"parent"`
	State         string            `json:"state"`
}

// fakeListEntry is a terminal as `hc ls --json` prints it: no labels.
type fakeListEntry struct {
	Address string `json:"address"`
	Agent   string `json:"agent"`
	Cwd     string `json:"cwd"`
	Name    string `json:"name,omitempty"`
	State   string `json:"state"`
	Turn    int    `json:"turn"`
}

func fakeState(t *FakeTerminal) string {
	if t.Alive {
		return "live"
	}
	return "finished"
}

func fakeTerminalOf(t *FakeTerminal) fakeTerminalJSON {
	out := fakeTerminalJSON{
		Address: t.Address, Argv: append([]string{}, t.Argv...), Cwd: t.Cwd, Labels: copyLabels(t.Labels),
		Notify: t.Notify, State: fakeState(t),
	}
	if t.Name != "" {
		name := t.Name
		out.Name = &name
	}
	return out
}

// hc answers one hc command. f.mu must be held.
func (f *FakeHC) hc(args []string) process.CommandResult {
	if f.down {
		return fakeError(1, "unavailable", "the hc core is not running (FakeHC is down)", "see `hc server status`")
	}
	if len(args) == 0 {
		return fakeUsage("a command is required")
	}
	verb, rest := args[0], args[1:]
	if verb == "server" {
		if len(rest) == 0 || rest[0] != "status" {
			return fakeUsage("FakeHC models only hc server status")
		}
		verb, rest = "server status", rest[1:]
	}
	p, err := parseFakeArgs(verb, rest)
	if err != nil {
		return fakeUsage(err.Error())
	}
	switch verb {
	case "server status":
		return f.status()
	case "ls":
		return f.ls(p)
	case "run":
		return f.run(p)
	}
	if len(p.positionals) == 0 {
		return fakeUsage("FakeHC needs the terminal named explicitly")
	}
	t := f.find(p.positionals[0])
	if t == nil {
		return fakeNotFound(p.positionals[0])
	}
	switch verb {
	case "get":
		return fakeOK(fakeTerminalOf(t))
	case "label":
		return f.label(t, p.positionals[1:])
	case "kill":
		t.Alive = false
		return fakeOK(fakeTerminalOf(t))
	case "rm":
		return f.rm(t)
	case "read":
		return process.CommandResult{Stdout: t.Screen}
	case "send":
		if len(p.positionals) != 2 {
			return fakeUsage("hc send takes a terminal and one text")
		}
		if !t.Alive {
			return fakeError(1, "finished", fmt.Sprintf("terminal %s has finished", t.Address), "")
		}
		t.Sent = append(t.Sent, p.positionals[1])
		return fakeOK(map[string]string{"address": t.Address})
	}
	return fakeUsage(fmt.Sprintf("unrecognized subcommand '%s'", verb))
}

func (f *FakeHC) status() process.CommandResult {
	live := 0
	for _, t := range f.terminals {
		if t.Alive {
			live++
		}
	}
	holder := map[string]any{
		"current": true, "instance": fmt.Sprintf("fakehc-holder-%d", f.restarts), "pid": 2, "terminals": live,
	}
	return fakeOK(map[string]any{
		"core":    map[string]string{"id": "fakehc-core", "name": "fakehc"},
		"holder":  holder,
		"holders": []any{holder},
		"live":    live, "finished": len(f.terminals) - live, "pid": 1, "uptime_ms": 1, "version": "0.1.20",
	})
}

func (f *FakeHC) ls(p fakeArgs) process.CommandResult {
	filters := map[string]string{}
	for _, arg := range p.values["label"] {
		key, value, err := fakeLabel(arg)
		if err != nil {
			return fakeUsage(err.Error())
		}
		filters[key] = value
	}
	entries := []fakeListEntry{}
	hidden := 0
	for _, t := range f.terminals {
		match := true
		for k, v := range filters {
			if got, ok := t.Labels[k]; !ok || got != v {
				match = false
			}
		}
		if !match {
			continue
		}
		if !t.Alive && !p.bools["all"] {
			hidden++
			continue
		}
		agent := "zsh"
		if len(t.Argv) > 0 {
			agent = path.Base(t.Argv[0])
		}
		entries = append(entries, fakeListEntry{
			Address: t.Address, Agent: agent, Cwd: t.Cwd, Name: t.Name, State: fakeState(t),
		})
	}
	return fakeOK(struct {
		HiddenFinished int             `json:"hidden_finished"`
		Terminals      []fakeListEntry `json:"terminals"`
	}{hidden, entries})
}

func (f *FakeHC) run(p fakeArgs) process.CommandResult {
	name := ""
	if names := p.values["name"]; len(names) > 0 {
		name = names[len(names)-1]
		if !fakeNameShape.MatchString(name) {
			return fakeError(2, "invalid_params", fmt.Sprintf("invalid name %q", name), "1-32 of a-z 0-9 - _")
		}
		for _, t := range f.terminals {
			if t.Alive && t.Name == name {
				return fakeError(1, "name_taken", fmt.Sprintf("a live terminal is named %q", name), "")
			}
		}
	}
	labels := map[string]string{}
	for _, arg := range p.values["label"] {
		key, value, err := fakeLabel(arg)
		if err != nil {
			return fakeUsage(err.Error())
		}
		labels[key] = value
	}
	cwd := ""
	if cwds := p.values["cwd"]; len(cwds) > 0 {
		cwd = cwds[len(cwds)-1]
	}
	t := f.add(name, labels, append([]string(nil), p.positionals...), cwd)
	t.NoParent = p.bools["no-parent"]
	t.Notify = !p.bools["no-notify"]
	return fakeOK(fakeTerminalOf(t))
}

func (f *FakeHC) label(t *FakeTerminal, pairs []string) process.CommandResult {
	if len(pairs) == 0 {
		return fakeUsage("hc label needs at least one key=value")
	}
	for _, pair := range pairs {
		if _, _, err := fakeLabel(pair); err != nil {
			return fakeUsage(err.Error())
		}
	}
	for _, pair := range pairs {
		key, value, _ := fakeLabel(pair)
		if value == "" {
			delete(t.Labels, key)
			continue
		}
		t.Labels[key] = value
	}
	return fakeOK(fakeTerminalOf(t))
}

func (f *FakeHC) rm(t *FakeTerminal) process.CommandResult {
	if t.Alive {
		return fakeError(1, "live", fmt.Sprintf("terminal %s is live: kill it first", t.Address), "see `hc kill`")
	}
	for i, x := range f.terminals {
		if x == t {
			f.terminals = append(f.terminals[:i], f.terminals[i+1:]...)
			break
		}
	}
	return fakeOK(map[string]string{"removed": t.Address})
}
