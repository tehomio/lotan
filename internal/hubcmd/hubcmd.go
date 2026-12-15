// Package hubcmd is the body of the lotan-server binary (and of its Expand
// alias, shachar-server): the hub lotan loops register with over gRPC and the
// web dashboard reads. `lotan-server serve` serves gRPC, the JSON API, the
// event stream, terminal attach and the dashboard on one port; `--version`
// prints the release version. cmd/lotan-server and cmd/shachar-server are thin
// main packages that stamp the release version and call Main.
package hubcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubui"
	"github.com/tehomio/lotan/internal/hubversion"
)

// version is the build version the thin main package hands to Main (stamped
// there by the release build, -ldflags "-X main.version=...").
var version = "dev"

// program is the binary name in usage and diagnostics: lotan-server, or
// shachar-server when run through the Expand alias.
var program = "lotan-server"

// Program names Main accepts.
const (
	Program       = "lotan-server"
	LegacyProgram = "shachar-server"
)

// serverEnv is one environment variable that sets a serve default: the
// canonical LOTAN_SERVER_* spelling wins over the legacy SHACHAR_SERVER_* one
// during Expand (config.LookupEnv). An explicit flag wins over both.
type serverEnv struct{ canonical, legacy string }

func (e serverEnv) get() (value, name string) { return config.LookupEnv(e.canonical, e.legacy) }

func (e serverEnv) String() string { return e.canonical + " (or " + e.legacy + ")" }

// Environment variables that set serve's defaults.
var (
	envListen      = serverEnv{"LOTAN_SERVER_LISTEN", "SHACHAR_SERVER_LISTEN"}
	envUIDir       = serverEnv{"LOTAN_SERVER_UI_DIR", "SHACHAR_SERVER_UI_DIR"}
	envStaleAfter  = serverEnv{"LOTAN_SERVER_STALE_AFTER", "SHACHAR_SERVER_STALE_AFTER"}
	envForgetAfter = serverEnv{"LOTAN_SERVER_FORGET_AFTER", "SHACHAR_SERVER_FORGET_AFTER"}
	envTokenFile   = serverEnv{"LOTAN_SERVER_TOKEN_FILE", "SHACHAR_SERVER_TOKEN_FILE"}
)

// defaultListen is loopback-only: exposing the hub beyond this machine is an
// explicit --listen choice.
const defaultListen = config.DefaultServerAddress

// Main runs the hub command named name (Program or LegacyProgram) on the
// process arguments with the build version v, until SIGINT or SIGTERM, and
// returns the process exit code.
func Main(name, v string) int {
	program = name
	if v != "" {
		version = v
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, os.Args[1:], os.Stdout, os.Stderr, nil)
}

// run is the whole command. ready, when non-nil, receives the listening
// address once serve is listening.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, ready func(net.Addr)) int {
	if len(args) > 0 && args[0] == "serve" {
		return serve(ctx, args[1:], stderr, ready)
	}
	flags := pflag.NewFlagSet(program, pflag.ContinueOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print the version and exit")
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "usage: %[1]s --version\n       %[1]s serve [flags]\n\n"+
			"%[1]s %[2]s hosts %[3]s for clients >= %[4]s.\n",
			program, version, hubpb.HubService_ServiceDesc.ServiceName, hubversion.Min())
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintln(stderr, program+":", err)
		flags.Usage()
		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	}
	flags.Usage()
	return 2
}

func envDuration(e serverEnv, def time.Duration) (time.Duration, error) {
	v, name := e.get()
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return d, nil
}

func envString(e serverEnv, def string) string {
	if v, _ := e.get(); v != "" {
		return v
	}
	return def
}

