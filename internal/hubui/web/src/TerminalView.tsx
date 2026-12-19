// The shared terminal emulator: xterm.js attached to one client terminal over
// the hub's WebSocket. Used by the Global Terminals screen and by run rows.
// Its palette follows the hub's dark/light theme live, without reattaching.
import { useEffect, useRef, useState } from "react";
import { Terminal as XTerm, type ITheme } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";
import { LoaderCircle, PlugZap, RotateCcw, SquareTerminal } from "lucide-react";
import { attachURL } from "./api";
import { connectTerminal } from "./terminalSocket";
import { useTheme, type Theme } from "./theme";
import { Button, cx } from "./ui";

// Backgrounds and text match the design tokens (--surface-inset and --text
// in dark, --surface-panel and --text in light); every ANSI color keeps at
// least 4.5:1 against its background, so `ls --color` stays legible in both.
const PALETTES: Record<Theme, ITheme> = {
  dark: {
    background: "#0e1117",
    foreground: "#e7eaf0",
    cursor: "#7cb4ff",
    cursorAccent: "#0e1117",
    selectionBackground: "rgba(124, 180, 255, 0.35)",
    black: "#6e7681",
    red: "#ff7b72",
    green: "#3fb950",
    yellow: "#d29922",
    blue: "#58a6ff",
    magenta: "#bc8cff",
    cyan: "#39c5cf",
    white: "#b1bac4",
    brightBlack: "#8b949e",
    brightRed: "#ffa198",
    brightGreen: "#56d364",
    brightYellow: "#e3b341",
    brightBlue: "#79c0ff",
    brightMagenta: "#d2a8ff",
    brightCyan: "#56d4dd",
    brightWhite: "#f0f6fc",
  },
  light: {
    background: "#ffffff",
    foreground: "#161a21",
    cursor: "#0b5bd3",
    cursorAccent: "#ffffff",
    selectionBackground: "rgba(11, 91, 211, 0.22)",
    black: "#24292f",
    red: "#cf222e",
    green: "#116329",
    yellow: "#7d4e00",
    blue: "#0969da",
    magenta: "#8250df",
    cyan: "#1b7c83",
    white: "#57606a",
    brightBlack: "#57606a",
    brightRed: "#a40e26",
    brightGreen: "#1a7f37",
    brightYellow: "#633c01",
    brightBlue: "#0550ae",
    brightMagenta: "#6639ba",
    brightCyan: "#1b7c83",
    brightWhite: "#24292f",
  },
};

/** The xterm.js palette for a resolved hub theme. */
export function terminalTheme(theme: Theme): ITheme {
  return PALETTES[theme];
}

interface Props {
  clientId: string;
  machine: string;
  terminal: string;
  /** A stale client cannot attach; the view says so instead of connecting. */
  readOnly?: boolean;
}

type Phase = "connecting" | "connected" | "ended";

export function TerminalView({ clientId, machine, terminal, readOnly }: Props) {
  const host = useRef<HTMLDivElement>(null);
  const term = useRef<XTerm | null>(null);
  const { theme } = useTheme();
  // Read when a terminal is created; later changes go through options.theme.
  const themeRef = useRef(theme);
  const [status, setStatus] = useState("connecting…");
  const [phase, setPhase] = useState<Phase>("connecting");
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    const el = host.current;
    if (!el || readOnly) return;
    setPhase("connecting");
    setStatus("connecting…");
    const xt = new XTerm({
      cursorBlink: true,
      fontSize: 13,
      fontFamily: "ui-monospace, SFMono-Regular, Menlo, Consolas, monospace",
      theme: terminalTheme(themeRef.current),
      scrollback: 5000,
    });
    term.current = xt;
    const fit = new FitAddon();
    xt.loadAddon(fit);
    xt.open(el);
    try {
      fit.fit();
    } catch {
      // Not laid out yet: keep xterm's default 80x24.
    }
    const sock = connectTerminal(attachURL(clientId, machine, terminal, xt.cols, xt.rows), {
      onOpen: () => {
        setPhase("connected");
        setStatus("connected");
      },
      onOutput: (d) => xt.write(d),
      onClosed: (c) => {
        setPhase("ended");
        setStatus(
          c ? `terminal ended (${c.reason || "closed"}${c.exitCode ? `, exit ${c.exitCode}` : ""})` : "disconnected",
        );
      },
    });
    const subs = [
      xt.onData((s) => sock.input(s)),
      xt.onBinary((s) => sock.input(Uint8Array.from(s, (c) => c.charCodeAt(0)))),
      xt.onResize(({ cols, rows }) => sock.resize(cols, rows)),
    ];
    const ro = new ResizeObserver(() => {
      try {
        fit.fit();
      } catch {
        // Hidden or detached: nothing to fit.
      }
    });
    ro.observe(el);
    xt.focus();
    return () => {
      ro.disconnect();
      subs.forEach((d) => d.dispose());
      sock.close();
      xt.dispose();
      term.current = null;
    };
  }, [clientId, machine, terminal, readOnly, attempt]);

  // Repaint the live terminal when the hub theme flips.
  useEffect(() => {
    themeRef.current = theme;
    if (term.current) term.current.options.theme = terminalTheme(theme);
  }, [theme]);

  if (readOnly) {
    return (
      <div className="flex flex-col items-center gap-2 rounded-xl border border-dashed border-line-strong bg-panel px-4 py-10 text-center">
        <PlugZap aria-hidden="true" className="size-6 text-subtle" />
        <p className="m-0 font-medium">The client is stale: attaching is unavailable until it reconnects.</p>
      </div>
    );
  }
  const palette = terminalTheme(theme);
  return (
    <div className="overflow-hidden rounded-xl border border-line" style={{ background: palette.background }}>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 border-b border-line bg-panel px-3 py-2">
        <SquareTerminal aria-hidden="true" className="size-4 text-muted" />
        <span className="min-w-0 font-mono text-[0.8125rem] break-all">
          {machine}/{terminal}
        </span>
        <span
          role="status"
          className={cx(
            "inline-flex items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold",
            phase === "connected"
              ? "border-ok/35 bg-ok-tint text-ok"
              : phase === "ended"
                ? "border-line bg-neutral-tint text-muted"
                : "border-accent/35 bg-accent-tint text-accent",
          )}
        >
          {phase === "connecting" ? (
            <LoaderCircle aria-hidden="true" className="size-3 motion-safe:animate-spin" />
          ) : (
            <span aria-hidden="true" className={cx("size-1.5 rounded-full", phase === "connected" ? "bg-ok" : "bg-muted")} />
          )}
          {status}
        </span>
        {phase === "ended" && (
          <Button size="sm" className="ml-auto" onClick={() => setAttempt((n) => n + 1)}>
            <RotateCcw aria-hidden="true" className="size-3.5" />
            Reconnect
          </Button>
        )}
      </div>
      <div
        className="h-[calc(100dvh-13rem)] min-h-[300px] p-1"
        ref={host}
        data-testid="terminal-host"
        data-terminal-theme={theme}
      />
    </div>
  );
}
