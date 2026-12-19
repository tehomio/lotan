# Auto-Drain Accepted Research Epics

## Problem

When a requester approves a Research plan and `lotan-research` publishes the OpenSpec and creates the epic and child beads, the epic does not enter the fleet's active drain list. The operator must manually run `lotan drain add <epic>` afterwards—an extra manual step after having already given explicit human approval at the `approval` gate.

Meanwhile, `openspec/specs/lotan/admission/spec.md` currently prohibits any automated drain-list entry ("nothing SHALL enter the drain list automatically"), and scheduler-dispatched Research panes running inside `[worker.sandbox]` cannot safely call `lotan drain add` directly because `LoadBoard()` reads `<StateDir>/runs/*` and `LockFocusAdmission()` flocks `<StateDir>/focus.lock` outside the sandbox's allowed paths.

## Scope

### In scope
- Amend `lotan/admission`, `lotan/cli`, and `lotan/worker` specifications so human-approved Research epics published under `handoff=planning-pr` enroll into the active drain list by default, with a per-run opt-out at `approval`.
- Add shared safe, idempotent epic enrollment (`drains.EnsureEpic`) and expose it via `lotan drain add --if-absent <epic|bead> [--max-priority N] [--note TEXT]` for interactive Research `publish` and operators.
- Fold structured `research.end` detail tokens (`outcome`, `epic`, `change`, `drain`) onto `model.RunState`, fix `.lotan/scripts/report_position.py` to prefer `lotan` before `shachar`, and enroll dispatched Research epics on the host scheduler under `focus.lock` upon Research run completion while keeping `[worker.sandbox]` strictly confined.
- Update `lotan-research.formula.toml`, core skills, scheduler docs, `openspec/specs/lotan/README.md`, and rendered harness adapters.

### Out of scope
- Auto-draining under `handoff=branch` or `handoff=local-copy` (where the OpenSpec has not merged to `origin/main`).
- Auto-draining epics created outside the Research workflow, or widening `[worker.sandbox]` to grant worker panes direct write access to `<StateDir>/focus.lock` or `<StateDir>/runs/*`.
- Automatically allowing `no-auto` child beads (`lotan drain allow` remains explicit human consent).
- Hub UI / `webview` / `drain status` schema changes (existing views already render `note` and `set_by` from `board.Focuses`).
- Changing `config.ResearchGrantsSentence` (existing wording already directs panes to publish through the ordinary Research path).

## Settled decisions

1. **Enrollment mechanism (interactive vs dispatched):** Hybrid — interactive Research (`$LOTAN_RUN` unset) calls `lotan drain add --if-absent <epic>` directly in `publish`; scheduler-dispatched Research (`$LOTAN_RUN` set) signals the published epic on `research.end` and the host scheduler enrolls it under `focus.lock`, keeping `[worker.sandbox]` strictly confined.
2. **Handoff modes & opt-out:** Auto-drain applies to `handoff=planning-pr` only (where the OpenSpec has merged to `origin/main` so Build worktrees see it). Auto-drain is the default on approval, with a per-run opt-out at the `approval` human gate ("approve & publish without draining").
3. **Edge-case semantics (idempotency, overlap, childless epics):** Safe idempotent skip — already-drained epics (with or without `--max-priority`) are a no-op preserving existing ceiling, note, and allowances; epics beneath an active parent drain are a no-op; epics containing an active sub-epic drain or having 0 unfinished non-epic child beads skip auto-drain with a warning. Applies identically to `mode=initial` and `mode=amendment`.
4. **Failure policy & provenance note:** Best-effort warn with the exact manual `lotan drain add <epic>` command rather than failing `publish` or blocking Research completion/reaping. Stamp drain note `"research:<change>"`.

## Affected Specifications and Documentation

- **Specs:** `lotan/admission`, `lotan/cli`, `lotan/worker` (no `lotan/journal` or `lotan/web` delta required: reuses existing `worker.phase` and `focus.set` events).
- **Workflow & skills:** `.beads/formulas/lotan-research.formula.toml`, `.lotan/scripts/report_position.py`, `.lotan/skills/lotan-research.md`, `.lotan/skills/lotan-drain.md`, `.lotan/skills/lotan-scheduler.md`, `.lotan/skills/lotan-scheduler/references/admission.md`, and rendered `.agents/skills/*` adapters.
- **Docs & registry:** `docs/scheduler-drains.md`, `docs/scheduler.md`, `docs/scheduler-focus-ownership-1.md`, `docs/scheduler-lifecycle-selection.md`, `openspec/specs/lotan/README.md`.
