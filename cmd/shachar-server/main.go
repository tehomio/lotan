// Command shachar-server is the shachar hub: the server shachar loops
// register with over gRPC (proto package shachar.hub.v1) and the web
// dashboard reads. `shachar-server serve` serves gRPC, the JSON API, the event
// stream, terminal attach and the dashboard on one port; `--version` prints
// the release version.
package main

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

// version is stamped by the release build (-ldflags "-X main.version=...").
var version = "dev"

// Environment variables that set serve's defaults; an explicit flag wins.
const (
	envListen      = "SHACHAR_SERVER_LISTEN"
	envUIDir       = "SHACHAR_SERVER_UI_DIR"
	envStaleAfter  = "SHACHAR_SERVER_STALE_AFTER"
	envForgetAfter = "SHACHAR_SERVER_FORGET_AFTER"
	envTokenFile   = "SHACHAR_SERVER_TOKEN_FILE"
)

// defaultListen is loopback-only: exposing the hub beyond this machine is an
// explicit --listen choice.
const defaultListen = config.DefaultServerAddress

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, nil)
	stop()
	os.Exit(code)
}

// run is the whole command. ready, when non-nil, receives the listening
// address once serve is listening.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, ready func(net.Addr)) int {
	if len(args) > 0 && args[0] == "serve" {
		return serve(ctx, args[1:], stderr, ready)
	}
	flags := pflag.NewFlagSet("shachar-server", pflag.ContinueOnError)
	flags.SetOutput(stderr)
	showVersion := flags.Bool("version", false, "print the version and exit")
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "usage: shachar-server --version\n       shachar-server serve [flags]\n\n"+
			"shachar-server %s hosts %s for shachar clients >= %s.\n",
			version, hubpb.HubService_ServiceDesc.ServiceName, hubversion.Min())
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintln(stderr, "shachar-server:", err)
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

func envDuration(name string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return d, nil
}

func envString(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func serve(ctx context.Context, args []string, stderr io.Writer, ready func(net.Addr)) int {
	usageErr := func(flags *pflag.FlagSet, err error) int {
		_, _ = fmt.Fprintln(stderr, "shachar-server serve:", err)
		flags.Usage()
		return 2
	}
	flags := pflag.NewFlagSet("shachar-server serve", pflag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "usage: shachar-server serve [flags]\n\n"+
			"Serve gRPC, the JSON API, the event stream, terminal attach and the dashboard on one port.\n"+
			"Every /api/ request and gRPC call needs the bearer token in --token-file (created 0600 when missing)\n"+
			"unless --insecure-no-auth is given.\n"+
			"Defaults come from %s, %s, %s, %s and %s; a flag wins.\n",
			envListen, envUIDir, envStaleAfter, envForgetAfter, envTokenFile)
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
	uiDir := flags.String("ui-dir", os.Getenv(envUIDir), "directory holding a dashboard bundle (index.html) to serve instead of the embedded one")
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
		_, _ = fmt.Fprintln(stderr, "shachar-server: WARNING: --insecure-no-auth: the API, event stream, terminals and gRPC accept anyone who can reach "+*listen)
	} else {
		if token, err = hubserver.LoadOrCreateToken(*tokenFile); err != nil {
			_, _ = fmt.Fprintln(stderr, "shachar-server:", err)
			return 1
		}
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "shachar-server: listen %s: %v\n", *listen, err)
		return 1
	}
	if ready != nil {
		ready(l.Addr())
	}
	_, _ = fmt.Fprintf(stderr, "shachar-server %s listening on %s\n", version, l.Addr())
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
		_, _ = fmt.Fprintln(stderr, "shachar-server:", err)
		return 1
	}
	return 0
}
