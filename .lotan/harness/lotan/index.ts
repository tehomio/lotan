// Entry point of Lotan, the harness extension. Source lives in .lotan/harness/lotan;
// the harness loads the generated bundle (build.mjs -> .lotan/harness/pi/extensions/lotan/
// index.js, installed by `lotan init` into the harness's user extension directory), which carries
// the OpenTelemetry dependencies inside it (design D4).
//
// LOAD WRAPPER: a failure to load the adapter becomes ONE stderr line per process and no registered
// handler; a failure while it registers is swallowed silently. Neither is ever a harness failure.
//
// AMBIGUITY 1 — HARNESS VERSION (decided): the version is the harness package's own `VERSION`
// export (pi-coding-agent dist/index.d.ts:2, dist/config.js:474 `VERSION = pkg.version`), imported
// through the specifier "@earendil-works/pi-coding-agent" that pi's extension loader maps to the
// running harness itself: dist/core/extensions/loader.js:468-479 uses `virtualModules` in the
// bundled/compiled distributions (the installed `pi` is dist/bundle/cli.js) and the alias table of
// :33-84 in unbundled builds — either way the module is the running harness, never a copy in our
// node_modules. The specifier is built at runtime (non-literal), so `tsc --noEmit` and `node --test`
// stay green with the harness NOT installed, and the bundler leaves it unresolved (it is also
// listed as external in build.mjs) so the bundle never carries a copy of the harness; outside pi
// the import rejects and the version is undefined. Rejected alternative: walking up from realpath(process.argv[1]) to a package.json —
// it names whatever script started node (e.g. a test runner or a wrapper), so it needs a package
// name check and still guesses; the loader-provided module is the harness by construction.
// Confirmed under the installed harness (pi 1.0.4) by loading a probe extension with
// `pi -e <probe>/index.ts -p hi`: the non-literal import yielded VERSION=1.0.4 and a dynamic
// relative `import("./src/x.ts")` resolved through jiti. Any failure, or a value that is not a
// 1..MAX_STR_BYTES (128)-byte string, yields undefined.
import type { HarnessApi } from "./src/adapter.ts";
import { registerAgyFallback } from "./src/agy-fallback.ts";
// attrs.ts is dependency-free constants, so this static import cannot fail the way the adapter can.
import { MAX_STR_BYTES } from "./src/attrs.ts";
import { registerReviewerRouting } from "./src/reviewer-routing.ts";
import { registerSkillDiscovery } from "./src/skill-discovery.ts";
import { registerSupervisorContext } from "./src/supervisor-context.ts";
import { registerUsageStatus } from "./src/subscription-status.ts";

type AdapterModule = {
  default: (pi: HarnessApi, deps?: { harnessVersion?: string }) => Promise<void>;
};

const LOAD_FAILED = "lotan-telemetry: the adapter failed to load; telemetry disabled\n";
/** The specifier pi's loader maps to the running harness (built at runtime: see header). */
export const HARNESS_MODULE = ["@earendil-works", "pi-coding-agent"].join("/");

let warned = false;

/**
 * The running harness's version. `importHarness` defaults to a dynamic import of `specifier`
 * (default HARNESS_MODULE); both are injectable so tests control success and failure.
 */
export async function harnessVersion(
  importHarness?: () => Promise<unknown>,
  specifier: string = HARNESS_MODULE,
): Promise<string | undefined> {
  const imp = importHarness ?? (() => import(specifier));
  try {
    const mod = (await imp()) as { VERSION?: unknown } | null;
    const v = mod?.VERSION;
    if (typeof v !== "string") return undefined;
    const n = Buffer.byteLength(v, "utf8");
    return n >= 1 && n <= MAX_STR_BYTES ? v : undefined;
  } catch {
    return undefined;
  }
}

export async function load(
  pi: HarnessApi,
  importAdapter: () => Promise<unknown> = () => import("./src/adapter.ts"),
  importHarness?: () => Promise<unknown>,
): Promise<void> {
  let mod: AdapterModule;
  try {
    mod = (await importAdapter()) as AdapterModule;
    if (typeof mod?.default !== "function") throw new Error("no adapter");
  } catch {
    if (!warned) {
      warned = true;
      try {
        process.stderr.write(LOAD_FAILED);
      } catch {
        // nothing to do
      }
    }
    return;
  }
  try {
    const version = await harnessVersion(importHarness);
    await mod.default(pi, version === undefined ? {} : { harnessVersion: version });
  } catch {
    // telemetry must never break the harness
  }
}

export default function (pi: HarnessApi): Promise<void> {
  registerUsageStatus(pi);
  const fallback = registerAgyFallback(pi);
  registerReviewerRouting(pi, { fallbackSettled: fallback.settled });
  registerSkillDiscovery(pi);
  registerSupervisorContext(pi);
  return load(pi);
}
