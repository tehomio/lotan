import type { Snapshot } from './snapshot.ts';

// The native Pi provider whose quota is the antigravity Gemini (G:) row.
const GOOGLE_AI_ULTRA = 'google-ai-ultra';

// Round future resets up so a reset still in the future never reads as due.
function resetLabel(ms: number, now: number): string {
  const minutes = Math.max(0, Math.ceil((ms - now) / 60000));
  if (minutes < 60) return `${minutes}m`;
  if (minutes < 1440) return `${Math.floor(minutes / 60)}h${minutes % 60 || ''}${minutes % 60 ? 'm' : ''}`;
  return `${Math.floor(minutes / 1440)}d${Math.floor((minutes % 1440) / 60) || ''}${minutes % 1440 >= 60 ? 'h' : ''}`;
}

function windowLabel(value: { usedPercent: number; resetAtMs: number; stale?: boolean } | undefined, now: number, compact = false): string {
  if (!value) return '-';
  const percent = compact ? Math.round(value.usedPercent) : Number(value.usedPercent.toFixed(2));
  const minutes = Math.max(0, Math.ceil((value.resetAtMs - now) / 60000));
  const reset = compact ? (minutes > 9 * 1440 ? '>9d' : minutes >= 1440 ? `${Math.ceil(minutes / 1440)}d` : minutes >= 60 ? `${Math.ceil(minutes / 60)}h` : `${minutes}m`) : resetLabel(value.resetAtMs, now);
  return `${percent}${compact ? '' : '%'}${value.resetAtMs ? `@${reset}` : ''}${value.stale ? '~' : ''}`;
}

/** The google-ai-ultra -> agy fallback state of the pane being rendered. */
export interface RenderFallback {
  /** The fallback is active: the Gemini row is agy's quota, labelled G(agy). */
  agyFallback?: boolean;
  /** The pane's journaled logical provider (a latched google-ai-ultra pane runs Claude). */
  logicalProvider?: string;
}

/**
 * Render only validated snapshot fields. A selector must match exactly once; `google-ai-ultra`
 * marks the native Gemini row instead. During the agy fallback the Gemini row reads `G(agy):`,
 * marked when the pane's logical provider is `google-ai-ultra`.
 */
export function renderUsage(snapshot: Snapshot | null, selector: string | undefined, now = Date.now(), fallback: RenderFallback = {}): string {
  if (!snapshot) return 'usage unavailable';
  const rows = snapshot.rotations.flatMap(rotation => rotation.members.map(member => ({ provider: rotation.provider, member })));
  const matches = selector ? rows.filter(row => row.member.piProvider === selector) : [];
  const active = matches.length === 1 ? matches[0] : undefined;
  const ordered = active ? [active, ...rows.filter(row => row !== active)] : rows;
  const renderRow = (row: typeof rows[number], compact = false) => {
    const m = row.member;
    const family = row.provider === 'anthropic' ? 'A' : 'O';
    const name = compact || m.accountId === row.provider ? family : `${family}/${m.accountId}`;
    const window = (value: typeof m.fiveHour) => value && { usedPercent: value.usedPercent, resetAtMs: value.resetsAtMs };
    const state = m.status === 'unavailable' ? '!' : `${windowLabel(window(m.fiveHour), now, compact)}/${windowLabel(window(m.sevenDay), now, compact)}${m.status === 'stale' ? '~' : ''}`;
    return `${row === active ? '*' : ''}${name}:${state}`;
  };
  const native = (compact = false) => {
    const status: string[] = [];
    for (const [family, ids] of [['G', ['gemini-5h', 'gemini-weekly']], ['C', ['3p-5h', '3p-weekly']]] as const) {
      const [fiveHour, sevenDay] = ids.map(id => snapshot.antigravity?.[id]);
      const gemini = family === 'G';
      const marker = gemini && (selector === GOOGLE_AI_ULTRA || (fallback.agyFallback && fallback.logicalProvider === GOOGLE_AI_ULTRA)) ? '*' : '';
      const label = gemini && fallback.agyFallback ? 'G(agy)' : family;
      if (fiveHour || sevenDay) status.push(`${marker}${label}:${windowLabel(fiveHour, now, compact)}/${windowLabel(sevenDay, now, compact)}`);
    }
    return status;
  };
  const full = [...ordered.map(row => renderRow(row)), ...native()].join(' ');
  if (full.length <= 80) return full || 'usage unavailable';

  // Reserve space for one member of each Pi family and both native families.
  // The active member replaces its family's first member, never a native row.
  const primary = ordered.filter((row, index) => ordered.findIndex(other => other.provider === row.provider) === index);
  const status = [...primary.map(row => renderRow(row, true)), ...native(true)];
  for (const row of ordered.filter(row => !primary.includes(row))) {
    const extra = renderRow(row);
    if ([...status, extra].join(' ').length <= 80) status.push(extra);
  }
  return status.join(' ') || 'usage unavailable';
}
