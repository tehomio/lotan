// The terminal attach protocol over one WebSocket: binary messages carry
// terminal bytes both ways; the browser sends text {"type":"resize",...} and
// the hub sends text {"type":"closed","reason":R,"exitCode":N} before it
// closes the socket.

export interface TerminalClosed {
  reason: string;
  exitCode: number;
}

export interface TerminalSocketHandlers {
  onOpen?: () => void;
  onOutput: (data: Uint8Array) => void;
  /** Called once when the socket ends; null when the hub sent no closed message. */
  onClosed: (closed: TerminalClosed | null) => void;
}

export interface TerminalSocket {
  input: (data: string | Uint8Array<ArrayBuffer>) => void;
  resize: (cols: number, rows: number) => void;
  close: () => void;
}

type SocketCtor = new (url: string) => WebSocket;

const encoder = new TextEncoder();

export function connectTerminal(
  url: string,
  h: TerminalSocketHandlers,
  Socket: SocketCtor = WebSocket,
): TerminalSocket {
  const ws = new Socket(url);
  ws.binaryType = "arraybuffer";
  let closed: TerminalClosed | null = null;
  let ended = false;
  const open = () => ws.readyState === 1; // WebSocket.OPEN

  ws.onopen = () => h.onOpen?.();
  ws.onmessage = (ev: MessageEvent) => {
    if (typeof ev.data === "string") {
      try {
        const msg = JSON.parse(ev.data) as { type?: string; reason?: string; exitCode?: number };
        if (msg.type === "closed") {
          closed = { reason: msg.reason ?? "", exitCode: msg.exitCode ?? 0 };
        }
      } catch {
        // Unknown control text is ignored.
      }
      return;
    }
    h.onOutput(new Uint8Array(ev.data as ArrayBuffer));
  };
  ws.onclose = () => {
    if (ended) return;
    ended = true;
    h.onClosed(closed);
  };

  return {
    input(data) {
      if (open()) ws.send(typeof data === "string" ? encoder.encode(data) : data);
    },
    resize(cols, rows) {
      if (open()) ws.send(JSON.stringify({ type: "resize", cols, rows }));
    },
    close() {
      ended = true;
      ws.close();
    },
  };
}
