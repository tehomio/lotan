# Tasks: Supervisor Release Control

Fifteen packages. Packages in the same wave change different files. The epic is blocked by `lotan-xc5p6` and by the Phase 1 epic.

## Wave 1

- [ ] 1.1 **`pkg-release-control-core`: plan contents, digest, step tables and retry rules** (`senior-engineer`, depends on: none)
  - Files: `internal/releasecontrol/*.go` (new)
  - Scope: design §2, §3 and §9 as pure Go: `lotan.release.control/v1`, digest, state machine, step table per repository type, retry and stop rules.
  - Verify: `mise run go:test:race -- ./internal/releasecontrol/... && mise run go:lint`
- [ ] 1.2 **`pkg-release-runs-store`: run and step tables** (`mid-engineer`, depends on: none)
  - Files: `internal/hubstore/{migrations,store,store_test}.go`, `internal/hubstore/release_runs.go` and test
  - Scope: one additive migration with the next free number at build time, including `hub_release_train.hold_run_id`, step locks, upgrade and downgrade safe.
  - Verify: `mise run go:test:race -- ./internal/hubstore/...`
- [ ] 1.3 **`pkg-fleet-proto-config`: version target message and `[update] follow`** (`mid-engineer`, depends on: none)
  - Files: `proto/lotan/hub/v1/hub.proto`, `internal/config/update.go` and test, `internal/cli/config_cmd.go`, `docs/scheduler-enterprise.md`
  - Scope: additive fields with numbers after those planned by `lotan-q1xvd`.
  - Verify: `mise run go:generate && mise run repo:lint && mise run go:test -- ./internal/config/... ./internal/cli/...`
- [ ] 1.4 **`pkg-forge-dispatch`: workflow dispatch, rerun, branch commit and revert PR** (`mid-engineer`, depends on: none)
  - Files: `internal/hubforge/client.go` and test, `internal/hubcloseout/mirror_revert.go` and test
  - Verify: `mise run go:test:race -- ./internal/hubforge/... ./internal/hubcloseout/...`

## Wave 2

- [ ] 2.1 **`pkg-plan-merge-authority`: merges, holds and planned-PR closeout** (`senior-engineer`, depends on: `pkg-release-control-core`, `pkg-release-runs-store`)
  - Files: `internal/hubcloseout/merge.go`, `internal/releasetrain/{gate,plan_gate}.go`, `internal/supervisorflows/closeout.go`, `internal/hubsupervisor/{closeout_adapter,branch_sync,release_prs}.go`, tests
  - Scope: `PlanAuthorization`, the run-scoped hold exception, conflict beads, the combined-change review requirement, plan approval in place of the release PR card.
  - Verify: `mise run go:test:race -- ./internal/hubcloseout/... ./internal/releasetrain/... ./internal/supervisorflows/... ./internal/hubsupervisor/...`
- [ ] 2.2 **`pkg-soak-signals`: baseline, sampling and verdict** (`senior-engineer`, depends on: `pkg-release-control-core`, `pkg-release-runs-store`)
  - Files: `internal/releasesoak/*.go` (new), `internal/hubcmd/log_counter.go` and test
  - Scope: design §8, including missing data.
  - Verify: `mise run go:test:race -- ./internal/releasesoak/... ./internal/hubcmd/...`
- [ ] 2.3 **`pkg-host-follow`: hosts follow the target** (`senior-engineer`, depends on: `pkg-fleet-proto-config`)
  - Files: `internal/update/{hub_follow,update}.go` and tests, `internal/hubclient/`, `internal/lifecycleconfig/host_setting.go` and test, `internal/supervisorrun/hub_bridge.go`, `internal/cli/{release_watch,conduct,hub_client,supervisor_run_cmd}.go`
  - Scope: design §7 host side: one updater per host, order up and down, settings list, pinned version, supervisor restart last.
  - Verify: `mise run go:test:race -- ./internal/update/... ./internal/hubclient/... ./internal/lifecycleconfig/... ./internal/supervisorrun/... ./internal/cli/...`

## Wave 3

