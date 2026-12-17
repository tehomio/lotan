import { readAgyFallback } from './agy-fallback.ts';
import type { AgyFallbackView } from './agy-fallback.ts';
import { readSnapshot, SNAPSHOT_ABSENT } from './read-snapshot.ts';
import { renderUsage } from './render-usage.ts';
import { detectPaneRoute } from './reviewer-routing.ts';
import type { PaneRoute } from './reviewer-routing.ts';
import type { Snapshot } from './snapshot.ts';

type Model = { provider?: unknown } | undefined;
type Context = { signal?: AbortSignal; hasUI?: boolean; model?: Model; ui?: { setStatus?: (key: string, value: string | undefined) => void } };
type API = { on: (event: string, handler: (event: any, ctx: Context) => unknown) => unknown };
type Deps = { read?: (now: number) => Promise<Snapshot | null | typeof SNAPSHOT_ABSENT>; readFallback?: (now: number) => Promise<AgyFallbackView>; env?: Record<string, string | undefined>; now?: () => number; interval?: (fn: () => void) => { unref?: () => void }; clear?: (timer: any) => void };

/** Each registration owns its own selection, pending read, timer and UI. */
export function registerUsageStatus(pi: API, deps: Deps = {}): void {
  const read = deps.read ?? readSnapshot, now = deps.now ?? Date.now;
  const readFallback = deps.readFallback ?? ((at: number) => readAgyFallback(at));
  const env = deps.env ?? process.env;
  // The pane's journaled spawn: its logical provider, since a latched google-ai-ultra pane runs Claude.
  let route: PaneRoute | undefined, routeResolved = false;
  const paneRoute = (): PaneRoute | undefined => {
    if (!routeResolved) {
      route = detectPaneRoute(env.LOTAN_JOURNAL, env.LOTAN_SPAWN);
      routeResolved = route !== undefined || !env.LOTAN_SPAWN?.trim();
    }
    return route;
  };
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
        // The fallback only relabels the Gemini row: without one, neither the latch nor the journal is read.
        const gemini = snapshot !== null && snapshot !== SNAPSHOT_ABSENT && (snapshot.antigravity?.['gemini-5h'] || snapshot.antigravity?.['gemini-weekly']);
        let agyFallback = false;
        if (gemini) try { agyFallback = (await readFallback(now())).active; } catch { /* inactive */ }
        const pane = gemini ? paneRoute() : undefined;
        agyFallback ||= pane?.agyFallback === true;
        if (revision === generation && target === ctx) {
          try { target.ui?.setStatus?.('lotan', snapshot === SNAPSHOT_ABSENT ? undefined : renderUsage(snapshot, identity, now(), { agyFallback, logicalProvider: pane?.provider })); } catch { /* UI has gone away */ }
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
