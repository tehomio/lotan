// Shared harness for the usage-status tests: an injected fake clock and timer,
// a UI stub whose every setter but Lotan's own status slot is a failing spy, and
// traps that observe file opens and refuse subprocess and network use.
import assert from 'node:assert/strict';
import childProcess from 'node:child_process';
import fs from 'node:fs';
import fsp from 'node:fs/promises';
import http from 'node:http';
import https from 'node:https';
import { syncBuiltinESMExports } from 'node:module';
import net from 'node:net';
import { mock } from 'node:test';
import { join } from 'node:path';
import type { SNAPSHOT_ABSENT } from '../src/read-snapshot.ts';
import type { Snapshot } from '../src/snapshot.ts';
import { registerUsageStatus } from '../src/subscription-status.ts';

export const tick = () => new Promise<void>(resolve => setImmediate(resolve));

/** Wait for real file I/O to finish: resolves once `done` holds or fails after two seconds. */
export async function until(done: () => boolean): Promise<void> {
  for (let i = 0; i < 400 && !done(); i++) await new Promise(resolve => setTimeout(resolve, 5));
  assert.ok(done(), 'timed out waiting for the status update');
}

const UI_SETTERS = ['setFooter', 'setHeader', 'setTitle', 'setWidget', 'setEditorText', 'setEditorComponent', 'setWorkingMessage', 'setHiddenThinkingLabel', 'setToolsExpanded', 'notify', 'custom', 'select', 'confirm', 'input', 'editor', 'onTerminalInput', 'setTheme'];

export function makeUI(updates: (string | undefined)[], violations: string[]) {
  const ui: Record<string, unknown> = {
    setStatus: (key: string, value: string | undefined) => {
      // The status slot is the only thing Lotan may touch. Record rather than throw:
      // the extension swallows a throwing UI.
      if (key !== 'lotan') violations.push(`setStatus(${key})`);
      updates.push(value);
    },
  };
  for (const name of UI_SETTERS) ui[name] = (...args: unknown[]) => { violations.push(`${name}(${args.length} args)`); };
  return ui;
}

type Reader = (now: number) => Promise<Snapshot | null | typeof SNAPSHOT_ABSENT>;

/** A registration driven by a fake clock and a manually fired fallback timer. */
export function makeSession(read?: Reader, startMs = 1760000600000) {
  const handlers = new Map<string, (event: any, ctx: any) => unknown>();
  const updates: (string | undefined)[] = [];
  const violations: string[] = [];
  const clock = { now: startMs };
  let fallback = () => {};
  let cleared = false;
  const ctx = { hasUI: true, model: { provider: 'anthropic' }, ui: makeUI(updates, violations) };
  registerUsageStatus({ on: (name, fn) => handlers.set(name, fn) }, { ...(read ? { read } : {}), now: () => clock.now, interval: fn => { fallback = fn; return { unref() {} }; }, clear: () => { cleared = true; } });
  return {
    emit: (name: string, event: any = {}, context: any = ctx) => handlers.get(name)!(event, context),
    ctx, updates, violations, clock,
    fallback: () => fallback(), cleared: () => cleared,
    assertIsolated: () => assert.deepEqual(violations, []),
  };
}

/** Plant what the retired telemetry and stock failover extensions kept under a Pi agent directory. */
export async function plantDecoys(home: string): Promise<string[]> {
  const agent = join(home, '.pi', 'agent');
  const failover = JSON.stringify({ usageByProvider: { anthropic: { fiveHour: { usedPercent: 13.37 }, observedAt: Date.now() } } });
  const auth = JSON.stringify({ anthropic: { type: 'oauth', access: 'decoy-access-token', refresh: 'decoy-refresh-token' } });
  await fsp.mkdir(agent, { recursive: true, mode: 0o700 });
  await fsp.mkdir(join(home, '.shachar'), { recursive: true, mode: 0o700 });
  const paths = [
    join(agent, 'provider-failover-state.json'), join(agent, 'auth.json'), join(agent, 'auth.json.lock'),
    join(home, '.shachar', 'provider-failover-state.json'), join(home, '.shachar', 'auth.json'),
  ];
  for (const path of paths) await fsp.writeFile(path, path.includes('failover') ? failover : auth, { mode: 0o600 });
  return paths;
}

export const isDecoyPath = (path: string) => /auth\.json|provider-failover-state|[\\/]\.pi[\\/]/.test(path);

export type Traps = { opens: string[]; blocked: string[]; restore: () => void };

/** Record every path-taking fs open and refuse any subprocess, network or fetch use. */
export function installTraps(): Traps {
  const opens: string[] = [], blocked: string[] = [], restores: (() => void)[] = [];
  const observe = (target: any, name: string) => {
    const original = target[name];
    const m = mock.method(target, name, function (this: unknown, ...args: any[]) {
      if (typeof args[0] === 'string' || args[0] instanceof URL || Buffer.isBuffer(args[0])) opens.push(String(args[0]));
      return original.apply(this, args);
    });
    restores.push(() => m.mock.restore());
  };
  const refuse = (target: any, name: string, label = name) => {
    if (typeof target[name] !== 'function') return;
    const m = mock.method(target, name, () => { blocked.push(label); throw new Error(`blocked ${label}`); });
    restores.push(() => m.mock.restore());
  };
  for (const name of ['open', 'openSync', 'readFile', 'readFileSync', 'createReadStream', 'opendir', 'opendirSync', 'readdir', 'readdirSync']) observe(fs, name);
  for (const name of ['open', 'readFile', 'opendir', 'readdir']) observe(fsp, name);
  for (const name of ['spawn', 'spawnSync', 'exec', 'execSync', 'execFile', 'execFileSync', 'fork']) refuse(childProcess, name, `child_process.${name}`);
  for (const name of ['request', 'get']) { refuse(http, name, `http.${name}`); refuse(https, name, `https.${name}`); }
  for (const name of ['connect', 'createConnection']) refuse(net, name, `net.${name}`);
  refuse(globalThis, 'fetch');
  syncBuiltinESMExports();
  return { opens, blocked, restore: () => { for (const r of restores.reverse()) r(); syncBuiltinESMExports(); } };
}
