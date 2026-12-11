// The snapshot is untrusted. Keep the numeric spelling until validation so
// integer fields cannot silently accept fractions or exponent notation.
// Only the parser can construct one, so a wire object can never impersonate a number.
class NumberToken { readonly text: string; constructor(text: string) { this.text = text; } }
type Value = null | boolean | string | NumberToken | Value[] | { [key: string]: Value };
type ObjectValue = { [key: string]: Value };

function parse(raw: string): Value {
  let i = 0;
  const whitespace = () => { while (/[\x20\t\r\n]/.test(raw[i] ?? '') && i < raw.length) i++; };
  function string(): string {
    const start = i++;
    while (i < raw.length) {
      const c = raw[i++];
      if (c === '"') return JSON.parse(raw.slice(start, i)) as string;
      if (c === '\\') i++;
    }
    throw Error('invalid');
  }
  function value(depth: number): Value {
    if (depth > 8) throw Error('invalid');
    whitespace();
    const c = raw[i];
    if (c === '"') return string();
    if (c === '{') {
      i++; whitespace();
      const obj: ObjectValue = Object.create(null) as ObjectValue;
      if (raw[i] === '}') { i++; return obj; }
      for (;;) {
        whitespace(); if (raw[i] !== '"') throw Error('invalid');
        const key = string(); whitespace();
        if (Object.hasOwn(obj, key) || raw[i++] !== ':') throw Error('invalid');
        obj[key] = value(depth + 1); whitespace();
        const end = raw[i++];
        if (end === '}') return obj;
        if (end !== ',') throw Error('invalid');
      }
    }
    if (c === '[') {
      i++; whitespace(); const arr: Value[] = [];
      if (raw[i] === ']') { i++; return arr; }
      for (;;) {
        arr.push(value(depth + 1)); whitespace();
        const end = raw[i++];
        if (end === ']') return arr;
        if (end !== ',') throw Error('invalid');
      }
    }
    for (const [word, result] of [['true', true], ['false', false], ['null', null]] as const) {
      if (raw.startsWith(word, i)) { i += word.length; return result; }
    }
    const match = /^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?/.exec(raw.slice(i));
    if (!match) throw Error('invalid');
    i += match[0].length;
    return new NumberToken(match[0]);
  }
  const result = value(0); whitespace();
  if (i !== raw.length) throw Error('invalid');
  return result;
}

function object(v: Value, required: string[], optional: string[] = []): ObjectValue {
  if (v === null || typeof v !== 'object' || Array.isArray(v) || v instanceof NumberToken) throw Error('invalid');
  if (required.some(k => !Object.hasOwn(v, k)) || Object.keys(v).some(k => !required.includes(k) && !optional.includes(k))) throw Error('invalid');
  return v;
}
function number(v: Value): number {
  if (!(v instanceof NumberToken)) throw Error('invalid');
  const n = Number(v.text);
  if (!Number.isFinite(n)) throw Error('invalid');
  return n;
}
function integer(v: Value): number {
  const n = number(v);
  if (!Number.isSafeInteger(n) || !/^(0|[1-9][0-9]*)$/.test((v as NumberToken).text)) throw Error('invalid');
  return n;
}
function label(v: Value): string {
  if (typeof v !== 'string' || !/^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$/.test(v)) throw Error('invalid');
  return v;
}
export type Window = { usedPercent: number; resetsAtMs: number; nominalReset: boolean };
export type Member = { accountId: string; piProvider: string; status: 'fresh' | 'stale' | 'unavailable'; sampledAtMs: number | null; fiveHour?: Window; sevenDay?: Window };
const AGY_BUCKETS = ['gemini-5h', 'gemini-weekly', '3p-5h', '3p-weekly'] as const;
type AgyBucket = typeof AGY_BUCKETS[number];
export type AgyWindow = { usedPercent: number; remainingFraction?: number; resetAtMs: number; stale: boolean };
export type Snapshot = {
  publishedAtMs: number;
  freshForMs: number;
  rotations: { provider: string; members: Member[] }[];
  antigravity?: Partial<Record<AgyBucket, AgyWindow>>;
};

