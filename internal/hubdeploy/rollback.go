package hubdeploy

import (
	"context"
	"errors"
	"fmt"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Refusals of ExecuteVerify and ExecuteRollback, returned before anything
// runs. A caller maps each to 409 Conflict.
var (
	// ErrNoVerifyCommand means the adapter declares no verify_command.
	ErrNoVerifyCommand = errors.New("hubdeploy: adapter has no verify_command")
	// ErrNoRollbackCommand means the adapter declares no rollback_command.
	ErrNoRollbackCommand = errors.New("hubdeploy: adapter has no rollback_command")
	// ErrNoRollbackTarget means a rollback was asked for without the commit
	// to restore (Request.PreviousDeploySHA).
	ErrNoRollbackTarget = errors.New("hubdeploy: rollback has no target sha")
)

// RollbackResult is the outcome of ExecuteRollback once it started.
type RollbackResult struct {
	Adapter string
	// Rollback is the rollback_command's result.
	Rollback Result
	// Verify is the post-rollback verify_command's result; nil when the
	// adapter has no verify_command or the rollback itself failed.
	Verify *Result
	// RolledBack is set when rollback_command exited zero.
	RolledBack bool
	// VerifyPassed is set only when a verify_command ran after the rollback
	// and exited zero; it is false when none is configured (Verify is nil).
	VerifyPassed bool
	// FailedRollback is set when the rollback did not leave a verified
	// state: rollback_command failed, or the configured post-rollback
	// verify_command failed. The caller keeps its holds and escalates.
	FailedRollback bool
}

// ExecuteVerify runs req's adapter verify_command, the post-deploy smoke
// check, with the deploy context in its environment. It is read-only, so it
// is not gated on deploy_hold or approval (the deploy already ran). It
// refuses (ErrUnknownAdapter, ErrNoVerifyCommand) before running anything;
// once it ran it returns its Result and, when it failed, a *FailedError.
func (e *Executor) ExecuteVerify(ctx context.Context, req Request) (Result, error) {
	cfg, err := e.adapter(ctx, req)
	if err != nil {
		return Result{}, err
	}
	if len(cfg.VerifyCommand) == 0 {
		return Result{}, fmt.Errorf("%w: %q", ErrNoVerifyCommand, req.Adapter)
	}
	return e.runCommand(ctx, req, cfg, command{
		kind: "verify", argv: cfg.VerifyCommand, timeout: cfg.VerifyTimeout, defaultTimeout: DefaultVerifyTimeout,
	}, supervisorflows.DeployBlastRadius{})
}

// ExecuteRollback runs req's adapter rollback_command, restoring
// req.PreviousDeploySHA (LOTAN_ROLLBACK_TARGET_SHA) in place of the failed
// req.DeploySHA (LOTAN_FAILED_DEPLOY_SHA), then re-runs verify_command when
// the adapter has one. It is an emergency path: it ignores req.DeployHold,
// req.Approval and blast radius, and mints and revokes the adapter's Vault
// token around each command like Execute.
//
// It refuses (ErrUnknownAdapter, ErrNoRollbackCommand, ErrNoRollbackTarget)
// before running anything. A rollback that ran but did not verify is not an
// error: it comes back with FailedRollback set. An error after the refusals
// (Vault, the runner) also sets FailedRollback.
func (e *Executor) ExecuteRollback(ctx context.Context, req Request) (RollbackResult, error) {
	cfg, err := e.adapter(ctx, req)
	if err != nil {
		return RollbackResult{}, err
	}
	if len(cfg.RollbackCommand) == 0 {
		return RollbackResult{}, fmt.Errorf("%w: %q", ErrNoRollbackCommand, req.Adapter)
	}
	if req.PreviousDeploySHA == "" {
		return RollbackResult{}, fmt.Errorf("%w: %q", ErrNoRollbackTarget, req.Adapter)
	}
	out := RollbackResult{Adapter: req.Adapter}
	res, err := e.runCommand(ctx, req, cfg, command{
		kind: "rollback", argv: cfg.RollbackCommand, timeout: cfg.RollbackTimeout, defaultTimeout: DefaultRollbackTimeout,
		env: map[string]string{
			"LOTAN_ROLLBACK_TARGET_SHA": req.PreviousDeploySHA,
			"LOTAN_FAILED_DEPLOY_SHA":   req.DeploySHA,
		},
	}, supervisorflows.DeployBlastRadius{})
	out.Rollback = res
	var failed *FailedError
	if err != nil {
		out.FailedRollback = true
		if errors.As(err, &failed) {
			return out, nil
		}
		return out, err
	}
	out.RolledBack = true
	if len(cfg.VerifyCommand) == 0 {
		return out, nil
	}
	// After the rollback the live commit is the restored target.
	verifyReq := req
	verifyReq.DeploySHA, verifyReq.PreviousDeploySHA = req.PreviousDeploySHA, req.DeploySHA
	vres, err := e.ExecuteVerify(ctx, verifyReq)
	ran := err == nil || errors.As(err, &failed)
	if ran {
		out.Verify = &vres
	}
	out.VerifyPassed = err == nil
	if err != nil {
		out.FailedRollback = true
		if !ran {
			return out, err
		}
	}
	return out, nil
}

// AdapterConfig returns the named adapter's trusted configuration with every
// unset optional knob defaulted (WithDefaults), and false when the server
// config has no such adapter. A caller uses it to see whether an adapter has a
// verify_command, a rollback_command or a soak window before it asks for one.
func (e *Executor) AdapterConfig(name string) (DeployAdapterConfig, bool) {
	cfg, ok := e.Adapters[name]
	if !ok {
		return DeployAdapterConfig{}, false
	}
	return cfg.WithDefaults(), true
}

// adapter resolves and validates req's adapter, and checks ctx.
func (e *Executor) adapter(ctx context.Context, req Request) (DeployAdapterConfig, error) {
	cfg, ok := e.Adapters[req.Adapter]
	if !ok {
		return DeployAdapterConfig{}, fmt.Errorf("%w: %q", ErrUnknownAdapter, req.Adapter)
	}
	if err := cfg.Validate(); err != nil {
		return DeployAdapterConfig{}, fmt.Errorf("hubdeploy: adapter %s: %w", req.Adapter, err)
	}
	if err := ctx.Err(); err != nil {
		return DeployAdapterConfig{}, err
	}
	return cfg, nil
}
