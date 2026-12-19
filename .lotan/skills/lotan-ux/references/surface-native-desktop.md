# Native desktop and TUI surface

Specifics for desktop apps (Rust GUIs such as `egui`, `iced`, `gpui`, `tauri`;
GTK, Cocoa, WinUI bindings) and terminal UIs, for [`lotan-ux`](../../lotan-ux.md)
siblings and [`lotan-ux-verify`](../../lotan-ux-verify.md). Foundations:
[industry principles](./industry-principles.md),
[accessibility and ergonomics](./accessibility-and-ergonomics.md).

## Platform behavior

- Follow the host OS: native window chrome, menu bar placement, standard
  dialogs and focus behavior. Custom chrome needs a reason.
- Shortcuts use `Cmd` on macOS and `Ctrl` elsewhere for the same action;
  list them in menus so they are discoverable. Do not shadow system or
  screen-reader keys.
- Keyboard-first: full tab order, visible focus, `Escape` to dismiss, arrow
  keys inside composite widgets.
- HiDPI and fractional scaling: layout in logical pixels, crisp assets at
  every scale factor, test at 1x and 2x and one fractional scale.
- Persist window size, position and panel layout.

## Responsiveness

- The UI thread never blocks on I/O, parsing or rendering large data; run
  work on background tasks and deliver results by message. Budget 16 ms per
  frame; long operations show progress and can be cancelled.
- Virtualize long lists and tables; update in place, preserving selection and
  scroll.

## Accessibility

- Wire the accessibility tree: AccessKit for Rust toolkits that support it
  (`egui`, `iced` and `winit`-based stacks via integration); platform
  accessibility APIs for GTK, Cocoa and WinUI. Give every interactive widget
  a role and a name.
- Honor system theme, font scale, high contrast and reduced motion.

## TUI notes

- Respect terminal size changes and a minimum usable size; degrade, do not
  crash.
- Do not rely on color alone; support `NO_COLOR` and 16-color terminals.
- Keys: arrows and `j`/`k` plus a visible help line; `q` and `Ctrl+C` exit
  cleanly and restore the terminal.

## Verification patterns

- A `verify_command` should run headless in CI: a software renderer or
  virtual display (`xvfb-run` on Linux, a `wgpu` software adapter) that
  renders real frames.
- Golden screenshots: render fixed fixtures at fixed sizes and scale
  factors, write images to the screenshot directory, compare to approved
  goldens and open any diff.
- Assert the accessibility tree: roles, names and focus order for the
  changed screens, not pixels alone.
- For a TUI, snapshot the rendered buffer or run in a pseudo-terminal at set
  sizes and inspect the result.
- The command must fail when nothing was exercised; zero collected tests is
  not a pass.
