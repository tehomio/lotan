import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { decodeSnapshot } from '../src/snapshot.ts';
import { renderUsage } from '../src/render-usage.ts';

const bytes = readFileSync(new URL('../../../../internal/usage/testdata/snapshot-v1.json', import.meta.url));
const now = 1760000600000;
const snapshot = decodeSnapshot(bytes, now)!;

test('exact selection promotes the active family and uses leftover space for other accounts', () => {
  const line = renderUsage(snapshot, 'openai-codex-2', now);
  assert.match(line, /^\*O:/);
  assert.match(line, / A:/);
  assert.match(line, /A\/anthropic-2:/);
  assert.ok(line.length <= 80);
});

test('missing, unknown and ambiguous selectors never promote', () => {
  assert.equal(renderUsage(null, 'anthropic', now), 'usage unavailable');
  assert.doesNotMatch(renderUsage(snapshot, undefined, now), /\*/);
  assert.doesNotMatch(renderUsage(snapshot, 'claude-sonnet-4', now), /\*/);
  const ambiguous = structuredClone(snapshot);
  ambiguous.rotations[1].members[0].piProvider = 'anthropic';
  assert.doesNotMatch(renderUsage(ambiguous, 'anthropic', now), /\*/);
});

test('reset countdown distinguishes future from due, including extreme timestamps', () => {
  const input = structuredClone(snapshot);
  const window = input.rotations[0].members[0].fiveHour!;
  window.resetsAtMs = now + 1;
  assert.match(renderUsage(input, undefined, now), /@1m/);
  window.resetsAtMs = now;
  assert.match(renderUsage(input, undefined, now), /@0m/);
  window.resetsAtMs = now - 1;
  assert.match(renderUsage(input, undefined, now), /@0m/);
  window.resetsAtMs = Number.MAX_SAFE_INTEGER;
  assert.doesNotThrow(() => renderUsage(input, undefined, now));
});

test('native windows retain individual staleness, missing and unscheduled states', () => {
  const wire = JSON.parse(bytes.toString());
  wire.antigravity = { sampledAtMs: now, buckets: {
    'gemini-5h': { remainingFraction: 1, resetAtMs: 0 },
    '3p-weekly': { remainingFraction: 0.05, resetAtMs: now },
  } };
  const selector = 'openai-codex-2';
  const piOnly = renderUsage(snapshot, selector, now);
  const render = () => renderUsage(decodeSnapshot(Buffer.from(JSON.stringify(wire)), now), selector, now);
  assert.match(render(), /G:0%?\/- C:-\/95%?@0m~/);
  wire.antigravity.buckets['3p-weekly'].remainingFraction = -100;
  assert.equal(render(), piOnly);
});

test('four families with fractional windows and multiple members fit without hiding native quotas', () => {
  const input = structuredClone(snapshot);
  for (const rotation of input.rotations) {
    rotation.members[0].status = 'stale';
    rotation.members[0].fiveHour = { usedPercent: 45.67, resetsAtMs: now + 3 * 3600000 + 60000, nominalReset: false };
    rotation.members[0].sevenDay = { usedPercent: 67.89, resetsAtMs: now + 5 * 86400000 + 3600000, nominalReset: false };
  }
  input.antigravity = {
    'gemini-5h': { usedPercent: 20.25, resetAtMs: now + 2 * 3600000 + 60000, stale: true },
    'gemini-weekly': { usedPercent: 30.33, resetAtMs: now + 4 * 86400000 + 3600000, stale: false },
    '3p-5h': { usedPercent: 40.45, resetAtMs: now + 3600000 + 60000, stale: false },
    '3p-weekly': { usedPercent: 50.56, resetAtMs: now + 6 * 86400000 + 3600000, stale: true },
  };
  const line = renderUsage(input, 'anthropic', now);
  assert.ok(line.length <= 80, `width ${line.length}: ${line}`);
  assert.match(line, /^\*A:46@4h\/68@6d~/);
  assert.match(line, / O:46@4h\/68@6d~/);
  assert.match(line, / G:20@3h~\/30@5d/);
  assert.match(line, / C:40@2h\/51@7d~/);
});

test('a google-ai-ultra session marks the native Gemini row and no Pi member', () => {
  const wire = JSON.parse(bytes.toString());
  wire.antigravity = { sampledAtMs: now, buckets: {
    'gemini-5h': { remainingFraction: 0.7, resetAtMs: now + 3600000 },
    'gemini-weekly': { remainingFraction: 0.6, resetAtMs: now + 86400000 },
  } };
  const input = decodeSnapshot(Buffer.from(JSON.stringify(wire)), now);
  const line = renderUsage(input, 'google-ai-ultra', now);
  assert.match(line, /(^| )\*G:30%?@1h\/40%?@1d/);
  assert.equal(line.match(/\*/g)?.length, 1);
  assert.doesNotMatch(renderUsage(input, 'openai-codex-2', now), /\*G:/);
});

test('during the agy fallback the Gemini row reads G(agy), marked only for a latched google-ai-ultra pane, within 80 columns', () => {
  const input = structuredClone(snapshot);
  for (const rotation of input.rotations) {
    rotation.members[0].fiveHour = { usedPercent: 45.67, resetsAtMs: now + 3 * 3600000 + 60000, nominalReset: false };
    rotation.members[0].sevenDay = { usedPercent: 67.89, resetsAtMs: now + 5 * 86400000 + 3600000, nominalReset: false };
  }
  input.antigravity = {
    'gemini-5h': { usedPercent: 20.25, resetAtMs: now + 2 * 3600000 + 60000, stale: false },
    'gemini-weekly': { usedPercent: 30.33, resetAtMs: now + 4 * 86400000 + 3600000, stale: false },
    '3p-5h': { usedPercent: 40.45, resetAtMs: now + 3600000 + 60000, stale: false },
    '3p-weekly': { usedPercent: 50.56, resetAtMs: now + 6 * 86400000 + 3600000, stale: false },
  };
  // A latched google-ai-ultra pane runs Claude: the live selector is an anthropic member.
  const latched = renderUsage(input, 'anthropic', now, { agyFallback: true, logicalProvider: 'google-ai-ultra' });
  assert.ok(latched.length <= 80, `width ${latched.length}: ${latched}`);
  assert.match(latched, / \*G\(agy\):20@3h\/30@5d/);
  assert.match(latched, / C:40@2h\/51@7d/);
  const anthropicPane = renderUsage(input, 'anthropic', now, { agyFallback: true, logicalProvider: 'anthropic' });
  assert.match(anthropicPane, / G\(agy\):/);
  assert.doesNotMatch(anthropicPane, /\*G/);
  assert.doesNotMatch(renderUsage(input, 'anthropic', now, { agyFallback: false, logicalProvider: 'google-ai-ultra' }), /agy|\*G/);
});
