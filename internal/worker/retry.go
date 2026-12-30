package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/agyacp"
	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/telemetry"
)

const (
	defaultRetryMaxAttempts = 4
	defaultRetryBaseDelay   = time.Second
	defaultRetryMaxDelay    = 30 * time.Second
)

// ErrorClass classifies a worker/harness error as transient (safe to retry with
// backoff) or fatal (fail fast without retrying).
type ErrorClass string

const (
	// ErrorClassFatal marks non-retryable failures that must fail fast.
	ErrorClassFatal ErrorClass = "fatal"
	// ErrorClassTransient marks temporary failures that may succeed on retry.
	ErrorClassTransient ErrorClass = "transient"
)

// ErrorCategory names the specific failure bucket identified by ClassifyError.
type ErrorCategory string

const (
	CategoryNone           ErrorCategory = ""
	CategoryRateLimit      ErrorCategory = "rate_limit"
	CategoryOverloaded     ErrorCategory = "overloaded"
	CategoryTimeout        ErrorCategory = "timeout"
	CategoryConnection     ErrorCategory = "connection"
	CategoryStartupEOF     ErrorCategory = "startup_eof"
	CategoryAuth           ErrorCategory = "auth"
	CategoryConfig         ErrorCategory = "config"
	CategoryInvalidArgv    ErrorCategory = "invalid_argv"
	CategorySandboxRefusal ErrorCategory = "sandbox_refusal"
	CategoryCanceled       ErrorCategory = "canceled"
	CategoryUnknown        ErrorCategory = "unknown"
)

// Classification describes whether an error is retryable and why.
type Classification struct {
	Class    ErrorClass
	Category ErrorCategory
	Detail   string
}

// Retryable reports whether the classified failure is transient and safe to
// retry under a bounded backoff policy.
func (c Classification) Retryable() bool {
	return c.Class == ErrorClassTransient
}

// classifiedError attaches an explicit ErrorClass/ErrorCategory to an error so
// ClassifyError respects caller-known semantics (for example, a mid-run stream
// close after the session already made progress must not be retried as a
// startup EOF).
type classifiedError struct {
	class    ErrorClass
	category ErrorCategory
	err      error
}

func (e *classifiedError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *classifiedError) Unwrap() error {
	return e.err
}

