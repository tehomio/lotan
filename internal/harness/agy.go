package harness

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// EnvAgyFamily names the model family ("gemini" or "claude") an agy pane is
// routed to; the agy adapter exports it from the launch provider.
const EnvAgyFamily = "LOTAN_AGY_FAMILY"

const (
	agySubcommand        = "acp"
	agyProcessPerSession = "--process-per-session"
	agyModelFlag         = "--model"
	agyEffortFlag        = "--effort"
	agyAddDirFlag        = "--add-dir"
)

// agyValueFlags are the `agy acp` flags that take a separate value argument,
// so the value is never mistaken for the trailing initial prompt. Any other
// flag is boolean, or carries its value as --flag=value.
var agyValueFlags = map[string]bool{
	"--agent":        true,
	agyAddDirFlag:    true,
	"--gemini-dir":   true,
	"--app-data-dir": true,
	agyModelFlag:     true,
	agyEffortFlag:    true,
}

// agyAdapter is the Antigravity CLI (`agy acp`). It launches one agy process
// per ACP session, exports the model family of the routed provider, and a
// consumer launch adds the rendered root, when it exists, to the session's
// workspace directories. agy has no [providers.*] backend mapping.
type agyAdapter struct{}

func (agyAdapter) Kind() HarnessKind { return KindAgy }

func (agyAdapter) BuildLaunch(tmpl []string, lc LaunchContext) ([]string, map[string]string, error) {
	if err := requireAgyACPTemplate(tmpl); err != nil {
		return nil, nil, err
	}
	var flags []string
	if !slices.Contains(tmpl[2:], agyProcessPerSession) {
		flags = append(flags, agyProcessPerSession)
	}
	if dir := renderedDir(lc, "."); dir != "" {
		flags = append(flags, agyAddDirFlag, dir)
	}
	argv, _, err := build(tmpl[1:], lc.Fields, flags, nil)
	if err != nil {
		return nil, nil, err
	}
	// build treats its first template element as the executable; the real
	// executable and the acp subcommand lead the argv, ahead of the flags.
	argv = append([]string{tmpl[0]}, argv...)
	if slices.ContainsFunc(argv[2:], config.IsAgyServerFlag) {
		return nil, nil, errors.New("harness: agy acp must not pass --server")
	}
	return argv, agyEnv(lc), nil
}

func (agyAdapter) ParseUsage(runDir string) (map[string]any, error) { return readUsage(runDir) }

// agyEnv is the environment an agy pane needs: the model family of its
// provider, when the provider is an agy one.
func agyEnv(lc LaunchContext) map[string]string {
	if family := agyFamily(lc.Provider); family != "" {
		return map[string]string{EnvAgyFamily: family}
	}
	return nil
}

// AgyFamily maps an agy provider (or one of its account slots) to its
// agy-tiers.toml model family ("gemini" or "claude"); "" for any other
// provider.
func AgyFamily(provider string) string { return agyFamily(provider) }

// agyFamily maps an agy provider (or one of its account slots) to its model
// family; "" for any other provider.
func agyFamily(provider string) string {
	for p, family := range map[string]string{events.ProviderAgyGemini: "gemini", events.ProviderAgyClaude: "claude"} {
		if provider == p || strings.HasPrefix(provider, p+"-account-") {
			return family
		}
	}
	return ""
}

// requireAgyACPTemplate checks a command template starts `agy acp` and passes
// no --server.
func requireAgyACPTemplate(tmpl []string) error {
	if len(tmpl) == 0 {
		return errors.New("harness: empty command template")
	}
	if filepath.Base(tmpl[0]) != config.WorkerHarnessAgy {
		return fmt.Errorf("harness: agy command must start with agy, not %q", tmpl[0])
	}
	if len(tmpl) < 2 || tmpl[1] != agySubcommand {
		return errors.New("harness: agy command must run the acp subcommand (agy acp ...)")
	}
	if slices.ContainsFunc(tmpl[2:], config.IsAgyServerFlag) {
		return errors.New("harness: agy acp must not pass --server")
	}
	return nil
}

// AgyACPLaunchSpec is a worker's expanded `agy acp` argv split into what the
// lotan worker ACP runner needs.
type AgyACPLaunchSpec struct {
	// SubprocessArgv is the real `agy acp ...` command: the executable, acp,
	// and its flags, with --process-per-session present exactly once. It
	// carries neither --model/--effort nor the prompt.
	SubprocessArgv []string
	// Model is --model's value (applied over ACP session/set_model); Effort is
	// --effort's value. Both are "" when not passed.
	Model, Effort string
	// InitialPrompt is the trailing positional argument(s) joined by a space,
	// sent over ACP session/prompt.
	InitialPrompt string
}

// ParseAgyACPWorkerArgv splits an expanded agy worker argv (agy acp [flags]
// [prompt...]) into an AgyACPLaunchSpec. --model and --effort are accepted as
// `--flag value` or `--flag=value`; a "--" ends the flags. The first argument
// that is neither a flag nor a flag's value starts the prompt, which runs to
// the end of argv. --server is refused.
func ParseAgyACPWorkerArgv(argv []string) (AgyACPLaunchSpec, error) {
	if err := requireAgyACPTemplate(argv); err != nil {
		return AgyACPLaunchSpec{}, err
	}
	spec := AgyACPLaunchSpec{SubprocessArgv: []string{argv[0], agySubcommand}}
	rest := argv[2:]
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if arg == "--" {
			spec.InitialPrompt = strings.Join(rest[i+1:], " ")
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			spec.InitialPrompt = strings.Join(rest[i:], " ")
			break
		}
		name, value, inline := strings.Cut(arg, "=")
		if agyValueFlags[name] && !inline {
			if i+1 >= len(rest) {
				return AgyACPLaunchSpec{}, fmt.Errorf("harness: agy flag %s needs a value", name)
			}
			i++
			value = rest[i]
		}
		switch name {
		case agyModelFlag:
			spec.Model = value
		case agyEffortFlag:
			spec.Effort = value
		default:
			if arg == agyProcessPerSession && slices.Contains(spec.SubprocessArgv[2:], arg) {
				continue
			}
			spec.SubprocessArgv = append(spec.SubprocessArgv, arg)
			if agyValueFlags[name] && !inline {
				spec.SubprocessArgv = append(spec.SubprocessArgv, value)
			}
		}
	}
	if !slices.Contains(spec.SubprocessArgv[2:], agyProcessPerSession) {
		spec.SubprocessArgv = append(spec.SubprocessArgv, agyProcessPerSession)
	}
	return spec, nil
}
