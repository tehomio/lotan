import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { decodeSnapshot, isAgyGeminiAvailable, isAnthropicAvailable } from '../src/snapshot.ts';
import { SNAPSHOT_ABSENT } from '../src/read-snapshot.ts';

const vectors = JSON.parse(readFileSync(new URL('../../../../internal/usage/testdata/snapshot-v1-vectors.json', import.meta.url), 'utf8')) as {
  documents: { name: string; raw: string; nowMs: number; accept: boolean }[];
  freshness: { name: string; nowMs: number; staleAfterMs: number; statuses: Record<string, string[]> }[];
};

test('producer raw document vectors', async t => {
  for (const vector of vectors.documents) await t.test(vector.name, () => {
    assert.equal(decodeSnapshot(Buffer.from(vector.raw), vector.nowMs) !== null, vector.accept);
  });
});

test('freshness is never renewed by reading', () => {
  const canonical = vectors.documents.find(v => v.name === 'canonical')!;
  for (const vector of vectors.freshness.filter(v => v.staleAfterMs === 900000 || v.staleAfterMs === 3600000)) {
    const snapshot = decodeSnapshot(Buffer.from(canonical.raw), vector.nowMs)!;
    for (const rotation of snapshot.rotations) assert.deepEqual(rotation.members.map(m => m.status), vector.statuses[rotation.provider], vector.name);
  }
});

test('oversized and invalid UTF-8 are unavailable', () => {
  assert.equal(decodeSnapshot(Buffer.alloc(65537), Date.now()), null);
  assert.equal(decodeSnapshot(Buffer.from([0xff]), Date.now()), null);
});

test('wire objects never stand in for numeric tokens', async t => {
  const canonical = vectors.documents.find(v => v.name === 'canonical')!;
  assert.ok(decodeSnapshot(Buffer.from(canonical.raw), canonical.nowMs));
  const fields: [string, string][] = [
    ['version', '1'], ['publishedAtMs', '1760000000000'], ['freshForMs', '900000'],
    ['sampledAtMs', '1759999940000'], ['usedPercent', '42.5'], ['resetsAtMs', '1760010800000'],
  ];
  const stand = ['{"number":"42"}', '{}'];
  for (const [key, value] of fields) for (const object of stand) await t.test(`${key} as ${object}`, () => {
    const token = `"${key}":${value}`;
    assert.ok(canonical.raw.includes(token), token);
    assert.equal(decodeSnapshot(Buffer.from(canonical.raw.replace(token, `"${key}":${object}`)), canonical.nowMs), null);
  });
});

test('isAgyGeminiAvailable enforces fresh gemini-5h/weekly above 0.05 remainingFraction regardless of 3p buckets', () => {
  const canonical = JSON.parse(vectors.documents.find(v => v.name === 'canonical')!.raw);
  const now = 1760000600000;
  const encode = (agy: unknown) => {
    const doc = structuredClone(canonical);
    if (agy !== undefined) doc.antigravity = agy;
    return decodeSnapshot(Buffer.from(JSON.stringify(doc)), now);
  };
  const healthy = encode({
    sampledAtMs: now - 1000,
    buckets: {
      'gemini-5h': { remainingFraction: 0.0501, resetAtMs: now + 60000 },
      'gemini-weekly': { remainingFraction: 0.5, resetAtMs: now + 60000 },
      '3p-5h': { remainingFraction: 0, resetAtMs: now + 60000 },
    },
  })!;
  assert.equal(healthy.antigravity?.['gemini-5h']?.remainingFraction, 0.0501);
  assert.equal(isAgyGeminiAvailable(healthy), true);

  const atFloor = encode({
    sampledAtMs: now - 1000,
    buckets: {
      'gemini-5h': { remainingFraction: 0.05, resetAtMs: now + 60000 },
      'gemini-weekly': { remainingFraction: 0.9, resetAtMs: now + 60000 },
    },
  });
  assert.equal(isAgyGeminiAvailable(atFloor), false);
});

test('isAgyGeminiAvailable fails closed when snapshot or either Gemini window is absent or stale', () => {
  const canonical = JSON.parse(vectors.documents.find(v => v.name === 'canonical')!.raw);
  const now = 1760000600000;
  const encode = (agy: unknown) => {
    const doc = structuredClone(canonical);
    if (agy !== undefined) doc.antigravity = agy;
    return decodeSnapshot(Buffer.from(JSON.stringify(doc)), now);
  };
  assert.equal(isAgyGeminiAvailable(null), false);
  assert.equal(isAgyGeminiAvailable(SNAPSHOT_ABSENT), false);
  assert.equal(isAgyGeminiAvailable(encode(undefined)), false);
  assert.equal(isAgyGeminiAvailable(encode({
    sampledAtMs: now - 1000,
    buckets: { 'gemini-5h': { remainingFraction: 0.9, resetAtMs: now + 60000 } },
  })), false);
  assert.equal(isAgyGeminiAvailable(encode({
    sampledAtMs: now - 900001,
    buckets: {
      'gemini-5h': { remainingFraction: 0.9, resetAtMs: now + 60000 },
      'gemini-weekly': { remainingFraction: 0.9, resetAtMs: now + 60000 },
    },
  })), false);
  assert.equal(isAgyGeminiAvailable(encode({
    sampledAtMs: now - 1000,
    buckets: {
      'gemini-5h': { remainingFraction: 0.9, resetAtMs: now },
      'gemini-weekly': { remainingFraction: 0.9, resetAtMs: now + 60000 },
    },
  })), false);
});

test('isAnthropicAvailable needs a fresh anthropic member with every present window below 95% used', () => {
  const canonical = JSON.parse(vectors.documents.find(v => v.name === 'canonical')!.raw);
  const now = 1760000600000;
  const encode = (fiveHour: number | undefined, sevenDay: number, at = now) => {
    const doc = structuredClone(canonical);
    const member = doc.rotations[0].members[0];
    if (fiveHour === undefined) delete member.fiveHour;
    else member.fiveHour.usedPercent = fiveHour;
    member.sevenDay.usedPercent = sevenDay;
    return decodeSnapshot(Buffer.from(JSON.stringify(doc)), at);
  };
  assert.equal(isAnthropicAvailable(encode(94.99, 17)), true);
  assert.equal(isAnthropicAvailable(encode(undefined, 94)), true);
  assert.equal(isAnthropicAvailable(encode(95, 17)), false);
  assert.equal(isAnthropicAvailable(encode(42.5, 95)), false);
  // The same healthy member read after freshForMs is stale; the other members are stale and unavailable.
  assert.equal(isAnthropicAvailable(encode(10, 10, now + 900000)), false);
  assert.equal(isAnthropicAvailable(null), false);
  assert.equal(isAnthropicAvailable(SNAPSHOT_ABSENT), false);
});