const MIN_AGY_GEMINI_REMAINING = 0.05;

/** True when both Antigravity Gemini windows are present, fresh, and above the 5% floor. */
export function isAgyGeminiAvailable(snapshot: Snapshot | null | symbol | undefined): boolean {
  if (!snapshot || typeof snapshot !== 'object') return false;
  const fiveHour = snapshot.antigravity?.['gemini-5h'];
  const weekly = snapshot.antigravity?.['gemini-weekly'];
  return (
    fiveHour !== undefined &&
    weekly !== undefined &&
    !fiveHour.stale &&
    !weekly.stale &&
    typeof fiveHour.remainingFraction === 'number' &&
    Number.isFinite(fiveHour.remainingFraction) &&
    fiveHour.remainingFraction > MIN_AGY_GEMINI_REMAINING &&
    typeof weekly.remainingFraction === 'number' &&
    Number.isFinite(weekly.remainingFraction) &&
    weekly.remainingFraction > MIN_AGY_GEMINI_REMAINING
  );
}

const MAX_ANTHROPIC_USED_PERCENT = 95;

/** True when rotations[0] (anthropic) has a fresh member whose present 5h/7d windows are all below 95% used. */
export function isAnthropicAvailable(snapshot: Snapshot | null | symbol | undefined): boolean {
  if (!snapshot || typeof snapshot !== 'object') return false;
  const rotation = snapshot.rotations[0];
  if (rotation?.provider !== 'anthropic') return false;
  return rotation.members.some(m =>
    m.status === 'fresh' &&
    (m.fiveHour !== undefined || m.sevenDay !== undefined) &&
    [m.fiveHour, m.sevenDay].every(w => w === undefined || w.usedPercent < MAX_ANTHROPIC_USED_PERCENT));
}

/** Headroom of one provider as read from a snapshot. `usedPercent` is 100 when it is not available. */
export type ProviderHeadroom = { available: boolean; usedPercent: number };

const GOOGLE_AI_ULTRA = 'google-ai-ultra';
const UNAVAILABLE: ProviderHeadroom = { available: false, usedPercent: 100 };

/**
 * Whether `provider` can take work and how used it is. `google-ai-ultra` reads the antigravity Gemini
 * buckets (both fresh with more than 5% remaining; used is the larger of the two). Any other provider
 * reads its rotation: available iff a fresh member has a present window and every present window is
 * below 95%; used is the lowest member's larger window.
 */
export function providerHeadroom(snapshot: Snapshot | null | symbol | undefined, provider: string): ProviderHeadroom {
  if (!snapshot || typeof snapshot !== 'object') return UNAVAILABLE;
  if (provider === GOOGLE_AI_ULTRA) {
    if (!isAgyGeminiAvailable(snapshot)) return UNAVAILABLE;
    const fiveHour = snapshot.antigravity!['gemini-5h']!, weekly = snapshot.antigravity!['gemini-weekly']!;
    return { available: true, usedPercent: Math.max(fiveHour.usedPercent, weekly.usedPercent) };
  }
  const rotation = snapshot.rotations.find(r => r.provider === provider);
  if (!rotation) return UNAVAILABLE;
  const used = rotation.members.flatMap(m => {
    if (m.status !== 'fresh') return [];
    const windows = [m.fiveHour, m.sevenDay].filter((w): w is Window => w !== undefined);
    if (windows.length === 0 || windows.some(w => w.usedPercent >= MAX_ANTHROPIC_USED_PERCENT)) return [];
    return [Math.max(m.fiveHour?.usedPercent ?? 0, m.sevenDay?.usedPercent ?? 0)];
  });
  return used.length ? { available: true, usedPercent: Math.min(...used) } : UNAVAILABLE;
}

