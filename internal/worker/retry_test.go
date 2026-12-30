package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/agyacp"
	"github.com/tehomio/lotan/internal/errs"
)

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Bounded ACP worker retry policy with fail-closed error classification
func TestClassifyError(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCls  ErrorClass
		wantCat  ErrorCategory
		retryble bool
	}{
		// Transient failures
		{
			name:     "rate limit 429 text",
			err:      errors.New("acp turn ended with error: HTTP 429 Too Many Requests"),
			wantCls:  ErrorClassTransient,
			wantCat:  CategoryRateLimit,
			retryble: true,
		},
		{
			name:     "overloaded 503",
			err:      errors.New("upstream returned 503 Service Unavailable: overloaded"),
			wantCls:  ErrorClassTransient,
			wantCat:  CategoryOverloaded,
			retryble: true,
		},
		{
			name:     "context deadline exceeded",
			err:      fmt.Errorf("prompt failed: %w", context.DeadlineExceeded),
			wantCls:  ErrorClassTransient,
			wantCat:  CategoryTimeout,
			retryble: true,
		},
		{
			name:     "net timeout error",
			err:      fakeNetTimeoutErr{msg: "dial tcp: i/o timeout"},
			wantCls:  ErrorClassTransient,
			wantCat:  CategoryTimeout,
			retryble: true,
		},
		{
			name:     "connection reset errno",
			err:      fmt.Errorf("read: %w", syscall.ECONNRESET),
			wantCls:  ErrorClassTransient,
			wantCat:  CategoryConnection,
			retryble: true,
		},
		{
			name:     "startup unexpected EOF",
			err:      fmt.Errorf("start acp session: %w", io.ErrUnexpectedEOF),
			wantCls:  ErrorClassTransient,
			wantCat:  CategoryStartupEOF,
			retryble: true,
		},
		{
			name:     "event stream closed unexpectedly",
			err:      errors.New("acp session event stream closed unexpectedly"),
			wantCls:  ErrorClassTransient,
			wantCat:  CategoryStartupEOF,
			retryble: true,
		},
		{
			name:     "handshake agyacp.ErrNotRunning is startup EOF",
			err:      fmt.Errorf("start acp session: agy acp handshake: %w (agy acp exited)", agyacp.ErrNotRunning),
			wantCls:  ErrorClassTransient,
			wantCat:  CategoryStartupEOF,
			retryble: true,
		},
		{
			name:     "handshake agyacp.ErrNotRunning preserves fatal auth stderr precedence",
			err:      fmt.Errorf("start acp session: agy acp handshake: %w (agy acp exited: exit status 1; stderr: HTTP 401 Unauthorized: invalid_api_key)", agyacp.ErrNotRunning),
			wantCls:  ErrorClassFatal,
			wantCat:  CategoryAuth,
			retryble: false,
		},
		{
			name:     "bare agyacp.ErrNotRunning outside handshake stays fatal unknown",
			err:      agyacp.ErrNotRunning,
			wantCls:  ErrorClassFatal,
			wantCat:  CategoryUnknown,
			retryble: false,
		},

		// Fatal failures
		{
			name:     "context canceled",
			err:      fmt.Errorf("aborted: %w", context.Canceled),
			wantCls:  ErrorClassFatal,
			wantCat:  CategoryCanceled,
			retryble: false,
		},
		{
			name:     "auth 401 unauthorized",
			err:      errors.New("HTTP 401 Unauthorized: invalid_api_key"),
			wantCls:  ErrorClassFatal,
			wantCat:  CategoryAuth,
			retryble: false,
		},
		{
			name:     "config error sentinel",
			err:      errs.Configf("missing worker harness profile"),
			wantCls:  ErrorClassFatal,
			wantCat:  CategoryConfig,
			retryble: false,
		},
		{
			name:     "sandbox refusal via errs.Configf",
			err:      errs.Configf("[worker.sandbox] refusing to sandbox worktree"),
			wantCls:  ErrorClassFatal,
			wantCat:  CategorySandboxRefusal,
			retryble: false,
		},
		{
			name:     "invalid argv exec not found",
			err:      &exec.Error{Name: "agy", Err: exec.ErrNotFound},
			wantCls:  ErrorClassFatal,
			wantCat:  CategoryInvalidArgv,
			retryble: false,
		},
		{
			name:     "invalid argv flag text",
			err:      errors.New("harness: agy acp must not pass --server"),
			wantCls:  ErrorClassFatal,
			wantCat:  CategoryInvalidArgv,
			retryble: false,
		},
		{
			name:     "permission denied",
			err:      fmt.Errorf("open token: %w", os.ErrPermission),
			wantCls:  ErrorClassFatal,
			wantCat:  CategoryConfig,
			retryble: false,
		},
		{
			name:     "unrecognized error defaults fatal (no numeric false positive on pid)",
			err:      errors.New("worker pid 50300 exited with status 2"),
			wantCls:  ErrorClassFatal,
			wantCat:  CategoryUnknown,
			retryble: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyError(tc.err)
			if got.Class != tc.wantCls || got.Category != tc.wantCat || got.Retryable() != tc.retryble {
				t.Fatalf("ClassifyError(%v) = {Class:%q Category:%q Retryable:%v}, want {Class:%q Category:%q Retryable:%v}",
					tc.err, got.Class, got.Category, got.Retryable(), tc.wantCls, tc.wantCat, tc.retryble)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Bounded ACP worker retry policy with fail-closed error classification
func TestRetryTransientBackoffAndRecovery(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC))
	var sleeps []time.Duration
	var retries []ErrorCategory

	policy := RetryPolicy{
		MaxAttempts: 5,
		BaseDelay:   100 * time.Millisecond,
		MaxDelay:    300 * time.Millisecond,
		Jitter:      func(d time.Duration) time.Duration { return d },
		Clock:       clk.Now,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			clk.Advance(d)
			return nil
		},
		OnRetry: func(_ int, cl Classification, _ time.Duration, _ error) {
			retries = append(retries, cl.Category)
		},
	}

	var attempts int
	err := Retry(context.Background(), policy, func(_ context.Context, attempt int) error {
		attempts = attempt
		switch attempt {
		case 1:
			return errors.New("HTTP 429 rate limit")
		case 2:
			return fmt.Errorf("startup: %w", io.ErrUnexpectedEOF)
		case 3:
			return errors.New("503 overloaded")
		default:
			return nil
		}
	})
	if err != nil {
		t.Fatalf("Retry returned unexpected error: %v", err)
	}
	if attempts != 4 {
		t.Fatalf("attempts = %d, want 4", attempts)
	}
	wantSleeps := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 300 * time.Millisecond}
	if len(sleeps) != len(wantSleeps) {
		t.Fatalf("sleeps = %v, want %v", sleeps, wantSleeps)
	}
	for i := range wantSleeps {
		if sleeps[i] != wantSleeps[i] {
			t.Fatalf("sleeps[%d] = %v, want %v", i, sleeps[i], wantSleeps[i])
		}
	}
	wantCats := []ErrorCategory{CategoryRateLimit, CategoryStartupEOF, CategoryOverloaded}
	for i := range wantCats {
		if retries[i] != wantCats[i] {
			t.Fatalf("retries[%d] = %q, want %q", i, retries[i], wantCats[i])
		}
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Bounded ACP worker retry policy with fail-closed error classification
func TestRetryExhaustsAttemptsAndReportsDiagnostic(t *testing.T) {
	var sleeps []time.Duration
	rootErr := errors.New("503 service unavailable: backend overloaded")

	policy := RetryPolicy{
		MaxAttempts: 3,
		BaseDelay:   50 * time.Millisecond,
		MaxDelay:    75 * time.Millisecond,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	}

	var attempts int
	err := Retry(context.Background(), policy, func(_ context.Context, attempt int) error {
		attempts = attempt
		return rootErr
	})
	if err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	if attempts != 3 || len(sleeps) != 2 {
		t.Fatalf("attempts=%d sleeps=%d, want attempts=3 sleeps=2", attempts, len(sleeps))
	}
	if sleeps[0] < 25*time.Millisecond || sleeps[0] > 50*time.Millisecond {
		t.Fatalf("sleeps[0] = %v, want in [25ms, 50ms]", sleeps[0])
	}
	if sleeps[1] < 37500*time.Microsecond || sleeps[1] > 75*time.Millisecond {
		t.Fatalf("sleeps[1] = %v, want in [37.5ms, 75ms]", sleeps[1])
	}

	var re *RetryError
	if !errors.As(err, &re) {
		t.Fatalf("error %T is not *RetryError", err)
	}
	if re.Class != ErrorClassTransient || re.Category != CategoryOverloaded || re.Attempts != 3 || re.Max != 3 {
		t.Fatalf("RetryError = %+v", re)
	}
	if !errors.Is(err, rootErr) {
		t.Fatalf("errors.Is did not unwrap rootErr")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("diagnostic must be single-line: %q", msg)
	}
	if !strings.Contains(msg, "transient/overloaded") || !strings.Contains(msg, "3/3") {
		t.Fatalf("diagnostic missing category or attempt count: %q", msg)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Bounded ACP worker retry policy with fail-closed error classification
func TestRetryFatalFailsFastWithSingleLineDiagnostic(t *testing.T) {
	sleepCalled := false
	fatalErr := errors.New("HTTP 401 unauthorized\ntoken Bearer sk-secret1234567890 rejected")

	policy := RetryPolicy{
		MaxAttempts: 4,
		BaseDelay:   10 * time.Millisecond,
		Sleep: func(_ context.Context, _ time.Duration) error {
			sleepCalled = true
			return nil
		},
	}

	attempts := 0
	err := Retry(context.Background(), policy, func(_ context.Context, attempt int) error {
		attempts = attempt
		return fatalErr
	})
	if err == nil {
		t.Fatal("expected fatal error")
	}
	if attempts != 1 || sleepCalled {
		t.Fatalf("fatal error must fail fast: attempts=%d sleepCalled=%v", attempts, sleepCalled)
	}

	var re *RetryError
	if !errors.As(err, &re) {
		t.Fatalf("error %T is not *RetryError", err)
	}
	if re.Class != ErrorClassFatal || re.Category != CategoryAuth || re.Attempts != 1 {
		t.Fatalf("RetryError = %+v", re)
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("diagnostic must be single-line: %q", msg)
	}
	if strings.Contains(msg, "sk-secret1234567890") {
		t.Fatalf("diagnostic leaked secret: %q", msg)
	}
	if !strings.Contains(msg, "fatal/auth") || !strings.Contains(msg, "attempt 1") {
		t.Fatalf("diagnostic missing category/attempt: %q", msg)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Bounded ACP worker retry policy with fail-closed error classification
func TestRetryHonorsContextCancellation(t *testing.T) {
	t.Run("pre-canceled context runs zero attempts", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		attempts := 0
		err := Retry(ctx, DefaultRetryPolicy(), func(_ context.Context, attempt int) error {
			attempts = attempt
			return nil
		})
		if attempts != 0 {
			t.Fatalf("attempts = %d, want 0", attempts)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("canceled during backoff sleep stops retrying", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		attempts := 0
		policy := RetryPolicy{
			MaxAttempts: 5,
			BaseDelay:   time.Hour,
			MaxDelay:    time.Hour,
			OnRetry: func(_ int, _ Classification, _ time.Duration, _ error) {
				cancel()
			},
		}

		err := Retry(ctx, policy, func(_ context.Context, attempt int) error {
			attempts = attempt
			return errors.New("429 rate limit")
		})
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1", attempts)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Bounded ACP worker retry policy with fail-closed error classification
func TestRunACPWithRetryTransientRecoveryAndFatalFailFast(t *testing.T) {
	t.Run("recovers after transient startup EOF and rate-limit turn failure", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC))
		var stdout, diag bytes.Buffer
		var sleeps []time.Duration

		factory := func(_ context.Context, attempt int) (ACPSession, error) {
			sess := newFakeACPSession(1000 + attempt)
			switch attempt {
			case 1:
				sess.startErr = io.ErrUnexpectedEOF
			case 2:
				sess.events <- ACPEvent{Kind: ACPEventAgentStart, Timestamp: clk.Advance(time.Second)}
				sess.events <- ACPEvent{Kind: ACPEventAgentEnd, Timestamp: clk.Advance(time.Second), Err: "HTTP 429 Too Many Requests"}
			case 3:
				sess.events <- ACPEvent{Kind: ACPEventAgentStart, Timestamp: clk.Advance(time.Second)}
				sess.events <- ACPEvent{Kind: ACPEventTextDelta, Timestamp: clk.Advance(time.Second), Text: "recovered"}
				sess.events <- ACPEvent{Kind: ACPEventAgentEnd, Timestamp: clk.Advance(time.Second)}
			}
			return sess, nil
		}

		code, err := RunACPWithRetry(context.Background(), factory, ACPRunOptions{
			Output:      &stdout,
			Diagnostics: &diag,
			Clock:       clk.Now,
			Retry: &RetryPolicy{
				MaxAttempts: 4,
				BaseDelay:   100 * time.Millisecond,
				MaxDelay:    400 * time.Millisecond,
				Jitter:      func(d time.Duration) time.Duration { return d },
				Sleep: func(_ context.Context, d time.Duration) error {
					sleeps = append(sleeps, d)
					clk.Advance(d)
					return nil
				},
			},
		})
		if code != 0 || err != nil {
			t.Fatalf("RunACPWithRetry = (%d, %v), want (0, nil)", code, err)
		}
		if len(sleeps) != 2 || sleeps[0] != 100*time.Millisecond || sleeps[1] != 200*time.Millisecond {
			t.Fatalf("sleeps = %v, want [100ms 200ms]", sleeps)
		}
		if !strings.Contains(stdout.String(), "recovered") {
			t.Fatalf("stdout missing recovered output: %q", stdout.String())
		}
		diagStr := diag.String()
		if !strings.Contains(diagStr, "retryable startup_eof failure") || !strings.Contains(diagStr, "retryable rate_limit failure") {
			t.Fatalf("diagnostics missing retry lines: %q", diagStr)
		}
	})

	t.Run("fails fast on fatal sandbox refusal with single-line scrubbed diagnostic", func(t *testing.T) {
		var diag bytes.Buffer
		attempts := 0
		sleepCalled := false

		factory := func(_ context.Context, attempt int) (ACPSession, error) {
			attempts = attempt
			return nil, errs.Configf("[worker.sandbox] refusing to sandbox with secret SUPER_SECRET_XYZ")
		}

		code, err := RunACPWithRetry(context.Background(), factory, ACPRunOptions{
			Diagnostics: &diag,
			Secrets:     []string{"SUPER_SECRET_XYZ"},
			Retry: &RetryPolicy{
				MaxAttempts: 4,
				BaseDelay:   10 * time.Millisecond,
				Sleep: func(_ context.Context, _ time.Duration) error {
					sleepCalled = true
					return nil
				},
			},
		})
		if code != exitCouldNotStart || err == nil {
			t.Fatalf("RunACPWithRetry = (%d, %v), want (%d, non-nil)", code, err, exitCouldNotStart)
		}
		if attempts != 1 || sleepCalled {
			t.Fatalf("expected immediate fail-fast: attempts=%d sleepCalled=%v", attempts, sleepCalled)
		}
		var re *RetryError
		if !errors.As(err, &re) || re.Category != CategorySandboxRefusal {
			t.Fatalf("err = %v, want *RetryError with CategorySandboxRefusal", err)
		}
		diagLine := strings.TrimSpace(diag.String())
		if strings.Contains(diagLine, "\n") || strings.Contains(diagLine, "SUPER_SECRET_XYZ") {
			t.Fatalf("diagnostic must be single-line and scrubbed: %q", diagLine)
		}
		if !strings.Contains(diagLine, "fatal/sandbox_refusal") {
			t.Fatalf("diagnostic missing category: %q", diagLine)
		}
	})

	t.Run("stops immediately on termination signal during backoff", func(t *testing.T) {
		sigCh := make(chan os.Signal, 1)
		attempts := 0
		factory := func(_ context.Context, attempt int) (ACPSession, error) {
			attempts = attempt
			sess := newFakeACPSession(2000 + attempt)
			sess.startErr = io.ErrUnexpectedEOF
			sigCh <- syscall.SIGTERM
			return sess, nil
		}

		code, err := RunACPWithRetry(context.Background(), factory, ACPRunOptions{
			Signals: sigCh,
			Retry: &RetryPolicy{
				MaxAttempts: 4,
				BaseDelay:   time.Hour,
				Jitter:      func(d time.Duration) time.Duration { return d },
			},
		})
		if code != -int(syscall.SIGTERM) || err != nil {
			t.Fatalf("RunACPWithRetry = (%d, %v), want (%d, nil)", code, err, -int(syscall.SIGTERM))
		}
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1", attempts)
		}
	})

	t.Run("fails fast on mid-run event stream close after progress", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 12, 28, 11, 5, 0, 0, time.UTC))
		attempts := 0
		sleepCalled := false

		factory := func(_ context.Context, attempt int) (ACPSession, error) {
			attempts = attempt
			sess := newFakeACPSession(3000 + attempt)
			sess.events <- ACPEvent{Kind: ACPEventAgentStart, Timestamp: clk.Advance(time.Second)}
			sess.events <- ACPEvent{Kind: ACPEventToolStart, Timestamp: clk.Advance(time.Second), ToolName: "write_file"}
			close(sess.events)
			return sess, nil
		}

		code, err := RunACPWithRetry(context.Background(), factory, ACPRunOptions{
			InitialPrompt: "apply changes",
			Clock:         clk.Now,
			Retry: &RetryPolicy{
				MaxAttempts: 4,
				BaseDelay:   10 * time.Millisecond,
				Sleep: func(_ context.Context, _ time.Duration) error {
					sleepCalled = true
					return nil
				},
			},
		})
		if code == 0 || err == nil {
			t.Fatalf("RunACPWithRetry = (%d, %v), want non-zero exit and error", code, err)
		}
		if attempts != 1 || sleepCalled {
			t.Fatalf("mid-run stream close must fail fast: attempts=%d sleepCalled=%v", attempts, sleepCalled)
		}
		var re *RetryError
		if !errors.As(err, &re) || re.Class != ErrorClassFatal {
			t.Fatalf("err = %v, want fatal *RetryError", err)
		}
	})
}
