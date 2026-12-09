package herdrcore

import (
	"bytes"
	"encoding/json"
	"strconv"
	"sync"

	"github.com/tehomio/lotan/internal/process"
)

var _ process.Runner = (*FakeHC)(nil)

// fakeNoWindowStderr is the stderr of FakeHC's herdr-app no-window reply:
// the line herdr-app 0.1.15 was measured to print (exit 2, empty stdout) when
// no Herdr window answers, socket path included, copied from
// internal/herdrapp/testdata/status-no-window-no-such-file.stderr.
const fakeNoWindowStderr = "herdr-app: no Herdr window at /tmp/herdrapp-measure/absent/herdr-app.sock: " +
	"No such file or directory (os error 2)\n"

// fakeNoWindowExit is the exit code of that reply.
const fakeNoWindowExit = 2

// fakeWindowStatus is FakeHC's `herdr-app status` stdout when a test has
// enabled a window. It is authored filler: no reply with a window present
// was ever measured, and nothing parses it.
const fakeWindowStatus = "FakeHC: a herdr-app window is open\n"

// herdrAppBin is the herdr-app executable as internal/herdrapp runs it.
const herdrAppBin = "herdr-app"

// FakeTerminal is one hc terminal as FakeHC holds it. Terminals returns
// copies, so changing one never changes the fake.
type FakeTerminal struct {
	// Address is the terminal's hc address: "t1", "t2", ... in creation
	// order, never reused.
	Address string
	// Name is the terminal's unique name, "" when it has none.
	Name string
	// Labels are the terminal's key=value labels; `hc label key=` removes one.
	Labels map[string]string
	// Argv and Cwd are what `hc run` was given (nil and "" for a terminal
	// AddTerminal seeded).
	Argv []string
	Cwd  string
	// Alive is false once the terminal's program has finished (`hc kill`
	// or Finish). A removed terminal is not in Terminals at all.
	Alive bool
	// NoParent and Notify record `hc run --no-parent` and the absence of
	// `--no-notify`.
	NoParent bool
	Notify   bool
	// Sent is every text `hc send` pasted into it, in order.
	Sent []string
	// Screen is what `hc read` prints (SetScreen).
	Screen string
}

// FakeHC is a stateful in-memory hc core plus a herdr-app binary, answering
// at the process.Runner boundary: it implements Run for every hc and
// herdr-app command the herdrcore client issues, so tests drive the real
// *CLI over it and never script hc argv or JSON by hand.
//
// What it simulates:
//
//   - hc ls, get, run, label, kill, rm, read, send and server status, shaped
//     like the hc 0.1.20 replies in testdata: ls prints no labels, get prints
//     a terminal object with labels (run prints the same object, following
//     hc's API schema), a failure prints {"error":{"hint","kind","message"}}
//     on stderr, and a gone terminal is kind not_found with exit 3. Options
//     are accepted as "--flag value" or "--flag=value", and "--" ends them;
//     any other option, --session included, is a usage error (exit 2). run
//     refuses a name a live terminal holds (kind name_taken), label key=
//     removes a label, kill finishes a terminal, send refuses a finished one,
//     rm refuses a live one (kind live), and ls filters by --label and hides
//     finished terminals unless --all. Waiting, templates, machines and notes
//     are not modelled.
//   - herdr-app status and herdr-app do: unless a test enables a window
//     (SetWindow), both answer the measured no-window reply: exit 2, empty
//     stdout, and stderr "herdr-app: no Herdr window at <socket path>: No
//     such file or directory (os error 2)". With a window, status exits 0 with
//     filler stdout and empty stderr, and do exits 0. It holds no
//     classification logic: internal/herdrapp alone reads these replies.
//
// Like process.Default, Run returns a non-zero result as a
// *process.CommandFailed carrying it unless Options.NoCheck is set. Every
// call is recorded (Calls). Options other than NoCheck are ignored. It is
// safe for concurrent use.
type FakeHC struct {
	mu        sync.Mutex
	terminals []*FakeTerminal
	nextAddr  int
	calls     [][]string
	window    bool
	down      bool
	restarts  int
}

// NewFakeHC returns an empty core: no terminals, no herdr-app window.
func NewFakeHC() *FakeHC {
	return &FakeHC{}
}