// An older or unusable optional agy section must not take down the Pi rows.
function agyWindows(value: Value, now: number, fresh: number): Snapshot['antigravity'] {
  try {
    const section = object(value, ['sampledAtMs', 'buckets']);
    const sampled = integer(section.sampledAtMs);
    if (sampled === 0 || sampled > now) return undefined;
    const buckets = object(section.buckets, [], [...AGY_BUCKETS]);
    const result: Snapshot['antigravity'] = {};
    for (const id of AGY_BUCKETS) {
      if (!Object.hasOwn(buckets, id)) continue;
      const row = object(buckets[id], ['remainingFraction', 'resetAtMs']);
      const remaining = number(row.remainingFraction), reset = integer(row.resetAtMs);
      if (remaining < 0 || remaining > 1 || (reset === 0 && remaining !== 1)) return undefined;
      result[id] = { usedPercent: (1 - remaining) * 100, remainingFraction: remaining, resetAtMs: reset, stale: now - sampled > fresh || (reset !== 0 && reset <= now) };
    }
    return Object.keys(result).length ? result : undefined;
  } catch {
    return undefined;
  }
}

function window(v: Value, sampled: number, span: number): Window {
  const o = object(v, ['usedPercent', 'resetsAtMs', 'nominalReset']);
  const usedPercent = number(o.usedPercent), resetsAtMs = integer(o.resetsAtMs);
  if (usedPercent < 0 || usedPercent > 100 || resetsAtMs === 0 || resetsAtMs > sampled + span || typeof o.nominalReset !== 'boolean' || (o.nominalReset && resetsAtMs !== sampled + span)) throw Error('invalid');
  return { usedPercent, resetsAtMs, nominalReset: o.nominalReset };
}

/** Decode exactly the producer's v1 contract; null means unavailable. */
export function decodeSnapshot(raw: Uint8Array, now: number): Snapshot | null {
  try {
    if (raw.byteLength > 65536) throw Error('invalid');
    const text = new TextDecoder('utf-8', { fatal: true }).decode(raw);
    const o = object(parse(text), ['version', 'publishedAtMs', 'freshForMs', 'rotations'], ['antigravity']);
    const pub = integer(o.publishedAtMs), fresh = integer(o.freshForMs);
    if (integer(o.version) !== 1 || pub === 0 || pub > now || fresh > 86400000 || !Array.isArray(o.rotations) || o.rotations.length < 1) throw Error('invalid');
    const providers = new Set<string>();
    const rotations = o.rotations.map(v => {
      const rot = object(v, ['provider', 'members']);
      const provider = label(rot.provider);
      if (providers.has(provider) || !Array.isArray(rot.members) || rot.members.length > 16) throw Error('invalid');
      providers.add(provider);
      const accounts = new Set<string>(), selectors = new Set<string>();
      const members = rot.members.map(v => {
        const m = object(v, ['accountId', 'piProvider', 'status', 'sampledAtMs'], ['fiveHour', 'sevenDay']);
        const accountId = label(m.accountId), piProvider = label(m.piProvider);
        if (accounts.has(accountId) || selectors.has(piProvider)) throw Error('invalid');
        accounts.add(accountId); selectors.add(piProvider);
        if (m.status === 'unavailable') {
          if (m.sampledAtMs !== null || 'fiveHour' in m || 'sevenDay' in m) throw Error('invalid');
          return { accountId, piProvider, status: 'unavailable' as const, sampledAtMs: null };
        }
        if (m.status !== 'fresh' && m.status !== 'stale') throw Error('invalid');
        const sampled = integer(m.sampledAtMs);
        if (!sampled || sampled > pub || (m.status === 'fresh' && pub - sampled > fresh) || (!('fiveHour' in m) && !('sevenDay' in m))) throw Error('invalid');
        const member: Member = { accountId, piProvider, status: m.status === 'fresh' && now - sampled > fresh ? 'stale' : m.status, sampledAtMs: sampled };
        if ('fiveHour' in m) member.fiveHour = window(m.fiveHour, sampled, 18000000);
        if ('sevenDay' in m) member.sevenDay = window(m.sevenDay, sampled, 604800000);
        return member;
      });
      return { provider, members };
    });
    const antigravity = agyWindows(o.antigravity, now, fresh);
    return { publishedAtMs: pub, freshForMs: fresh, rotations, ...(antigravity && { antigravity }) };
  } catch { return null; }
}
