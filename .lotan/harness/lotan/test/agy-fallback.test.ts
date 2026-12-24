import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import entry from "../index.ts";
import type { HarnessApi } from "../src/adapter.ts";
import { readAgyFallback, registerAgyFallback } from "../src/agy-fallback.ts";

const MINUTE = 60 * 1000;
// 2026-12-31T23:50:00Z: an auto latch expires at the January 1st reset.
const NOW = Date.UTC(2026, 11, 31, 23, 50);
const JAN_1 = Date.UTC(2027, 0, 1);

function makeHome(): string {
  const home = mkdtempSync(join(tmpdir(), "lotan-agy-fallback-"));
  mkdirSync(join(home, ".lotan"), { mode: 0o700 });
  return home;
}

function makePi() {
  const handlers: ((ev: unknown, ctx: unknown) => unknown)[] = [];
  const api: HarnessApi = {
    on(event: string, handler: (ev: unknown, ctx: never) => unknown) {
      if (event === "message_end") handlers.push(handler as (ev: unknown, ctx: unknown) => unknown);
    },
  };
  return {
    api,
    /** Every handler returns undefined; only a failed turn may make it wait (a promise of undefined). */
    async end(message: Record<string, unknown>) {
      for (const h of handlers) {
        const ev = { type: "message_end", message: { role: "assistant", provider: "google-ai-ultra", ...message } };
        const out = h(ev, {});
        if (out instanceof Promise) assert.equal(message.stopReason, "error");
        assert.equal(await out, undefined);
      }
    },
  };
}

const rateLimited = { stopReason: "error", errorMessage: "429 Too Many Requests: try again later" };
const latch = (home: string) => JSON.parse(readFileSync(join(home, ".lotan", "agy-fallback.json"), "utf8"));

test("two consecutive google-ai-ultra 429s within five minutes latch; a clean turn between them resets the run", async () => {
  const home = makeHome();
  try {
    const clock = { now: NOW - 12 * MINUTE };
    const pi = makePi();
    const hook = registerAgyFallback(pi.api, { home, now: () => clock.now });

    await pi.end(rateLimited);
    await hook.settled();
    assert.deepEqual(latch(home), { version: 1, active: false, source: "", reason: "", latchedAtMs: 0, expiresAtMs: 0, recent429Ms: [clock.now], note: "" });
    assert.equal(statSync(join(home, ".lotan", "agy-fallback.json")).mode & 0o777, 0o600);

    // A clean turn clears the window, so the next 429 is a first one again.
    clock.now += MINUTE;
    await pi.end({ stopReason: "stop" });
    clock.now += MINUTE;
    await pi.end(rateLimited);
    await hook.settled();
    assert.equal(latch(home).active, false);

    // Another provider's 429 and a 429 older than the window do not count.
    await pi.end({ ...rateLimited, provider: "anthropic" });
    clock.now += 6 * MINUTE;
    await pi.end(rateLimited);
    await hook.settled();
    assert.deepEqual([latch(home).active, latch(home).recent429Ms], [false, [clock.now]]);

    clock.now = NOW;
    await pi.end({ stopReason: "error", errorMessage: "rate limit reached (429)" });
    await hook.settled();
    const state = latch(home);
    assert.deepEqual([state.active, state.source, state.reason, state.latchedAtMs, state.expiresAtMs], [true, "auto", "consecutive-429", NOW, JAN_1]);
    assert.equal((await readAgyFallback(NOW, home)).active, true);
    assert.equal((await readAgyFallback(JAN_1, home)).active, false);

    // A clean turn never clears an active latch.
    await pi.end({ stopReason: "stop" });
    await hook.settled();
    assert.deepEqual(latch(home), state);
  } finally {
    rmSync(home, { recursive: true, force: true });
  }
});

test("a monthly quota 429 latches at once, even with telemetry off, through the extension entry", async () => {
  const home = makeHome();
  const xdgConfig = mkdtempSync(join(tmpdir(), "lotan-agy-xdg-"));
  const saved = { HOME: process.env.HOME, XDG_CONFIG_HOME: process.env.XDG_CONFIG_HOME };
  try {
    process.env.HOME = home;
    process.env.XDG_CONFIG_HOME = xdgConfig;
    const pi = makePi();
    await entry(pi.api);
    await pi.end({ stopReason: "error", errorMessage: "429 RESOURCE_EXHAUSTED: monthly quota exceeded" });
    for (let i = 0; i < 400 && !(await readAgyFallback(Date.now(), home)).active; i++) await new Promise((r) => setTimeout(r, 5));
    const state = latch(home);
    assert.deepEqual([state.active, state.source, state.reason], [true, "auto", "quota-exhausted"]);
  } finally {
    for (const [k, v] of Object.entries(saved)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
    rmSync(home, { recursive: true, force: true });
    rmSync(xdgConfig, { recursive: true, force: true });
  }
});

test("a lock held by another writer leaves the latch untouched and the turn unharmed", async () => {
  const home = makeHome();
  const lockFile = join(home, ".lotan", "agy-fallback.lock");
  writeFileSync(lockFile, "", { mode: 0o600 });
  // The Go writers take the same flock on the sibling lock file.
  const holder = spawn("flock", ["-x", lockFile, "-c", "echo locked; sleep 10"], { stdio: ["ignore", "pipe", "ignore"] });
  try {
    await new Promise((resolve) => holder.stdout.once("data", resolve));
    const pi = makePi();
    const hook = registerAgyFallback(pi.api, { home, now: () => NOW });
    await pi.end({ stopReason: "error", errorMessage: "429 monthly quota exceeded" });
    await hook.settled();
    assert.equal((await readAgyFallback(NOW, home)).active, false);
    assert.throws(() => statSync(join(home, ".lotan", "agy-fallback.json")));
  } finally {
    holder.kill();
    rmSync(home, { recursive: true, force: true });
  }
});

test("a corrupt or non-private latch file reads as inactive", async () => {
  const home = makeHome();
  try {
    const path = join(home, ".lotan", "agy-fallback.json");
    const manual = { version: 1, active: true, source: "manual", reason: "manual", latchedAtMs: NOW, expiresAtMs: 0, recent429Ms: [], note: "" };
    writeFileSync(path, JSON.stringify(manual), { mode: 0o600 });
    assert.equal((await readAgyFallback(JAN_1 + 365 * 24 * 60 * MINUTE, home)).active, true);
    for (const [body, mode] of [["{not json", 0o600], [JSON.stringify({ ...manual, version: 2 }), 0o600], [JSON.stringify(manual), 0o644]] as const) {
      rmSync(path);
      writeFileSync(path, body, { mode });
      assert.equal((await readAgyFallback(NOW, home)).active, false);
    }
  } finally {
    rmSync(home, { recursive: true, force: true });
  }
});