// ClassifyError classifies err into transient vs fatal with a specific
// category. Unrecognized errors default to fatal (fail-closed) so side-effecting
// or permanently broken runs are never retried blindly.
func ClassifyError(err error) Classification {
	if err == nil {
		return Classification{}
	}
	full := strings.Join(strings.Fields(err.Error()), " ")
	detail := singleLinePreview(full, 240)

	var re *RetryError
	if errors.As(err, &re) && re.Class != "" {
		return Classification{Class: re.Class, Category: re.Category, Detail: detail}
	}
	var ce *classifiedError
	if errors.As(err, &ce) && ce.class != "" {
		return Classification{Class: ce.class, Category: ce.category, Detail: detail}
	}

	if errors.Is(err, context.Canceled) {
		return Classification{Class: ErrorClassFatal, Category: CategoryCanceled, Detail: detail}
	}

	lower := strings.ToLower(full)

	// Explicitly typed fatal errors.
	if errors.Is(err, errs.ErrConfig) {
		if strings.Contains(lower, "sandbox") {
			return Classification{Class: ErrorClassFatal, Category: CategorySandboxRefusal, Detail: detail}
		}
		return Classification{Class: ErrorClassFatal, Category: CategoryConfig, Detail: detail}
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) || errors.Is(err, exec.ErrNotFound) ||
		errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
		return Classification{Class: ErrorClassFatal, Category: CategoryInvalidArgv, Detail: detail}
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		if strings.Contains(lower, "sandbox") {
			return Classification{Class: ErrorClassFatal, Category: CategorySandboxRefusal, Detail: detail}
		}
		return Classification{Class: ErrorClassFatal, Category: CategoryConfig, Detail: detail}
	}

	// Explicitly typed transient errors.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, syscall.ETIMEDOUT) {
		return Classification{Class: ErrorClassTransient, Category: CategoryTimeout, Detail: detail}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return Classification{Class: ErrorClassTransient, Category: CategoryTimeout, Detail: detail}
	}
	for _, transientErrno := range []syscall.Errno{
		syscall.ECONNRESET,
		syscall.ECONNREFUSED,
		syscall.ECONNABORTED,
		syscall.EPIPE,
		syscall.ENETUNREACH,
		syscall.EHOSTUNREACH,
		syscall.EAGAIN,
	} {
		if errors.Is(err, transientErrno) {
			return Classification{Class: ErrorClassTransient, Category: CategoryConnection, Detail: detail}
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return Classification{Class: ErrorClassTransient, Category: CategoryStartupEOF, Detail: detail}
	}

	// Text-based fatal checks run before transient text checks so explicit
	// refusals, cancellations, and invalid invocations are never retried.
	if containsAny(lower, "context canceled", "operation was canceled", "operation cancelled") {
		return Classification{Class: ErrorClassFatal, Category: CategoryCanceled, Detail: detail}
	}
	if containsAny(lower,
		"[worker.sandbox]",
		"could not start sandbox",
		"sandbox refused",
		"sandbox denied",
		"refusing to sandbox",
		"sandbox-exec",
	) {
		return Classification{Class: ErrorClassFatal, Category: CategorySandboxRefusal, Detail: detail}
	}
	if containsAny(lower,
		"invalid argv",
		"invalid flag",
		"unknown flag",
		"flag provided but not defined",
		"empty command template",
		"must not pass --server",
		"must run the acp subcommand",
		"executable file not found",
		"command not found",
		"acp session is nil",
		"acp session factory is nil",
	) {
		return Classification{Class: ErrorClassFatal, Category: CategoryInvalidArgv, Detail: detail}
	}
	if containsAny(lower,
		"unauthorized",
		"unauthenticated",
		"forbidden",
		"invalid api key",
		"invalid_api_key",
		"authentication failed",
		"auth failed",
		"invalid_grant",
		"access denied",
		"login required",
		"permission denied",
	) || containsCode(lower, "401") || containsCode(lower, "403") {
		return Classification{Class: ErrorClassFatal, Category: CategoryAuth, Detail: detail}
	}
	if containsAny(lower, "invalid config", "missing config", "configuration error") {
		return Classification{Class: ErrorClassFatal, Category: CategoryConfig, Detail: detail}
	}

	// Text-based transient checks (reusing classifyRateLimit from acp_runner.go).
	if rl, _ := classifyRateLimit(full); rl {
		return Classification{Class: ErrorClassTransient, Category: CategoryRateLimit, Detail: detail}
	}
	if containsAny(lower,
		"overloaded",
		"service unavailable",
		"bad gateway",
		"gateway timeout",
		"temporarily unavailable",
		"try again later",
		"capacity exhausted",
		"high demand",
	) || containsCode(lower, "502") || containsCode(lower, "503") ||
		containsCode(lower, "504") || containsCode(lower, "529") {
		return Classification{Class: ErrorClassTransient, Category: CategoryOverloaded, Detail: detail}
	}
	if containsAny(lower, "deadline exceeded", "timed out", "timeout", "i/o timeout") {
		return Classification{Class: ErrorClassTransient, Category: CategoryTimeout, Detail: detail}
	}
	if containsAny(lower, "unexpected eof", "event stream closed unexpectedly") || containsWord(lower, "eof") {
		return Classification{Class: ErrorClassTransient, Category: CategoryStartupEOF, Detail: detail}
	}
	if errors.Is(err, agyacp.ErrNotRunning) &&
		containsAny(lower, "agy acp handshake", "start acp session") {
		return Classification{Class: ErrorClassTransient, Category: CategoryStartupEOF, Detail: detail}
	}
	if containsAny(lower,
		"connection reset",
		"connection refused",
		"connection closed",
		"broken pipe",
		"transport is closing",
		"tls handshake",
		"network is unreachable",
		"host is unreachable",
	) {
		return Classification{Class: ErrorClassTransient, Category: CategoryConnection, Detail: detail}
	}

	return Classification{Class: ErrorClassFatal, Category: CategoryUnknown, Detail: detail}
}

// RetryPolicy configures bounded exponential-backoff retries for transient
// worker/harness failures.
type RetryPolicy struct {
	// MaxAttempts is the total number of attempts (initial + retries).
	// Values <= 0 default to 4. Set to 1 to disable retries.
	MaxAttempts int
	// BaseDelay is the backoff before the second attempt (default 1s).
	BaseDelay time.Duration
	// MaxDelay caps the exponential backoff delay (default 30s).
	MaxDelay time.Duration
	// Jitter overrides the jitter function applied to each computed backoff
	// delay (for deterministic tests). Nil uses equal jitter in [d/2, d],
	// matching internal/hubclient.
	Jitter func(time.Duration) time.Duration
	// Sleep waits for d or until ctx is canceled (for deterministic tests).
	// Nil uses a context-aware time.Timer. When set on RunACPWithRetry, a
	// custom Sleep bypasses signal-aware sleeping during backoff.
	Sleep func(ctx context.Context, d time.Duration) error
	// Clock supplies timestamps for retry diagnostics (default time.Now).
	Clock func() time.Time
	// Classify overrides error classification when non-nil; nil uses ClassifyError.
	Classify func(error) Classification
	// OnRetry, when non-nil, is called before sleeping prior to the next attempt.
	// attempt is the 1-based attempt number that just failed.
	OnRetry func(attempt int, class Classification, delay time.Duration, err error)
}

