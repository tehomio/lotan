# Multiplexer backends: tmux and headless

[`shachar`](./scheduler.md) can drive tmux, or run with no terminal multiplexer
at all. Both sit behind the same `internal/multiplexer` client as zellij, herdr
and herdr-core; see [Multiplexer backends: herdr](./scheduler-multiplexer-herdr.md#backend-selection)
for how `--multiplexer` and `[multiplexer] backend` choose among them.

## tmux

`--multiplexer tmux` (or `[multiplexer] backend = "tmux"`) drives the `tmux`
executable on `PATH`. `auto` picks it when `$TMUX` is present and none of
`HC_TERMINAL_ID`, `HERDR_ENV` or `ZELLIJ` is. The scheduler is inside tmux when
`$TMUX` is set; its home pane is `$TMUX_PANE`.

- **Layout.** A tab is a tmux window and a pane is a tmux pane. There are no
  groups. Workers go in `<base>-slaves-N` windows of `[multiplexer]
  panes_per_tab` panes, and a window goes with its last pane.
- **Scope.** `--session <name>` binds the client to that tmux session. Without
  it the client sees and creates windows in the home pane's session only.
- **Launch.** A worker's argv is exec'd by tmux (`new-window`, `split-window` or
  `respawn-pane`), never typed into a shell.
- **State.** A new window's root pane runs an idle placeholder, marked by the
  pane option `@lotan_fresh`, until the next worker claims it. A pane's title
  is the pane option `@lotan_title`, which a program rewriting the terminal
  title cannot disturb. Panes a pre-Lotan scheduler marked with
  `@shachar_fresh` / `@shachar_title` read the same way. Nothing is kept
  outside tmux, so a restarted scheduler recovers from `tmux list-panes` alone.
- **Input and screen.** `WriteChars` is `send-keys -l` then `Enter`; `DumpScreen`
  is `capture-pane -p`. Closing a pane is `kill-pane`.
- **Server identity.** The tmux server pid, so a restarted server is noticed.

## headless

`--multiplexer headless` (or `[multiplexer] backend = "headless"`) needs no
terminal multiplexer. It is never auto-detected. Each worker is a detached
subprocess, started in its own session so it outlives the scheduler. State is
under `<state dir>/headless/`, private to the user:

| Path | Holds |
| --- | --- |
| `panes.json` (`0600`) | tabs, panes and pids; rewritten atomically under `panes.lock` |
| `logs/<pane>.log` (`0600`) | the pane's stdout and stderr, kept to 1 MiB by dropping the oldest half |
| `in/<pane>.fifo` (`0600`) | the pane's stdin, fed by `WriteChars` |

- **Screen.** `DumpScreen` is the last 8 KiB of the log. The log is trimmed when
  a snapshot or a dump finds it over the cap, so a very chatty worker can
  exceed it between looks and a write racing a trim can be lost.
- **Liveness.** Each snapshot drops panes whose process is gone, with their log
  and FIFO. A pid counts as alive only while it still leads the process group it
  was started as, so a recycled pid is never signalled.
- **Closing.** `ClosePane` sends `SIGTERM` to the pane's process group and waits
  up to a second for it to exit. A pane that ignores it stays listed until it
  dies; there is no `SIGKILL`.
- **Home.** The home pane (`home`) is the scheduler itself: always present, no
  screen, no input, cannot be closed. There is one worker tab and no groups, so
  `panes_per_tab` does not apply.
- **Environment.** Each worker sees `LOTAN_HEADLESS_PANE_ID` and
  `LOTAN_HEADLESS_STATE_DIR`, and their legacy spellings
  `SHACHAR_HEADLESS_PANE_ID` and `SHACHAR_HEADLESS_STATE_DIR`.