- [ ] 3.1 **`pkg-release-controller`: run the steps** (`senior-engineer`, depends on: `pkg-forge-dispatch`, `pkg-plan-merge-authority`, `pkg-soak-signals`)
  - Files: `internal/hubsupervisor/release_control*.go`, `internal/hubsupervisor/{host,release_pipeline}.go`, tests
  - Scope: design §3, §5 and §9 for all three types, adoption after restart, rollback PR, wakes, owner check, the changed freeze and soak rules.
  - Verify: `mise run go:test:race -- ./internal/hubsupervisor/...`
- [ ] 3.2 **`pkg-release-control-api`: routes, OIDC claims and fleet delivery** (`senior-engineer`, depends on: `pkg-plan-merge-authority`, `pkg-soak-signals`, `pkg-fleet-proto-config`)
  - Files: `internal/hubserver/{http,auth,registry,service,supervisor_relay,supervisor_actions,release_pipeline}.go`, `internal/hubserver/{release_runs,release_claims,fleet_target}.go`, tests, `internal/hubdispatch/` (minimum version), `internal/itaudit/manifests.go`
  - Scope: design §6, §7 hub side and §10. Merge and approval handlers use the shared hold and plan checks; the holds route clears `hold_run_id`; the `oidc` auth tier. New routes start as `unit-only`; 5.1 binds them to `IT-HUB-21`.
  - Verify: `mise run go:test:race -- ./internal/hubserver/... ./internal/hubdispatch/... && mise run go:it:audit`

## Wave 4

- [ ] 4.1 **`pkg-release-control-config`: `[repos.<id>.release_control]` and wiring** (`mid-engineer`, depends on: `pkg-release-controller`, `pkg-release-control-api`)
  - Files: `internal/hubcmd/{supervisor_config,supervisor_wire,hubcmd}.go`, tests
  - Verify: `mise run go:test:race -- ./internal/hubcmd/...`
- [ ] 4.2 **`pkg-release-run-cli`: `lotan release run` and the self-release refusal** (`mid-engineer`, depends on: `pkg-release-control-api`)
  - Files: `internal/cli/{lifecycle_release_cmd,release_run_cmd,supervisor_selfrelease}.go`, tests, `.agents/docs/reference/scheduler-cli.md`
  - Verify: `mise run go:test:race -- ./internal/cli/...`
- [ ] 4.3 **`pkg-hubui-release-run`: run view and plan card** (`ux-designer`, depends on: `pkg-release-control-api`)
  - Files: `internal/hubui/web/`
  - Verify: `mise run hubui:build && mise run hubui:test && mise run hubui:verify`
- [ ] 4.4 **`pkg-release-skills`: supervisor release skill and evals** (`mid-engineer`, depends on: `pkg-release-run-cli`)
  - Files: `.lotan/skills/{lotan-supervisor,lotan-supervisor-self-release,lotan-supervisor-closeout}.md`, their evals, rendered adapters
  - Verify: `mise run go:skills:lint && mise run go:adapters:check`, plus a passing `lotan skill eval score`

## Wave 5

- [ ] 5.1 **`pkg-release-control-it-docs`: integration tests, RC sandbox downgrade test, specs and docs** (`senior-engineer`, depends on: all of wave 4 and `pkg-host-follow`)
  - Files: `internal/itest/**`, `internal/itaudit/manifests.go`, `.config/mise/scripts/lotan-rc-sandbox.sh`, `openspec/specs/lotan/**`, `docs/scheduler-release-control.md`, `docs/scheduler-web.md`, `ARCHITECTURE.md`
  - Verify: `mise run go:test:it && mise run go:it:audit && mise run repo:lint`

## Post-merge

- [ ] 6.1 **`pkg-release-control-activation`: turn it on, one repository at a time** (`mid-engineer`, labels: `post-merge`, `needs-human`, depends on: 5.1 and the companion epics)
  - Scope: release this epic by hand as the last hand-run release. Then enable `lotan` and run one patch release with Aaron watching, then one planned minor release. Enable `zaphon`, then `tevel`, each after one clean release of the previous repository. Set `[update] follow = "hub"` on each host. Retire `.pi/release-tools/` once all three have released.
  - Verify: one completed run per repository in `lotan release run status --json`.

## Companion epics (other repositories)

- `tehomio/tevel`: design §11, items 1 to 4.
- `tehomio/zaphon`: design §11, items 1 and 2.