// AddTerminal seeds a live terminal with name ("" for none) and a copy of
// labels, and returns its address.
func (f *FakeHC) AddTerminal(name string, labels map[string]string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.add(name, copyLabels(labels), nil, "").Address
}

// Terminals returns a copy of every terminal not yet removed, in creation
// order.
func (f *FakeHC) Terminals() []FakeTerminal {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]FakeTerminal, 0, len(f.terminals))
	for _, t := range f.terminals {
		c := *t
		c.Labels = copyLabels(t.Labels)
		c.Argv = append([]string(nil), t.Argv...)
		c.Sent = append([]string(nil), t.Sent...)
		out = append(out, c)
	}
	return out
}

// Calls returns a copy of every argv Run was given, in order.
func (f *FakeHC) Calls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

// SetWindow switches whether a herdr-app window answers.
func (f *FakeHC) SetWindow(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.window = on
}

// SetDown makes every hc command fail as an unreachable core would (exit 1,
// kind unavailable) until it is called with false.
func (f *FakeHC) SetDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// RestartCore restarts the core process: hc server status reports a new
// holder.instance under the same core.id. Terminals survive.
func (f *FakeHC) RestartCore() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts++
}

// Finish ends a terminal's program, as if it exited: it stays, finished,
// until `hc rm`.
func (f *FakeHC) Finish(address string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := f.find(address); t != nil {
		t.Alive = false
	}
}

// SetScreen sets what `hc read` prints for a terminal.
func (f *FakeHC) SetScreen(address, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := f.find(address); t != nil {
		t.Screen = text
	}
}

// Run answers one hc or herdr-app command; see FakeHC.
func (f *FakeHC) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	f.mu.Lock()
	call := append([]string(nil), argv...)
	f.calls = append(f.calls, call)
	var result process.CommandResult
	switch {
	case len(call) > 0 && call[0] == Bin:
		result = f.hc(call[1:])
	case len(call) > 0 && call[0] == herdrAppBin:
		result = f.herdrApp(call[1:])
	default:
		result = process.CommandResult{ReturnCode: 127, Stderr: "FakeHC runs only hc and herdr-app\n"}
	}
	f.mu.Unlock()
	result.Argv = append([]string(nil), call...)
	if !opts.NoCheck && !result.OK() {
		return result, &process.CommandFailed{Result: result}
	}
	return result, nil
}

// herdrApp answers `herdr-app status` and `herdr-app do ...`.
func (f *FakeHC) herdrApp(args []string) process.CommandResult {
	if len(args) == 0 || (args[0] != "status" && args[0] != "do") {
		return process.CommandResult{ReturnCode: 2, Stderr: "herdr-app: FakeHC models only status and do\n"}
	}
	if !f.window {
		return process.CommandResult{ReturnCode: fakeNoWindowExit, Stderr: fakeNoWindowStderr}
	}
	if args[0] == "status" {
		return process.CommandResult{Stdout: fakeWindowStatus}
	}
	return process.CommandResult{}
}

// add appends a live terminal. f.mu must be held.
func (f *FakeHC) add(name string, labels map[string]string, argv []string, cwd string) *FakeTerminal {
	f.nextAddr++
	t := &FakeTerminal{
		Address: "t" + strconv.Itoa(f.nextAddr), Name: name, Labels: labels, Argv: argv, Cwd: cwd,
		Alive: true, Notify: true,
	}
	f.terminals = append(f.terminals, t)
	return t
}

// find is the terminal an address or name names: an address first, then a
// live terminal's name, then a finished one's. f.mu must be held.
func (f *FakeHC) find(ref string) *FakeTerminal {
	var byName *FakeTerminal
	for _, t := range f.terminals {
		if t.Address == ref {
			return t
		}
		if t.Name != "" && t.Name == ref && (byName == nil || t.Alive) {
			byName = t
		}
	}
	return byName
}

func copyLabels(labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		out[k] = v
	}
	return out
}

// fakeJSON renders v the way hc prints JSON: one compact line, no HTML
// escaping.
func fakeJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic("FakeHC: " + err.Error())
	}
	return buf.String()
}
