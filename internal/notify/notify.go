// Package notify tells the operator that a run needs them: a desktop
// notification, a Slack/Teams/JSON webhook, or a custom command that receives
// the event as JSON on stdin. Delivery is best-effort and never fatal: a
// failing channel costs at most one sanitized stderr line and never an error
// to the caller, and no diagnostic carries a webhook URL, a secret or the
// output of a configured command.
package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/netutil"
)

// Timeout bounds one Send, every channel included.
const Timeout = 5 * time.Second

// Schema names the JSON document the raw webhook format and the custom
// command's stdin carry.
const Schema = "shachar.notify/v1"

// Event kinds, the values [notifications] events selects among.
const (
	KindAsk            = "ask"
	KindPRReady        = "pr_ready"
	KindParked         = "parked"
	KindBudgetWarn     = "budget_warn"
	KindBudgetExceeded = "budget_exceeded"
)

// Event is one thing the operator is told.
type Event struct {
	Kind        string
	Repo        string
	RunID       string
	BeadID      string
	ExternalRef string
	Title       string
	Summary     string
	URL         string
	Timestamp   time.Time
}

// execFunc runs argv with stdin until ctx ends. Production runs a real
// process; tests substitute a recorder.
type execFunc func(ctx context.Context, argv []string, stdin []byte) error

// Dispatcher delivers events over the channels [notifications] configures.
type Dispatcher struct {
	cfg    config.Notifications
	stderr io.Writer
	client *http.Client
	run    execFunc
	goos   string
	getenv func(string) string
}

// New returns a Dispatcher for cfg. Diagnostics go to stderr (nil discards).
func New(cfg config.Notifications, stderr io.Writer) *Dispatcher {
	if stderr == nil {
		stderr = io.Discard
	}
	return &Dispatcher{
		cfg:    cfg,
		stderr: stderr,
		client: netutil.NewHTTPClient(Timeout, true),
		run:    execCommand,
		goos:   runtime.GOOS,
		getenv: os.Getenv,
	}
}

// Send delivers event over every configured channel concurrently, within
// Timeout in all. It returns nothing: a delivery failure, a panic in a channel
// or an unconfigured dispatcher is never the caller's problem. Events the
// configuration does not select are dropped.
func (d *Dispatcher) Send(ctx context.Context, event Event) {
	if d == nil || !d.selected(event.Kind) {
		return
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()

	type channel struct {
		name string
		send func(context.Context, Event) error
	}
	var channels []channel
	if d.cfg.Desktop {
		channels = append(channels, channel{"desktop", d.desktop})
	}
	if d.cfg.WebhookURL != "" || d.cfg.WebhookURLEnv != "" {
		channels = append(channels, channel{"webhook", d.webhook})
	}
	if len(d.cfg.Command) > 0 {
		channels = append(channels, channel{"command", d.command})
	}
	failures := make([]string, len(channels))
	var wg sync.WaitGroup
	for i, ch := range channels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if recover() != nil {
					failures[i] = ch.name + " (internal error)"
				}
			}()
			if err := ch.send(ctx, event); err != nil {
				failures[i] = ch.name + " (" + reason(ctx, err) + ")"
			}
		}()
	}
	wg.Wait()

	var failed []string
	for _, f := range failures {
		if f != "" {
			failed = append(failed, f)
		}
	}
	if len(failed) > 0 {
		// One line, built only from channel names and fixed reasons. The write
		// error is ignored: a notification must not fail its caller.
		_, _ = fmt.Fprintf(d.stderr, "shachar: notification not delivered: %s\n", strings.Join(failed, ", "))
	}
}

func (d *Dispatcher) selected(kind string) bool {
	for _, k := range d.cfg.Events {
		if k == kind {
			return true
		}
	}
	return false
}

// deliveryError is a failure whose text is safe to print.
type deliveryError string

func (e deliveryError) Error() string { return string(e) }

// reason renders err as a fixed phrase. The error itself is never printed: an
// *url.Error carries the webhook URL and an exec error can carry argv.
func reason(ctx context.Context, err error) string {
	if de, ok := err.(deliveryError); ok {
		return string(de)
	}
	var timeout interface{ Timeout() bool }
	if ctx.Err() == context.DeadlineExceeded || errors.As(err, &timeout) && timeout.Timeout() {
		return "timed out"
	}
	return "failed"
}

func execCommand(ctx context.Context, argv []string, stdin []byte) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = strings.NewReader(string(stdin))
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return deliveryError(fmt.Sprintf("exit status %d", ee.ExitCode()))
		}
		return deliveryError("could not run")
	}
	return nil
}