// DefaultRetryPolicy returns the standard bounded retry policy (4 attempts,
// 1s base delay, 30s max delay, equal jitter).
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts: defaultRetryMaxAttempts,
		BaseDelay:   defaultRetryBaseDelay,
		MaxDelay:    defaultRetryMaxDelay,
	}
}

func (p RetryPolicy) normalized() RetryPolicy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = defaultRetryMaxAttempts
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = defaultRetryBaseDelay
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = defaultRetryMaxDelay
	}
	if p.MaxDelay < p.BaseDelay {
		p.MaxDelay = p.BaseDelay
	}
	if p.Jitter == nil {
		p.Jitter = defaultBackoffJitter
	}
	if p.Sleep == nil {
		p.Sleep = defaultContextSleep
	}
	if p.Clock == nil {
		p.Clock = time.Now
	}
	if p.Classify == nil {
		p.Classify = ClassifyError
	}
	return p
}

// RetryError is returned when Retry stops on a fatal error, exhausts
// MaxAttempts on transient errors, or is interrupted by context cancellation.
// Error() always formats a concise single-line diagnostic containing the class,
// category, attempt count, and redacted cause.
type RetryError struct {
	Class    ErrorClass
	Category ErrorCategory
	Attempts int
	Max      int
	Err      error
}

// Error implements error with a single-line diagnostic.
func (e *RetryError) Error() string {
	cause := "unknown error"
	if e.Err != nil {
		cause = singleLinePreview(redact.Secrets(e.Err.Error()), 240)
	}
	if e.Class == ErrorClassTransient && e.Attempts >= e.Max && e.Max > 0 {
		return fmt.Sprintf("worker %s/%s failed after %d/%d attempts: %s",
			e.Class, e.Category, e.Attempts, e.Max, cause)
	}
	return fmt.Sprintf("worker %s/%s failed on attempt %d: %s",
		e.Class, e.Category, e.Attempts, cause)
}

// Unwrap exposes the underlying error to errors.Is and errors.As.
func (e *RetryError) Unwrap() error {
	return e.Err
}

// Retry executes fn up to policy.MaxAttempts times. Transient errors are retried
// with capped exponential backoff and jitter; fatal errors fail fast on the
// first occurrence with a concise *RetryError diagnostic; ctx cancellation
// aborts immediately (including during backoff sleep).
func Retry(ctx context.Context, policy RetryPolicy, fn func(ctx context.Context, attempt int) error) error {
	p := policy.normalized()
	if fn == nil {
		return &RetryError{
			Class:    ErrorClassFatal,
			Category: CategoryConfig,
			Attempts: 0,
			Max:      p.MaxAttempts,
			Err:      errors.New("retry operation is nil"),
		}
	}
	if err := ctx.Err(); err != nil {
		return &RetryError{
			Class:    ErrorClassFatal,
			Category: CategoryCanceled,
			Attempts: 0,
			Max:      p.MaxAttempts,
			Err:      err,
		}
	}

	for attempt := 1; attempt <= p.MaxAttempts; attempt++ {
		err := fn(ctx, attempt)
		if err == nil {
			return nil
		}

		if cerr := ctx.Err(); cerr != nil {
			cat := CategoryCanceled
			if errors.Is(cerr, context.DeadlineExceeded) {
				cat = CategoryTimeout
			}
			return &RetryError{
				Class:    ErrorClassFatal,
				Category: cat,
				Attempts: attempt,
				Max:      p.MaxAttempts,
				Err:      cerr,
			}
		}

		cl := p.Classify(err)
		if !cl.Retryable() {
			return &RetryError{
				Class:    ErrorClassFatal,
				Category: cl.Category,
				Attempts: attempt,
				Max:      p.MaxAttempts,
				Err:      err,
			}
		}

		if attempt >= p.MaxAttempts {
			return &RetryError{
				Class:    ErrorClassTransient,
				Category: cl.Category,
				Attempts: attempt,
				Max:      p.MaxAttempts,
				Err:      err,
			}
		}

		rawDelay := backoffDelay(p.BaseDelay, p.MaxDelay, attempt)
		delay := p.Jitter(rawDelay)
		if delay < 0 {
			delay = 0
		}
		if p.OnRetry != nil {
			p.OnRetry(attempt, cl, delay, err)
		}
		if sleepErr := p.Sleep(ctx, delay); sleepErr != nil {
			cause := sleepErr
			if cerr := ctx.Err(); cerr != nil {
				cause = cerr
			}
			return &RetryError{
				Class:    ErrorClassFatal,
				Category: CategoryCanceled,
				Attempts: attempt,
				Max:      p.MaxAttempts,
				Err:      cause,
			}
		}
	}
	return nil
}

