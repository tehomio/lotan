// Package errs holds the error kinds the scheduler raises deliberately.
// Go has no subclassing, so the kinds form a hierarchy through sentinels
// plus a custom Is: every kind matches itself AND ErrScheduler under errors.Is.
//
// WHEN an adapter returns one of these kinds rather than degrading is not each
// package's own call but one rule: refuse where a plausible-but-wrong
// value would otherwise be fabricated, degrade where "nothing" is a legitimate
// answer. Where a package's signature carries no error return, the refusal is
// the package's own absence or unknown value instead — an
// absent error return is not a licence to fabricate a value.
package errs

import "fmt"

// Kind identifies which deliberate error family an *Error belongs to.
type Kind int

const (
	// KindScheduler is the shared root every other kind also matches under
	// errors.Is.
	KindScheduler Kind = iota
	// KindConfig marks a missing or invalid scheduler configuration.
	KindConfig
	// KindZellij marks a failed zellij action, or a process that is not
	// running inside zellij.
	KindZellij
	// KindBeads marks a failed or unparseable `bd` invocation.
	KindBeads
	// KindRunNotFound marks a reference to a run directory that does not
	// exist.
	KindRunNotFound
	// KindHerdr marks a failed herdr command, or a process that is not
	// running inside herdr.
	KindHerdr
	// KindHerdrCore marks a failed hc command, or a process that is not
	// running inside an hc terminal.
	KindHerdrCore
)

// Sentinel errors, one per Kind. Use these with errors.Is to test whether an
// error belongs to a given family, e.g. errors.Is(err, errs.ErrConfig).
var (
	ErrScheduler   = &Error{kind: KindScheduler, msg: "scheduler error"}
	ErrConfig      = &Error{kind: KindConfig, msg: "the scheduler configuration is missing or invalid"}
	ErrZellij      = &Error{kind: KindZellij, msg: "a zellij action failed, or the process is not running inside zellij"}
	ErrBeads       = &Error{kind: KindBeads, msg: "a `bd` invocation failed or returned something unparseable"}
	ErrRunNotFound = &Error{kind: KindRunNotFound, msg: "a run directory was referenced that does not exist"}
	ErrHerdr       = &Error{kind: KindHerdr, msg: "a herdr command failed, or the process is not running inside herdr"}
	ErrHerdrCore   = &Error{kind: KindHerdrCore, msg: "an hc command failed, or the process is not running inside an hc terminal"}
)

// Error is a deliberate scheduler error of a specific Kind, optionally
// wrapping a cause.
type Error struct {
	kind Kind
	msg  string
	err  error // wrapped cause, may be nil
}

// Error implements the error interface.
func (e *Error) Error() string {
	if e.err != nil {
		return fmt.Sprintf("%s: %s", e.msg, e.err.Error())
	}
	return e.msg
}

// Unwrap exposes the wrapped cause, if any, to errors.Is/errors.As chains.
func (e *Error) Unwrap() error {
	return e.err
}

// Kind reports which deliberate error family e belongs to.
func (e *Error) Kind() Kind {
	return e.kind
}

// Is reports whether target is this error's own kind sentinel or the shared
// root. It deliberately does NOT compare messages: two config errors with
// different text are both config errors.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	return t.kind == e.kind || t.kind == KindScheduler
}

// Configf builds a KindConfig error with a formatted message.
func Configf(format string, a ...any) error {
	return &Error{kind: KindConfig, msg: fmt.Sprintf(format, a...)}
}

// Zellijf builds a KindZellij error with a formatted message.
func Zellijf(format string, a ...any) error {
	return &Error{kind: KindZellij, msg: fmt.Sprintf(format, a...)}
}

// Herdrf builds a KindHerdr error with a formatted message.
func Herdrf(format string, a ...any) error {
	return &Error{kind: KindHerdr, msg: fmt.Sprintf(format, a...)}
}

// HerdrCoref builds a KindHerdrCore error with a formatted message.
func HerdrCoref(format string, a ...any) error {
	return &Error{kind: KindHerdrCore, msg: fmt.Sprintf(format, a...)}
}

// Beadsf builds a KindBeads error with a formatted message.
func Beadsf(format string, a ...any) error {
	return &Error{kind: KindBeads, msg: fmt.Sprintf(format, a...)}
}

// RunNotFoundf builds a KindRunNotFound error with a formatted message.
func RunNotFoundf(format string, a ...any) error {
	return &Error{kind: KindRunNotFound, msg: fmt.Sprintf(format, a...)}
}

// Schedulerf builds a KindScheduler error with a formatted message.
func Schedulerf(format string, a ...any) error {
	return &Error{kind: KindScheduler, msg: fmt.Sprintf(format, a...)}
}

// Wrap builds an error of the given kind with a formatted message that also
// wraps cause, so errors.Is/errors.As can reach through to cause in addition
// to matching kind and KindScheduler.
func Wrap(kind Kind, cause error, format string, a ...any) error {
	return &Error{kind: kind, msg: fmt.Sprintf(format, a...), err: cause}
}
