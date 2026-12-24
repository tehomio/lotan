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

// sessionUsage is the `session` subcommand synopsis.
const sessionUsage = `usage: %[1]s session list [--db-driver D] [--db-dsn DSN]
       %[1]s session revoke <session-id> [--db-driver D] [--db-dsn DSN]
       %[1]s session revoke --subject <provider-subject> [--db-driver D] [--db-dsn DSN]

Manage the browser sessions of people signed in through OpenID Connect. revoke ends one session, or with
--subject every session of that person; their next request is refused. The store never holds a usable
session secret, so list shows only ids.
`

// sessionCmd runs `lotan-server session list|revoke` and returns the exit
// code.
func sessionCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		_, _ = fmt.Fprintf(stderr, sessionUsage, program)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	sub, rest := args[0], args[1:]
	flags := pflag.NewFlagSet(program+" session "+sub, pflag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, sessionUsage, program)
		flags.PrintDefaults()
	}
	usageErr := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "%s session %s: %v\n", program, sub, err)
		flags.Usage()
		return 2
	}
	var subject string
	switch sub {
	case "revoke":
		flags.StringVar(&subject, "subject", "", "revoke every session of this provider subject")
	case "list":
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
	subject = strings.TrimSpace(subject)
	switch {
	case sub == "list" && flags.NArg() > 0:
		return usageErr(fmt.Errorf("unexpected argument %q", flags.Arg(0)))
	case sub == "revoke" && (flags.NArg() == 1) == (subject != ""):
		return usageErr(errors.New("revoke takes exactly one of a session id or --subject"))
	case sub == "revoke" && flags.NArg() > 1:
		return usageErr(fmt.Errorf("unexpected argument %q", flags.Arg(1)))
	}
	driver, dsn, err := store.Resolve()
	if err != nil {
		return usageErr(err)
	}
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: driver, DSN: dsn})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s session %s: %v\n", program, sub, err)
		return 1
	}
	defer func() { _ = st.Close() }()

	if sub == "list" {
		err = sessionList(ctx, st, stdout)
	} else {
		err = sessionRevoke(ctx, st, flags.Arg(0), subject, stderr)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s session %s: %v\n", program, sub, err)
		return 1
	}
	return 0
}

// sessionRevoke revokes session id, or every session of subject, and
// records the revocation in the action audit as the hub itself.
func sessionRevoke(ctx context.Context, st hubstore.Store, id, subject string, stderr io.Writer) error {
	now := time.Now()
	n := 1
	var err error
	if id != "" {
		err = st.RevokeSession(ctx, id, now)
	} else {
		n, err = st.RevokeSubjectSessions(ctx, subject, now)
	}
	if err != nil {
		return err
	}
	target := id
	if target == "" {
		target = subject
	}
	if _, aerr := st.AppendAudit(ctx, hubstore.AuditEntry{
		At: now, ActorRole: "system", ActorName: hubserver.ActorHubServer, Action: "session.revoke", Target: target,
		Outcome: hubstore.AuditOK, Reason: "lotan-server session revoke",
		DetailJSON: fmt.Sprintf(`{"revoked":%d}`, n),
	}); aerr != nil {
		_, _ = fmt.Fprintf(stderr, "%s session revoke: revoked, but the audit row was not written: %v\n", program, aerr)
	}
	_, _ = fmt.Fprintf(stderr, "revoked %d session(s) for %s\n", n, target)
	return nil
}

func sessionList(ctx context.Context, st hubstore.Store, stdout io.Writer) error {
	sessions, err := st.ListSessions(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tSUBJECT\tUSERNAME\tROLE\tHOST\tSTATUS\tSIGNED IN\tLAST SEEN\tEXPIRES")
	for _, s := range sessions {
		state := "active"
		switch {
		case s.RevokedAt != nil:
			state = "revoked"
		case !s.ActiveAt(now):
			state = "expired"
		}
		expires := s.IdleExpiresAt
		if s.AbsoluteExpiresAt.Before(expires) {
			expires = s.AbsoluteExpiresAt
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.SessionID, s.Subject, s.Username, s.Role, s.Host, state,
			s.AuthTime.UTC().Format(time.RFC3339), s.LastSeenAt.UTC().Format(time.RFC3339), expires.UTC().Format(time.RFC3339))
	}
	return tw.Flush()
}
