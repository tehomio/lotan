package cli

import (
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
)

type conductOptionalFloat struct {
	value float64
	set   bool
}

func (v *conductOptionalFloat) String() string {
	if !v.set {
		return ""
	}
	return strconv.FormatFloat(v.value, 'g', -1, 64)
}

func (v *conductOptionalFloat) Type() string { return "float" }

func (v *conductOptionalFloat) Set(raw string) error {
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return err
	}
	v.value, v.set = value, true
	return nil
}

type conductOptionalInt struct {
	value int
	set   bool
}

func (v *conductOptionalInt) String() string {
	if !v.set {
		return ""
	}
	return strconv.Itoa(v.value)
}

func (v *conductOptionalInt) Type() string { return "int" }

func (v *conductOptionalInt) Set(raw string) error {
	value, err := strconv.Atoi(raw)
	if err != nil {
		return err
	}
	v.value, v.set = value, true
	return nil
}

func (f *conductFlags) register(fs *pflag.FlagSet) {
	fs.Var(&f.interval, "interval", "seconds between ticks")
	fs.IntVar(&f.maxTicks, "max-ticks", 0, "stop after N ticks (0 = forever)")
	fs.BoolVar(&f.noRevive, "no-revive", false, "")
	fs.BoolVar(&f.verbose, "verbose", false, "")
	fs.BoolVar(&f.noReload, "no-reload", false,
		"stay on the code this loop started with, even if it changes on disk")
}

func conductTickFlagSet(flags *conductTickFlags) *pflag.FlagSet {
	fs := newSubcommandFlags(tickSubcommand)
	fs.BoolVar(&flags.noRevive, "no-revive", false, "do not respawn lost panes")
	fs.BoolVar(&flags.verbose, "verbose", false,
		"list every skipped bead and archived run instead of summarising")
	return fs
}

func conductLoopFlagSet(flags *conductFlags) *pflag.FlagSet {
	fs := newSubcommandFlags(loopSubcommand)
	flags.register(fs)
	fs.StringVar(&flags.hubMode, "hub-mode", "",
		`"standalone" (select beads locally) or "worker" (run only lotan-server leases); overrides [server] mode`)
	return fs
}

func conductServeFlagSet(flags *conductServeFlags) *pflag.FlagSet {
	fs := newSubcommandFlags(serveSubcommand)
	flags.register(fs)
	fs.StringVar(&flags.tab, "tab", "",
		"base name of the tab this fleet's panes live in (default: the fleet's name, capitalized)")
	return fs
}

func conductAttachFlagSet(flags *conductAttachFlags) *pflag.FlagSet {
	fs := newSubcommandFlags(attachSubcommand)
	flags.register(fs)
	fs.Var(&flags.maxPriority, "max-priority", "lowest priority this fleet accepts (0-4); replaces [selection] max_priority for this fleet; omit to use the global cutoff")
	fs.StringVar(&flags.run, "run", "", "inspect or steer a worker run instead of attaching a conductor")
	fs.BoolVar(&flags.follow, "follow", false, "stream worker-stream.jsonl and pending prompts live (requires --run)")
	fs.StringVar(&flags.steer, "steer", "", "send one-shot steering text to a worker run via steer-*.json and exit (requires --run)")
	return fs
}

func tickUsage(w io.Writer) { conductUsage(w, tickSubcommand, "[--no-revive] [--verbose]") }
func loopUsage(w io.Writer) { conductUsage(w, loopSubcommand, "[conduct options]") }
func serveUsage(w io.Writer) {
	conductUsage(w, serveSubcommand, "[conduct options] [--tab TAB]")
}
func attachUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] %s [conduct options] [--max-priority N]\n       %s [options] %s --run RUN [--follow] [--steer TEXT]\n",
		config.Program, attachSubcommand, config.Program, attachSubcommand); err != nil {
		return
	}
}

func conductUsage(w io.Writer, name, suffix string) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] %s %s\n", config.Program, name, suffix); err != nil {
		return
	}
}
