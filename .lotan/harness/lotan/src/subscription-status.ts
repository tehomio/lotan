import { readSnapshot, SNAPSHOT_ABSENT } from './read-snapshot.ts';
import { renderUsage } from './render-usage.ts';
import type { Snapshot } from './snapshot.ts';

type Model = { provider?: unknown } | undefined;
type Context = { signal?: AbortSignal; hasUI?: boolean; model?: Model; ui?: { setStatus?: (key: string, value: string | undefined) => void } };
type API = { on: (event: string, handler: (event: any, ctx: Context) => unknown) => unknown };
type Deps = { read?: (now: number) => Promise<Snapshot | null | typeof SNAPSHOT_ABSENT>; now?: () => number; interval?: (fn: () => void) => { unref?: () => void }; clear?: (timer: any) => void };

/** Each registration owns its own selection, pending read, timer and UI. */
export function registerUsageStatus(pi: API, deps: Deps = {}): void {
  const read = deps.read ?? readSnapshot, now = deps.now ?? Date.now;
  const interval = deps.interval ?? (fn => setInterval(fn, 60000));
  const clear = deps.clear ?? (timer => clearInterval(timer));
  let ctx: Context | undefined, selector: string | undefined, generation = 0;
  let timer: ReturnType<typeof interval> | undefined;
  let running = false, pending = false;
  const selected = (model: Model): string | undefined => typeof model?.provider === 'string' && model.provider ? model.provider : undefined;
  function dispose(): void {
    generation++;
    pending = false;
    if (timer) clear(timer);
    timer = undefined;
    try { ctx?.ui?.setStatus?.('lotan', undefined); } catch { /* UI has gone away */ }
    ctx = undefined;
    selector = undefined;
  }
  async function pump(): Promise<void> {
    if (running || !ctx) return;
    running = true;
    try {
      while (pending && ctx) {
        pending = false;
        const revision = generation, target: Context = ctx, identity = selector;
        let snapshot: Snapshot | null | typeof SNAPSHOT_ABSENT = null;
        try { snapshot = await read(now()); } catch { /* unavailable */ }
        if (revision === generation && target === ctx) {
          try { target.ui?.setStatus?.('lotan', snapshot === SNAPSHOT_ABSENT ? undefined : renderUsage(snapshot, identity, now())); } catch { /* UI has gone away */ }
        }
      }
    } finally { running = false; }
  }
  function refresh(model: Model): void {
    if (!ctx) return;
    selector = selected(model);
    generation++;
    pending = true;
    void pump();
  }
  function bind(next: Context): void {
    dispose();
    if (!next.hasUI || typeof next.ui?.setStatus !== 'function') return;
    ctx = next;
    timer = interval(() => refresh(ctx?.model));
    timer.unref?.();
    refresh(next.model);
  }
  pi.on('session_start', (_event, next) => bind(next));
  pi.on('session_switch', (_event, next) => bind(next));
  pi.on('model_select', (event, next) => { if (ctx) { ctx = next; refresh(event?.model); } });
  for (const event of ['before_agent_start', 'turn_start']) pi.on(event, (_event, next) => { if (ctx) { ctx = next; refresh(next.model); } });
  pi.on('session_shutdown', () => dispose());
}
