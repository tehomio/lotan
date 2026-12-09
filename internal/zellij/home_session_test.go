package zellij

import (
	"errors"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

func TestHomePaneIDForeignSessionRefusal(t *testing.T) {
	const wantForeign = `home pane is in zellij session "A", not the bound session "B" — run this from a pane inside the session it should live in`

	tests := []struct {
		name    string
		session string
		env     map[string]string
		wantID  string
		wantErr string
	}{
		{
			name:    "foreign ambient session is refused",
			session: "B",
			env:     map[string]string{EnvSession: "A", EnvPaneID: "42"},
			wantErr: wantForeign,
		},
		{
			name:    "matching ambient session is accepted",
			session: "B",
			env:     map[string]string{EnvSession: "B", EnvPaneID: "42"},
			wantID:  TerminalPanePrefix + "42",
		},
		{
			name:    "unset ambient session is left to the caller",
			session: "B",
			env:     map[string]string{EnvPaneID: "42"},
			wantID:  TerminalPanePrefix + "42",
		},
		{
			name:    "unbound client takes session from env",
			session: "",
			env:     map[string]string{EnvSession: "A", EnvPaneID: "42"},
			wantID:  TerminalPanePrefix + "42",
		},
		{
			name:    "foreign session name is %q-escaped",
			session: "B",
			env:     map[string]string{EnvSession: "A\x1b[31m", EnvPaneID: "42"},
			wantErr: `home pane is in zellij session "A\x1b[31m", not the bound session "B" — run this from a pane inside the session it should live in`,
		},
		{
			name:    "session check runs before the pane-id check",
			session: "B",
			env:     map[string]string{EnvSession: "A"},
			wantErr: wantForeign,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			c := NewCLI(runner, tt.session, tt.env)

			id, err := c.HomePaneID()

			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("HomePaneID() = %q, nil; want error %q", id, tt.wantErr)
				}
				if id != "" {
					t.Errorf("HomePaneID() id = %q on error; want empty", id)
				}
				if err.Error() != tt.wantErr {
					t.Errorf("error = %q; want %q", err.Error(), tt.wantErr)
				}
				if strings.Contains(err.Error(), "\x1b") {
					t.Errorf("error %q contains a raw ESC byte", err.Error())
				}
				if errors.Is(err, errs.ErrZellij) {
					t.Errorf("error is errs.ErrZellij; the refusal is a scheduler error: %v", err)
				}
				if !errors.Is(err, errs.ErrScheduler) {
					t.Errorf("error is not errs.ErrScheduler: %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("HomePaneID() error = %v", err)
				}
				if id != tt.wantID {
					t.Errorf("HomePaneID() = %q; want %q", id, tt.wantID)
				}
			}

			if n := len(runner.Calls); n != 0 {
				t.Errorf("zellij runner recorded %d calls; want 0", n)
			}
		})
	}
}
