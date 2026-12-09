// Stuck-tool watchdog: monitors in-flight tool calls and fires callbacks
// when they exceed a threshold duration (in multiples of the threshold).
// Pure module with no dependencies.

export interface InFlightCall<T> {
  id: string;
  agent: string;
  tool: string;
  start: number; // milliseconds
  data: T; // caller-owned: span, position attrs
  fired: number; // number of multiples of threshold that have fired
  longRunning: boolean;
}

export interface WatchdogOptions<T> {
  thresholdSeconds: number;
  now: () => number;
  onLongRunning: (call: InFlightCall<T>, elapsedSeconds: number) => void;
  intervalMs?: number; // default 30000
  setInterval?: (fn: () => void, ms: number) => unknown;
  clearInterval?: (h: unknown) => void;
}

export class Watchdog<T> {
  private calls: Map<string, InFlightCall<T>> = new Map();
  private intervalHandle: unknown = undefined;
  private options: WatchdogOptions<T>;

  constructor(options: WatchdogOptions<T>) {
    this.options = options;
  }

  start(): void {
    if (this.intervalHandle !== undefined) {
      return; // already started
    }

    const intervalMs = this.options.intervalMs ?? 30000;
    const setIntervalFn = this.options.setInterval ?? globalThis.setInterval;

    this.intervalHandle = setIntervalFn(() => {
      this.tick();
    }, intervalMs);

    // Call unref() if the handle has it (Node.js timers)
    if (this.intervalHandle && typeof (this.intervalHandle as any).unref === 'function') {
      (this.intervalHandle as any).unref();
    }
  }

  stop(): void {
    if (this.intervalHandle === undefined) {
      return; // already stopped
    }

    const clearIntervalFn = this.options.clearInterval ?? (globalThis.clearInterval as (h: unknown) => void);
    clearIntervalFn(this.intervalHandle);
    this.intervalHandle = undefined;
  }

  begin(id: string, agent: string, tool: string, data: T): void {
    const now = this.options.now();
    this.calls.set(id, {
      id,
      agent,
      tool,
      start: now,
      data,
      fired: 0,
      longRunning: false,
    });
  }

  end(id: string): InFlightCall<T> | undefined {
    const call = this.calls.get(id);
    this.calls.delete(id);
    return call;
  }

  tick(): void {
    const now = this.options.now();

    for (const call of this.calls.values()) {
      const elapsedMs = now - call.start;
      const k = Math.floor(elapsedMs / (this.options.thresholdSeconds * 1000));

      if (k > call.fired) {
        call.fired = k;
        call.longRunning = true;

        // Fire callback with elapsed seconds (floored)
        const elapsedSeconds = Math.floor(elapsedMs / 1000);
        try {
          this.options.onLongRunning(call, elapsedSeconds);
        } catch {
          // Swallow exceptions from callback
        }
      }
    }
  }

  inFlight(): InFlightCall<T>[] {
    return Array.from(this.calls.values());
  }

  longestByAgentTool(): Array<{ agent: string; tool: string; elapsedSeconds: number; call: InFlightCall<T> }> {
    const now = this.options.now();
    const byKey = new Map<string, { agent: string; tool: string; elapsedSeconds: number; call: InFlightCall<T> }>();

    for (const call of this.calls.values()) {
      const key = `${call.agent}|${call.tool}`;
      const elapsedMs = now - call.start;
      const elapsedSeconds = elapsedMs / 1000;

      const existing = byKey.get(key);
      if (!existing || elapsedSeconds > existing.elapsedSeconds) {
        byKey.set(key, {
          agent: call.agent,
          tool: call.tool,
          elapsedSeconds,
          call,
        });
      }
    }

    return Array.from(byKey.values());
  }
}
