// The shared terminal emulator: xterm.js attached to one client terminal over
// the hub's WebSocket. Used by the Global Terminals screen and by run rows.
import { useEffect, useRef, useState } from "react";
import { Terminal as XTerm } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";
import { attachURL } from "./api";
import { connectTerminal } from "./terminalSocket";

interface Props {
  clientId: string;
  machine: string;
  terminal: string;
  /** A stale client cannot attach; the view says so instead of connecting. */
  readOnly?: boolean;
}

export function TerminalView({ clientId, machine, terminal, readOnly }: Props) {
  const host = useRef<HTMLDivElement>(null);
  const [status, setStatus] = useState("connecting…");
  const [attempt, setAttempt] = useState(0);
  const [ended, setEnded] = useState(false);

  useEffect(() => {
    const el = host.current;
    if (!el || readOnly) return;
    setEnded(false);
    setStatus("connecting…");
    const term = new XTerm({
      cursorBlink: true,
      fontSize: 13,
      fontFamily: "ui-monospace, SFMono-Regular, Menlo, Consolas, monospace",
      theme: { background: "#0d1117", foreground: "#e6edf3" },
      scrollback: 5000,
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    term.open(el);
    try {
      fit.fit();
    } catch {
      // Not laid out yet: keep xterm's default 80x24.
    }
    const sock = connectTerminal(
      attachURL(clientId, machine, terminal, term.cols, term.rows),
      {
        onOpen: () => setStatus("connected"),
        onOutput: (d) => term.write(d),
        onClosed: (c) => {
          setEnded(true);
          setStatus(
            c
              ? `terminal ended (${c.reason || "closed"}${c.exitCode ? `, exit ${c.exitCode}` : ""})`
              : "disconnected",
          );
        },
      },
    );
    const subs = [
      term.onData((s) => sock.input(s)),
      term.onBinary((s) => sock.input(Uint8Array.from(s, (c) => c.charCodeAt(0)))),
      term.onResize(({ cols, rows }) => sock.resize(cols, rows)),
    ];
    const ro = new ResizeObserver(() => {
      try {
        fit.fit();
      } catch {
        // Hidden or detached: nothing to fit.
      }
    });
    ro.observe(el);
    term.focus();
    return () => {
      ro.disconnect();
      subs.forEach((d) => d.dispose());
      sock.close();
      term.dispose();
    };
  }, [clientId, machine, terminal, readOnly, attempt]);

  if (readOnly) {
    return <p className="muted">The client is stale: attaching is unavailable until it reconnects.</p>;
  }
  return (
    <div className="term">
      <div className="term-bar">
        <span className="mono">
          {machine}/{terminal}
        </span>
        <span className="muted">{status}</span>
        {ended && (
          <button type="button" onClick={() => setAttempt((n) => n + 1)}>
            Reconnect
          </button>
        )}
      </div>
      <div className="term-host" ref={host} />
    </div>
  );
}