// RunACPWithRetry drives RunACP through the bounded Retry harness, creating a
// fresh ACPSession per attempt via factory. Transient failures (rate limits,
// overloaded backends, timeouts, connection resets, startup EOFs) are retried
// with exponential backoff + jitter; fatal failures (auth, config, invalid
// argv, sandbox refusal, context cancellation) fail fast with a concise
// single-line scrubbed diagnostic. Termination signals on opts.Signals stop
// immediately (including during backoff sleep) and return -int(sig).
func RunACPWithRetry(ctx context.Context, factory func(ctx context.Context, attempt int) (ACPSession, error), opts ACPRunOptions) (int, error) {
	policy := DefaultRetryPolicy()
	if opts.Retry != nil {
		policy = *opts.Retry
	}
	if policy.Clock == nil && opts.Clock != nil {
		policy.Clock = opts.Clock
	}
	p := policy.normalized()

	scrubber := newSecretScrubber(opts.Secrets)
	diagf := func(format string, args ...any) {
		if opts.Diagnostics != nil {
			_, _ = fmt.Fprintf(opts.Diagnostics, format+"\n", args...)
		}
	}

	if factory == nil {
		rerr := &RetryError{
			Class:    ErrorClassFatal,
			Category: CategoryConfig,
			Attempts: 0,
			Max:      p.MaxAttempts,
			Err:      errors.New("acp session factory is nil"),
		}
		diagf("worker: %s", scrubber.scrub(rerr.Error()))
		return exitCouldNotStart, rerr
	}

	var (
		lastCode  = exitCouldNotStart
		termSig   syscall.Signal
		sigErr    error
		attempts  int
		origRetry = p.OnRetry
		origSleep = p.Sleep
	)

	p.OnRetry = func(attempt int, cl Classification, delay time.Duration, err error) {
		scrubbed := singleLinePreview(scrubber.scrub(err.Error()), 200)
		diagf("worker: retryable %s failure (attempt %d/%d, backoff %s): %s",
			cl.Category, attempt, p.MaxAttempts, delay.Round(time.Millisecond), scrubbed)
		telemetry.RecordWorkerRetry(ctx, telemetry.Current().Meter(), telemetry.WorkerRetryEvent{
			Harness:        opts.Harness,
			ErrorClass:     string(cl.Class),
			ErrorCategory:  string(cl.Category),
			Decision:       "retry",
			BackoffSeconds: delay.Seconds(),
		})
		audit.Record(ctx, audit.Event{
			Category: audit.CategoryWorker,
			Action:   "worker.retry",
			Outcome:  audit.OutcomeRetried,
			Harness:  opts.Harness,
			Reason:   string(cl.Category),
			Detail:   scrubbed,
			Fields: map[string]any{
				"attempt":      attempt,
				"max_attempts": p.MaxAttempts,
				"error_class":  string(cl.Class),
				"backoff_ms":   delay.Milliseconds(),
			},
		})
		if origRetry != nil {
			origRetry(attempt, cl, delay, err)
		}
	}

	if opts.Signals != nil {
		signalsCh := opts.Signals
		p.Sleep = func(sctx context.Context, d time.Duration) error {
			if signalsCh != nil {
				select {
				case sig, ok := <-signalsCh:
					if !ok {
						signalsCh = nil
					} else {
						termSig = toSyscallSignal(sig)
						return context.Canceled
					}
				default:
				}
			}
			if opts.Retry != nil && opts.Retry.Sleep != nil {
				return origSleep(sctx, d)
			}
			if d <= 0 {
				return sctx.Err()
			}
			t := time.NewTimer(d)
			defer t.Stop()
			for {
				select {
				case <-sctx.Done():
					return sctx.Err()
				case sig, ok := <-signalsCh:
					if !ok {
						signalsCh = nil
						continue
					}
					termSig = toSyscallSignal(sig)
					return context.Canceled
				case <-t.C:
					return nil
				}
			}
		}
	}

	err := Retry(ctx, p, func(rctx context.Context, attempt int) error {
		attempts = attempt
		sess, ferr := factory(rctx, attempt)
		if ferr != nil {
			lastCode = exitCouldNotStart
			return ferr
		}
		code, rerr := RunACP(rctx, sess, opts)
		if code < 0 {
			termSig = syscall.Signal(-code)
			sigErr = rerr
			return nil
		}
		lastCode = code
		if rerr == nil && code != 0 {
			return fmt.Errorf("acp session exited with code %d", code)
		}
		return rerr
	})

	if termSig != 0 {
		return -int(termSig), sigErr
	}
	if err != nil {
		scrubbed := scrubber.scrub(err.Error())
		diagf("worker: %s", scrubbed)
		var re *RetryError
		errClass, errCat, decision := string(ErrorClassFatal), string(CategoryUnknown), "fatal"
		att, maxAtt := attempts, p.MaxAttempts
		if errors.As(err, &re) {
			errClass = string(re.Class)
			errCat = string(re.Category)
			att = re.Attempts
			maxAtt = re.Max
			switch {
			case re.Category == CategoryCanceled:
				decision = "canceled"
			case re.Class == ErrorClassTransient && re.Attempts >= re.Max && re.Max > 0:
				decision = "exhausted"
			default:
				decision = "fatal"
			}
		}
		telemetry.RecordWorkerRetry(ctx, telemetry.Current().Meter(), telemetry.WorkerRetryEvent{
			Harness:       opts.Harness,
			ErrorClass:    errClass,
			ErrorCategory: errCat,
			Decision:      decision,
		})
		audit.Record(ctx, audit.Event{
			Category: audit.CategoryWorker,
			Action:   "worker.retry.failed",
			Outcome:  audit.OutcomeFailed,
			Harness:  opts.Harness,
			Reason:   errCat,
			Detail:   scrubbed,
			Fields: map[string]any{
				"attempts":     att,
				"max_attempts": maxAtt,
				"error_class":  errClass,
				"decision":     decision,
			},
		})
		return nonZeroExitCode(lastCode, 1), err
	}
	if attempts > 1 {
		telemetry.RecordWorkerRetry(ctx, telemetry.Current().Meter(), telemetry.WorkerRetryEvent{
			Harness:       opts.Harness,
			ErrorClass:    "none",
			ErrorCategory: "none",
			Decision:      "recovered",
		})
		audit.Record(ctx, audit.Event{
			Category: audit.CategoryWorker,
			Action:   "worker.retry.recovered",
			Outcome:  audit.OutcomeOK,
			Harness:  opts.Harness,
			Fields: map[string]any{
				"attempts":     attempts,
				"max_attempts": p.MaxAttempts,
			},
		})
	}
	return 0, nil
}

