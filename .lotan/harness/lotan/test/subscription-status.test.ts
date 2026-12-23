import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { mkdtemp, rename, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { SNAPSHOT_ABSENT } from '../src/read-snapshot.ts';
import { renderUsage } from '../src/render-usage.ts';
import { decodeSnapshot } from '../src/snapshot.ts';
import { registerUsageStatus } from '../src/subscription-status.ts';
import { installTraps, isDecoyPath, makeSession, makeUI, plantDecoys, tick, until } from './usage-harness.ts';

const fixtureBytes = readFileSync(new URL('../../../../internal/usage/testdata/snapshot-v1.json', import.meta.url));
const snapshot = decodeSnapshot(fixtureBytes, 1760000600000)!;
const session = makeSession;

// @spec-ref: openspec/specs/lotan/harness/spec.md#Interactive Lotan usage status
test('independent sessions resample selection and dispose their own status', async () => {
  const a = session(async () => snapshot), b = session(async () => snapshot);
  a.emit('session_start'); b.emit('session_start'); await tick();
  a.emit('model_select', { model: { provider: 'openai-codex-2', id: 'same' } }); await tick();
  assert.match(a.updates.at(-1)!, /^\*O:/);
  assert.match(b.updates.at(-1)!, /^\*A:/);
  a.ctx.model.provider = 'unknown'; a.emit('turn_start'); await tick();
  assert.doesNotMatch(a.updates.at(-1)!, /\*/);
  a.emit('session_shutdown');
  assert.equal(a.updates.at(-1), undefined); assert.ok(a.cleared());
  assert.match(b.updates.at(-1)!, /^\*A:/);
  a.assertIsolated(); b.assertIsolated();
});

test('coalesces reads and discards late results across a context switch', async () => {
  const resolvers: ((value: typeof snapshot | null) => void)[] = [];
  const s = session(() => new Promise(resolve => resolvers.push(resolve)));
  s.emit('session_start');
  s.emit('model_select', { model: { provider: 'openai-codex-2' } });
  assert.equal(resolvers.length, 1);
  const nextUpdates: (string | undefined)[] = [];
  const next = { hasUI: true, model: { provider: 'openai-codex' }, ui: makeUI(nextUpdates, s.violations) };
  s.emit('session_switch', {}, next);
  resolvers.shift()!(snapshot); await tick();
  assert.deepEqual(nextUpdates, []);
  assert.equal(resolvers.length, 1);
  resolvers.shift()!(null); await tick();
  assert.deepEqual(nextUpdates, ['usage unavailable']);
  s.fallback(); assert.equal(resolvers.length, 1);
  s.emit('session_shutdown'); resolvers.shift()!(snapshot); await tick();
  assert.deepEqual(nextUpdates, ['usage unavailable', undefined]);
  s.assertIsolated();
});

test('noninteractive children never read', async () => {
  let reads = 0;
  const s = session(async () => { reads++; return snapshot; });
  s.emit('session_start', {}, { hasUI: false });
  s.emit('turn_start', {}, { hasUI: false }); await tick();
  assert.equal(reads, 0);
});

test('an aged reading never displays fresh once the fake clock passes its bound', async () => {
  let reads = 0;
  const s = session(async now => { reads++; return decodeSnapshot(fixtureBytes, now); });
  s.emit('session_start'); await tick();
  assert.match(s.updates.at(-1)!, /^\*A:[^ ~]+ /);
  assert.match(s.updates.at(-1)!, / O:[^ ~]+(?: |$)/);
  // Time passing alone neither refreshes nor reads; only the fallback timer does.
  s.clock.now = 1759999940000 + 900001; await tick();
  assert.equal(reads, 1);
  s.fallback(); await tick();
  assert.equal(reads, 2);
  assert.match(s.updates.at(-1)!, /\*A:[^ ]+~ /);
  assert.match(s.updates.at(-1)!, / O:[^ ~]+(?: |$)/);
  s.clock.now = 1759999970000 + 900001;
  s.fallback(); await tick();
  assert.match(s.updates.at(-1)!, /\*A:[^ ]+~ /);
  assert.match(s.updates.at(-1)!, / O:[^ ]+~(?: |$)/);
  // A clock before the producer's publication is not a valid reading at all.
  s.clock.now = 1759999999999;
  s.fallback(); await tick();
  assert.equal(s.updates.at(-1), 'usage unavailable');
  s.assertIsolated();
});

test('the fallback refresh observes atomic snapshot replacement between prompts without HTTP, auth or runner use', async () => {
  const home = await mkdtemp(join(tmpdir(), 'lotan-replace-'));
  const saved = process.env.HOME;
  process.env.HOME = home;
  const replace = async (body: string) => {
    await writeFile(join(home, '.lotan', 'next.tmp'), body, { mode: 0o600 });
    await rename(join(home, '.lotan', 'next.tmp'), join(home, '.lotan', 'usage.json'));
  };
  const edited = JSON.parse(fixtureBytes.toString('utf8'));
  edited.rotations[0].members[0].fiveHour.usedPercent = 77.5;
  const [bodyA, bodyB] = [fixtureBytes.toString('utf8'), JSON.stringify(edited)];
  const now = 1760000600000;
  const expected = (body: string) => renderUsage(decodeSnapshot(Buffer.from(body), now), 'anthropic', now);
  assert.notEqual(expected(bodyA), expected(bodyB));
  let traps: ReturnType<typeof installTraps> | undefined;
  try {
    const decoys = await plantDecoys(home);
    traps = installTraps();
    await replace(bodyA);
    const s = session();
    s.emit('session_start'); await until(() => s.updates.length === 1);
    assert.equal(s.updates.at(-1), expected(bodyA));
    // Replacement between prompts: nothing happens until the 60s fallback fires.
    await replace(bodyB); await tick();
    assert.equal(s.updates.length, 1);
    for (const [i, body] of [bodyB, bodyA, bodyB, bodyA, bodyB, bodyA].entries()) {
      if (i > 0) await replace(body);
      const seen = s.updates.length;
      s.fallback(); await until(() => s.updates.length === seen + 1);
      assert.equal(s.updates.at(-1), expected(body), `replacement ${i}`);
    }
    // A corrupt replacement is unavailable, and the next valid one recovers.
    await replace('{bad');
    s.fallback(); await until(() => s.updates.at(-1) === 'usage unavailable');
    await replace(bodyB);
    s.fallback(); await until(() => s.updates.at(-1) === expected(bodyB));
    s.emit('session_shutdown');
    assert.equal(s.updates.at(-1), undefined);
    assert.ok(traps.opens.some(p => p.endsWith('/usage.json')), 'the trap must see the snapshot opened');
    assert.equal(decoys.filter(p => traps!.opens.includes(p)).length, 0);
    assert.deepEqual(traps.opens.filter(isDecoyPath), []);
    assert.deepEqual(traps.blocked, []);
    s.assertIsolated();
  } finally {
    traps?.restore();
    if (saved === undefined) delete process.env.HOME; else process.env.HOME = saved;
    await rm(home, { recursive: true, force: true });
  }
});

test('every lifecycle event touches only the lotan status slot', async () => {
  const s = session(async () => snapshot);
  s.emit('session_start'); await tick();
  s.emit('model_select', { model: { provider: 'openai-codex' } }); await tick();
  s.emit('before_agent_start'); await tick();
  s.emit('turn_start'); await tick();
  s.fallback(); await tick();
  const updates: (string | undefined)[] = [];
  s.emit('session_switch', {}, { hasUI: true, model: { provider: 'anthropic' }, ui: makeUI(updates, s.violations) }); await tick();
  s.emit('session_shutdown');
  assert.ok(s.updates.length >= 5 && updates.length >= 2);
  s.assertIsolated();
  // The spies are live: a stray setter call is recorded as a violation.
  (s.ctx.ui as any).setFooter(() => {});
  assert.deepEqual(s.violations, ['setFooter(1 args)']);
});

test('an absent snapshot hides the slot and is re-evaluated at every refresh', async () => {
  const reads: (typeof snapshot | null | typeof SNAPSHOT_ABSENT | 'throw')[] = [SNAPSHOT_ABSENT];
  const s = session(async () => {
    const next = reads.shift();
    if (next === 'throw') throw new Error('boom');
    return next ?? null;
  });
  s.emit('session_start'); await tick();
  assert.equal(s.updates.length, 1);
  assert.equal(s.updates[0], undefined);
  reads.push(snapshot); s.fallback(); await tick();
  assert.match(s.updates.at(-1)!, /^\*A:[^ ~]+ /);
  reads.push(SNAPSHOT_ABSENT); s.emit('turn_start'); await tick();
  assert.equal(s.updates.length, 3);
  assert.equal(s.updates.at(-1), undefined);
  reads.push(null); s.fallback(); await tick();
  assert.equal(s.updates.at(-1), 'usage unavailable');
  reads.push(SNAPSHOT_ABSENT); s.fallback(); await tick();
  assert.equal(s.updates.at(-1), undefined);
  reads.push('throw'); s.fallback(); await tick();
  assert.equal(s.updates.at(-1), 'usage unavailable');
  assert.deepEqual(s.updates.map(u => u === undefined ? 'hidden' : u.startsWith('*') ? 'rows' : u), ['hidden', 'rows', 'hidden', 'usage unavailable', 'hidden', 'usage unavailable']);
  s.assertIsolated();
});

test('an absent read that resolves after a context switch is discarded', async () => {
  const resolvers: ((value: typeof SNAPSHOT_ABSENT) => void)[] = [];
  const s = session(() => new Promise(resolve => resolvers.push(resolve as never)));
  s.emit('session_start');
  const nextUpdates: (string | undefined)[] = [];
  s.emit('session_switch', {}, { hasUI: true, model: { provider: 'openai-codex' }, ui: makeUI(nextUpdates, s.violations) });
  resolvers.shift()!(SNAPSHOT_ABSENT); await tick();
  assert.deepEqual(nextUpdates, []);
  resolvers.shift()!(SNAPSHOT_ABSENT); await tick();
  assert.deepEqual(nextUpdates, [undefined]);
  s.assertIsolated();
});

test('a latched google-ai-ultra pane running Claude marks the agy Gemini row from its journal', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'lotan-status-journal-'));
  try {
    const journal = join(dir, 'journal.jsonl');
    await writeFile(journal, JSON.stringify({ event: 'run.spawned', data: { provider: 'google-ai-ultra', agy_fallback: true, spawn: 's1' } }) + '\n');
    const wire = JSON.parse(fixtureBytes.toString());
    wire.antigravity = { sampledAtMs: 1760000600000, buckets: { 'gemini-5h': { remainingFraction: 0.7, resetAtMs: 1760000600000 + 3600000 } } };
    const handlers = new Map<string, (event: any, ctx: any) => unknown>();
    const updates: (string | undefined)[] = [];
    registerUsageStatus({ on: (name, fn) => handlers.set(name, fn) }, {
      read: async now => decodeSnapshot(Buffer.from(JSON.stringify(wire)), now),
      readFallback: async () => ({ active: false, state: null }),
      env: { LOTAN_JOURNAL: journal, LOTAN_SPAWN: 's1' },
      now: () => 1760000600000,
      interval: () => ({ unref() {} }),
      clear: () => {},
    });
    handlers.get('session_start')!({}, { hasUI: true, model: { provider: 'anthropic' }, ui: { setStatus: (_key: string, value: string | undefined) => updates.push(value) } });
    await until(() => updates.length > 0);
    assert.match(updates.at(-1)!, / \*G\(agy\):30%?@1h\/-/);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
});