func serve(ctx context.Context, args []string, stderr io.Writer, ready func(net.Addr)) int {
	usageErr := func(flags *pflag.FlagSet, err error) int {
		_, _ = fmt.Fprintln(stderr, program+" serve:", err)
		flags.Usage()
		return 2
	}
	flags := pflag.NewFlagSet(program+" serve", pflag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "usage: %s serve [flags]\n\n"+
			"Serve gRPC, the JSON API, the event stream, terminal attach and the dashboard on one port.\n"+
			"Every /api/ request and gRPC call needs the bearer token in --token-file (created 0600 when missing)\n"+
			"unless --insecure-no-auth is given.\n"+
			"Defaults come from %s, %s, %s, %s and %s; a flag wins.\n",
			program, envListen, envUIDir, envStaleAfter, envForgetAfter, envTokenFile)
		flags.PrintDefaults()
	}
	staleDefault, err := envDuration(envStaleAfter, hubserver.DefaultStaleAfter)
	if err != nil {
		return usageErr(flags, err)
	}
	forgetDefault, err := envDuration(envForgetAfter, 0)
	if err != nil {
		return usageErr(flags, err)
	}
	listen := flags.String("listen", envString(envListen, defaultListen), "address to listen on (host:port)")
	uiDir := flags.String("ui-dir", envString(envUIDir, ""), "directory holding a dashboard bundle (index.html) to serve instead of the embedded one")
	staleAfter := flags.Duration("stale-after", staleDefault, "silence after which a client is stale")
	forgetAfter := flags.Duration("forget-after", forgetDefault, "silence after which a client is dropped (0 keeps stale clients until forgotten)")
	tokenFile := flags.String("token-file", envString(envTokenFile, config.DefaultServerTokenFile()), "private (0600) bearer-token file; created when missing")
	insecureNoAuth := flags.Bool("insecure-no-auth", false, "serve the API and gRPC without authentication (trusted networks only)")
	allowedOrigins := flags.StringSlice("allowed-origins", nil, "extra origins (host[:port] or scheme://host[:port]) allowed to attach terminals")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return 0
		}
		return usageErr(flags, err)
	}
	switch {
	case flags.NArg() > 0:
		return usageErr(flags, fmt.Errorf("unexpected argument %q", flags.Arg(0)))
	case *staleAfter <= 0:
		return usageErr(flags, errors.New("--stale-after must be positive"))
	case *forgetAfter < 0 || (*forgetAfter > 0 && *forgetAfter <= *staleAfter):
		return usageErr(flags, errors.New("--forget-after must be 0 or longer than --stale-after"))
	}
	ui := hubui.FS()
	if *uiDir != "" {
		st, err := os.Stat(*uiDir)
		if err != nil || !st.IsDir() {
			return usageErr(flags, fmt.Errorf("--ui-dir %s is not a directory", *uiDir))
		}
		ui = os.DirFS(*uiDir)
	}
	var token string
	if *insecureNoAuth {
		_, _ = fmt.Fprintln(stderr, program+": WARNING: --insecure-no-auth: the API, event stream, terminals and gRPC accept anyone who can reach "+*listen)
	} else {
		if token, err = hubserver.LoadOrCreateToken(*tokenFile); err != nil {
			_, _ = fmt.Fprintln(stderr, program+":", err)
			return 1
		}
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: listen %s: %v\n", program, *listen, err)
		return 1
	}
	if ready != nil {
		ready(l.Addr())
	}
	_, _ = fmt.Fprintf(stderr, "%s %s listening on %s\n", program, version, l.Addr())
	srv := hubserver.New(hubserver.Options{
		ServerVersion: version,
		StaleAfter:    *staleAfter,
		ForgetAfter:   *forgetAfter,
		UI:            ui,
		Log:           slog.New(slog.NewTextHandler(stderr, nil)),

		AuthToken:            token,
		AllowUnauthenticated: *insecureNoAuth,
		AllowedOrigins:       *allowedOrigins,
	})
	if err := srv.Serve(ctx, l); err != nil {
		_, _ = fmt.Fprintln(stderr, program+":", err)
		return 1
	}
	return 0
}
