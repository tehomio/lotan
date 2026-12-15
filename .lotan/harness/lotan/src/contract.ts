// Pure contract module: safeToken, detail/position parsers, span id derivation, traceparent.
// Parity with internal/telemetry (ids.go DeriveSpanID, tokens.go SafeToken,
// traceparent.go) and sessiontrace/tree.go treeParseDetail/treeSplitPhase.
//
// No dependencies except node:crypto for sha256.
import { createHash } from "node:crypto";

// Exported types

export interface DetailTokens {
  step: string | null;
  mol: string | null;
  arm: string | null;
  parent: string | null;
  domain: string | null;
  bead: string | null;
  outcome: string | null;
}

export interface Position {
  workflow: string;
  step: string;
  round: number;
  arm?: string;
}

export interface ParsedTraceparent {
  traceId: string;
  spanId: string;
  flags: number;
}

// Regex patterns

export const SAFE_TOKEN = /^[a-z0-9][a-z0-9._-]{0,127}$/;
export const PHASE_GRAMMAR = /^[a-z][a-z0-9-]*\.[a-z][a-z0-9-]*$/;
const TRACEPARENT = /^00-([0-9a-f]{32})-([0-9a-f]{16})-([0-9a-f]{2})$/;
const ALL_ZEROS = /^0+$/;

// SafeToken: validates a token against the SAFE_TOKEN regex
// Returns the string if it matches, null otherwise.
export function safeToken(s: unknown): string | null {
  if (typeof s !== "string") {
    return null;
  }
  return SAFE_TOKEN.test(s) ? s : null;
}

// SplitPhase: splits a phase string into workflow and step parts
// Returns {workflow, step} if the phase matches PHASE_GRAMMAR, null otherwise.
// Splits at the first "."
export function splitPhase(phase: string): { workflow: string; step: string } | null {
  if (!PHASE_GRAMMAR.test(phase)) {
    return null;
  }
  const dotIndex = phase.indexOf(".");
  return {
    workflow: phase.substring(0, dotIndex),
    step: phase.substring(dotIndex + 1),
  };
}

const DETAIL_KEYS: ReadonlySet<string> = new Set<keyof DetailTokens>([
  "step",
  "mol",
  "arm",
  "parent",
  "domain",
  "bead",
  "outcome",
]);

function isDetailKey(key: string): key is keyof DetailTokens {
  return DETAIL_KEYS.has(key);
}

// ParseDetail: parses a detail string into DetailTokens
// Splits on /\s+/ (trim first, skip empty fields); ignores keys without "=".
// Key = text before first "=", value = rest of the string after the first "=".
// Keys other than the seven are ignored; repeated keys keep their LAST occurrence.
export function parseDetail(detail: string): DetailTokens {
  const result: DetailTokens = {
    step: null,
    mol: null,
    arm: null,
    parent: null,
    domain: null,
    bead: null,
    outcome: null,
  };

  const trimmed = detail.trim();
  if (!trimmed) {
    return result;
  }

  const fields = trimmed.split(/\s+/);
  for (const field of fields) {
    const eqIndex = field.indexOf("=");
    if (eqIndex === -1) {
      continue; // Ignore fields without "="
    }

    const key = field.substring(0, eqIndex);
    const value = field.substring(eqIndex + 1);
    const token = safeToken(value);

    // Only process known keys
    if (isDetailKey(key)) {
      result[key] = token;
    }
  }

  return result;
}

// ParsePositionLine: parses a position line into phase, detail, and tokens
// Strips one trailing "\n" (and a preceding "\r" if present).
// Phase = text before first space (whole line if no space).
// Detail = text after the first space ("" if none).
// Returns null unless PHASE_GRAMMAR matches phase.
export function parsePositionLine(
  line: string,
): { phase: string; detail: string; tokens: DetailTokens } | null {
  let normalized = line;

  // Strip trailing newlines
  if (normalized.endsWith("\n")) {
    normalized = normalized.slice(0, -1);
    if (normalized.endsWith("\r")) {
      normalized = normalized.slice(0, -1);
    }
  }

  const spaceIndex = normalized.indexOf(" ");
  const phase = spaceIndex === -1 ? normalized : normalized.substring(0, spaceIndex);
  const detail = spaceIndex === -1 ? "" : normalized.substring(spaceIndex + 1);

  if (!PHASE_GRAMMAR.test(phase)) {
    return null;
  }

  return {
    phase,
    detail,
    tokens: parseDetail(detail),
  };
}

// DeriveSpanId: derives a span ID from a trace ID and identity string
// SHA256 over (16 bytes of traceIdHex) || 0x00 || utf8(identity)
// First 8 bytes as lowercase hex; if all 8 bytes are zero, set last byte to 0x01.
export function deriveSpanId(traceIdHex: string, identity: string): string {
  if (!/^[0-9a-f]{32}$/.test(traceIdHex)) {
    throw new Error(`Invalid trace ID: ${traceIdHex}`);
  }

  const traceIdBytes = Buffer.from(traceIdHex, "hex");
  const identityBytes = Buffer.from(identity, "utf8");

  const hash = createHash("sha256");
  hash.update(traceIdBytes);
  hash.update(Buffer.from([0x00]));
  hash.update(identityBytes);

  const hashBytes = hash.digest();
  const spanIdBytes = hashBytes.slice(0, 8);

  // Check if all bytes are zero and set last byte to 0x01 if they are
  if (spanIdBytes.every((b) => b === 0)) {
    spanIdBytes[7] = 0x01;
  }

  return spanIdBytes.toString("hex");
}

// IdentityStep: creates an identity string for a step at a given sequence number
export function identityStep(seq: number): string {
  return `step:${seq}`;
}

// FormatTraceparent: formats a traceparent header from trace ID and span ID
// Format: "00-" + traceId + "-" + spanId + "-01"
export function formatTraceparent(traceId: string, spanId: string): string {
  return `00-${traceId}-${spanId}-01`;
}

// ParseTraceparent: parses a traceparent header string
// Strict validation: exactly 55 chars, "00" version, "-" at positions 2, 35, 52
// Lowercase hex IDs, trace ID != 32 zeros, span ID != 16 zeros
// 2 lowercase-hex flag chars; no trimming.
export function parseTraceparent(s: unknown): ParsedTraceparent | null {
  if (typeof s !== "string") {
    return null;
  }
  // 55 chars: "00", "-" at 2/35/52, 32 + 16 + 2 lowercase hex chars (no trimming).
  const m = TRACEPARENT.exec(s);
  if (m === null) {
    return null;
  }
  const traceId = m[1]!;
  const spanId = m[2]!;
  // Neither ID may be all zeros.
  if (ALL_ZEROS.test(traceId) || ALL_ZEROS.test(spanId)) {
    return null;
  }
  return {
    traceId,
    spanId,
    flags: parseInt(m[3]!, 16),
  };
}