func toSyscallSignal(sig os.Signal) syscall.Signal {
	if s, ok := sig.(syscall.Signal); ok {
		return s
	}
	return syscall.SIGTERM
}

func backoffDelay(base, maxDelay time.Duration, attempt int) time.Duration {
	if base <= 0 {
		return 0
	}
	if maxDelay < base {
		maxDelay = base
	}
	d := base
	for i := 1; i < attempt; i++ {
		if d >= maxDelay/2 {
			return maxDelay
		}
		d *= 2
	}
	if d > maxDelay {
		return maxDelay
	}
	return d
}

// defaultBackoffJitter applies equal jitter in [d/2, d], matching
// internal/hubclient's backoff helper.
func defaultBackoffJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	half := d / 2
	return half + mathrand.N(d-half+1) //nolint:gosec // backoff jitter, not security
}

func defaultContextSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

// containsCode matches an ASCII numeric status code (e.g. "401", "503") only
// when not surrounded by other digits, avoiding false positives on PIDs/ports.
func containsCode(s, code string) bool {
	for i := 0; i < len(s); {
		idx := strings.Index(s[i:], code)
		if idx < 0 {
			return false
		}
		start := i + idx
		end := start + len(code)
		leftOK := start == 0 || s[start-1] < '0' || s[start-1] > '9'
		rightOK := end == len(s) || s[end] < '0' || s[end] > '9'
		if leftOK && rightOK {
			return true
		}
		i = end
	}
	return false
}

// containsWord matches an ASCII word (e.g. "eof") on non-alphanumeric boundaries.
func containsWord(s, word string) bool {
	isAlphaNum := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
	}
	for i := 0; i < len(s); {
		idx := strings.Index(s[i:], word)
		if idx < 0 {
			return false
		}
		start := i + idx
		end := start + len(word)
		leftOK := start == 0 || !isAlphaNum(s[start-1])
		rightOK := end == len(s) || !isAlphaNum(s[end])
		if leftOK && rightOK {
			return true
		}
		i = end
	}
	return false
}
