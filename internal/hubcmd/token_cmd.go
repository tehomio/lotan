package hubcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
)

// tokenUsage is the `token` subcommand synopsis.
const tokenUsage = `usage: %[1]s token mint --name <name> --repos <owner/repo,...|*> [--role worker|supervisor|admin] [--db-driver D] [--db-dsn DSN]
       %[1]s token list [--db-driver D] [--db-dsn DSN]
       %[1]s token revoke <name-or-id> [--db-driver D] [--db-dsn DSN]

Manage per-worker, per-supervisor and admin bearer tokens in the hub store. mint prints the raw token once
on stdout; only its SHA-256 is stored, and list never shows it.
`

// tokenCmd runs `lotan-server token mint|list|revoke` and returns the exit
// code.
func tokenCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		_, _ = fmt.Fprintf(stderr, tokenUsage, program)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	sub, rest := args[0], args[1:]
	flags := pflag.NewFlagSet(program+" token "+sub, pflag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, tokenUsage, program)
		flags.PrintDefaults()
	}
	usageErr := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "%s token %s: %v\n", program, sub, err)
		flags.Usage()
		return 2
	}
	var name, repos, role string
	switch sub {
	case "mint":
		flags.StringVar(&name, "name", "", "unique token name (required)")
		flags.StringVar(&repos, "repos", "", "comma-separated owner/repo names the token may act for, or * (required for worker and supervisor tokens)")
		flags.StringVar(&role, "role", hubstore.RoleWorker, "token role: worker, supervisor or admin")
	case "list", "revoke":
	default:
		return usageErr(fmt.Errorf("unknown subcommand %q", sub))
	}
	store := BindStoreFlags(flags)
	if err := flags.Parse(rest); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return 0
		}
		return usageErr(err)
	}
	switch {
	case sub == "revoke" && flags.NArg() != 1:
		return usageErr(errors.New("revoke takes exactly one token name or id"))
	case sub != "revoke" && flags.NArg() > 0:
		return usageErr(fmt.Errorf("unexpected argument %q", flags.Arg(0)))
	case sub == "mint" && strings.TrimSpace(name) == "":
		return usageErr(errors.New("--name is required"))
	case sub == "mint" && role != hubstore.RoleAdmin && strings.TrimSpace(repos) == "":
		return usageErr(errors.New("--repos is required for a worker or supervisor token"))
	}
	driver, dsn, err := store.Resolve()
	if err != nil {
		return usageErr(err)
	}
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: driver, DSN: dsn})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s token %s: %v\n", program, sub, err)
		return 1
	}
	defer func() { _ = st.Close() }()

	switch sub {
	case "mint":
		var scope []string
		if strings.TrimSpace(repos) != "" {
			scope = strings.Split(repos, ",")
		}
		err = tokenMint(ctx, st, name, role, scope, stdout, stderr)
	case "list":
		err = tokenList(ctx, st, stdout)
	case "revoke":
		err = st.RevokeToken(ctx, flags.Arg(0), time.Now())
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s token %s: %v\n", program, sub, err)
		if errors.Is(err, hubserver.ErrInvalidToken) {
			return 2
		}
		return 1
	}
	return 0
}

func tokenMint(ctx context.Context, st hubstore.Store, name, role string, repos []string, stdout, stderr io.Writer) error {
	raw, tok, err := hubserver.MintToken(ctx, st, name, role, repos, time.Now())
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stderr, "minted %s token %q (id %s) for %s; this is the only time the secret is shown\n",
		tok.Role, tok.Name, tok.TokenID, strings.Join(tok.Repos, ","))
	_, _ = fmt.Fprintln(stdout, raw)
	return nil
}

func tokenList(ctx context.Context, st hubstore.Store, stdout io.Writer) error {
	toks, err := st.ListTokens(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tNAME\tROLE\tREPOS\tSOURCE\tSTATUS\tCREATED\tLAST USED")
	for _, t := range toks {
		state, used := "active", "-"
		if t.RevokedAt != nil {
			state = "revoked"
		}
		if t.LastUsedAt != nil {
			used = t.LastUsedAt.UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.TokenID, t.Name, t.Role,
			strings.Join(t.Repos, ","), t.Source, state, t.CreatedAt.UTC().Format(time.RFC3339), used)
	}
	return tw.Flush()
}
