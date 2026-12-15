import assert from 'node:assert/strict';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { homedir, tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { readFileSync } from 'node:fs';
import { installTraps, isDecoyPath, makeSession, plantDecoys, until } from './usage-harness.ts';

const fixtureText = readFileSync(new URL('../../../../internal/usage/testdata/snapshot-v1.json', import.meta.url), 'utf8');

// A membership the decoder refuses: two anthropic members with one account id.
const duplicateMember = (() => {
  const doc = JSON.parse(fixtureText);
  doc.rotations[0].members[1].accountId = doc.rotations[0].members[0].accountId;
  return JSON.stringify(doc);
})();

const UNAVAILABLE = 'usage unavailable';
// An absent snapshot hides the footer; a present but unusable one says usage unavailable.
const cases: [string, string | undefined, string | undefined][] = [
  ['absent snapshot', undefined, undefined],
  ['undecodable snapshot', '{}', UNAVAILABLE],
  ['membership-rejected snapshot', duplicateMember, UNAVAILABLE],
];

async function withFakeHome(run: (home: string, decoys: string[]) => Promise<void>): Promise<void> {
  const home = await mkdtemp(join(tmpdir(), 'lotan-usage-'));
  const saved = { HOME: process.env.HOME, PI: process.env.PI_CODING_AGENT_DIR };
  process.env.HOME = home;
  process.env.PI_CODING_AGENT_DIR = join(home, '.pi', 'agent');
  try {
    assert.equal(homedir(), home);
    await run(home, await plantDecoys(home));
  } finally {
    if (saved.HOME === undefined) delete process.env.HOME; else process.env.HOME = saved.HOME;
    if (saved.PI === undefined) delete process.env.PI_CODING_AGENT_DIR; else process.env.PI_CODING_AGENT_DIR = saved.PI;
    await rm(home, { recursive: true, force: true });
  }
}

for (const [name, body, shown] of cases) {
  test(`${name} shows ${shown ?? 'a hidden footer'} and never opens a failover cache or auth store`, async () => {
    await withFakeHome(async (home, decoys) => {
      assert.equal(decoys.length, 5);
      if (body !== undefined) await writeFile(join(home, '.shachar', 'usage.json'), body, { mode: 0o600 });
      const traps = installTraps();
      try {
        const s = makeSession();
        s.emit('session_start'); await until(() => s.updates.length > 0);
        s.emit('turn_start'); await until(() => s.updates.length > 1);
        s.fallback(); await until(() => s.updates.length > 2);
        assert.deepEqual([...new Set(s.updates)], [shown]);
        s.emit('session_shutdown');
        assert.ok(traps.opens.some(p => p.includes('.shachar')), 'the trap must see the snapshot path opened');
        assert.deepEqual(traps.opens.filter(isDecoyPath), []);
        assert.deepEqual(traps.blocked, []);
        s.assertIsolated();
      } finally { traps.restore(); }
    });
  });
}

test('a valid snapshot still renders through the same trapped path', async () => {
  await withFakeHome(async (home) => {
    await writeFile(join(home, '.shachar', 'usage.json'), fixtureText, { mode: 0o600 });
    const traps = installTraps();
    try {
      const s = makeSession();
      s.emit('session_start'); await until(() => s.updates.length > 0);
      assert.match(s.updates.at(-1)!, /^\*A:43@/);
      assert.ok(traps.opens.some(p => p.endsWith('/usage.json')), 'the positive control must open the snapshot');
      assert.deepEqual(traps.opens.filter(isDecoyPath), []);
      assert.deepEqual(traps.blocked, []);
      s.assertIsolated();
    } finally { traps.restore(); }
  });
});
