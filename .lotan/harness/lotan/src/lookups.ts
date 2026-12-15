// Bounded subprocess lookups (lotan, else shachar, version; bead epic chain). Every subprocess
// is argv-only (child_process.execFile, shell:false) with an explicit time budget:
// shachar --version 2000 ms; bd show chain 5000 ms total across <= 16 calls.
// Any failure degrades to "unknown" (undefined / {}); lookups never throw.
import { execFile } from "node:child_process";
import { accessSync, constants, statSync } from "node:fs";
import { join } from "node:path";
import { MAX_STR_BYTES } from "./attrs.ts";
import { safeToken } from "./contract.ts";
import type { Env } from "./env.ts";

export type Runner = (
  file: string,
  args: string[],
  opts: { timeoutMs: number },
) => Promise<{ code: number | null; stdout: string }>;

export const defaultRunner: Runner = (file, args, opts) =>
  new Promise((resolve) => {
    try {
      execFile(
        file,
        args,
        {
          timeout: opts.timeoutMs,
          killSignal: "SIGKILL",
          maxBuffer: 1 << 20,
          encoding: "utf8",
          shell: false,
          windowsHide: true,
        },
        (err, stdout) => {
          if (!err) return resolve({ code: 0, stdout });
          const code = (err as { code?: unknown }).code;
          const killed = (err as { killed?: boolean }).killed === true;
          if (!killed && typeof code === "number") return resolve({ code, stdout: String(stdout ?? "") });
          resolve({ code: null, stdout: "" });
        },
      );
    } catch {
      resolve({ code: null, stdout: "" });
    }
  });

export function findOnPath(name: string, env: Env): string | undefined {
  for (const dir of (env.PATH ?? "").split(":")) {
    if (dir === "") continue;
    const candidate = join(dir, name);
    try {
      if (!statSync(candidate).isFile()) continue;
      accessSync(candidate, constants.X_OK);
      return candidate;
    } catch {
      continue;
    }
  }
  return undefined;
}

export async function shacharVersion(env: Env, run: Runner = defaultRunner): Promise<string | undefined> {
  const path = findOnPath("lotan", env) ?? findOnPath("shachar", env);
  if (path === undefined) return undefined;
  const r = await run(path, ["--version"], { timeoutMs: 2000 });
  if (r.code !== 0) return undefined;
  const first = (r.stdout.split("\n")[0] ?? "").trim();
  const n = Buffer.byteLength(first, "utf8");
  return n >= 1 && n <= MAX_STR_BYTES ? first : undefined;
}

/** `bd show <id> --json` as one object (first element of an array answer), or null on any failure. */
async function fetchBead(bd: string, id: string, run: Runner, timeoutMs: number): Promise<Record<string, unknown> | null> {
  const r = await run(bd, ["show", id, "--json"], { timeoutMs });
  if (r.code !== 0) return null;
  let parsed: unknown;
  try {
    parsed = JSON.parse(r.stdout);
  } catch {
    return null;
  }
  const obj: unknown = Array.isArray(parsed) ? parsed[0] : parsed;
  return typeof obj === "object" && obj !== null && !Array.isArray(obj) ? (obj as Record<string, unknown>) : null;
}

/** Appends rec's id when it is an epic above the starting bead; false when that id is unsafe. */
function collectEpic(rec: Record<string, unknown>, isStart: boolean, epics: string[]): boolean {
  if (isStart || rec.issue_type !== "epic") return true;
  const eid = safeToken(rec.id);
  if (eid === null) return false;
  epics.push(eid);
  return true;
}

/** The next bead id up the chain: "" at the top, null when the parent is unsafe or a cycle. */
function nextBeadId(parent: unknown, visited: Set<string>): string | null {
  if (parent === undefined || parent === null || parent === "") return "";
  const nid = safeToken(parent);
  return nid === null || visited.has(nid) ? null : nid;
}

function epicChain(epics: string[]): { epic?: string; epicRoot?: string } {
  return epics.length === 0 ? {} : { epic: epics[0], epicRoot: epics[epics.length - 1] };
}

// Walks parent links up from `bead` (<= 16 calls, one shared deadline); {} on any failure.
async function walkEpicChain(bd: string, bead: string, run: Runner, now: () => number): Promise<{ epic?: string; epicRoot?: string }> {
  const deadline = now() + 5000;
  const visited = new Set<string>([bead]);
  const epics: string[] = [];
  let id = bead;
  for (let calls = 0; calls < 16; calls++) {
    const remaining = deadline - now();
    if (remaining <= 0) return {};
    const rec = await fetchBead(bd, id, run, remaining);
    if (rec === null || !collectEpic(rec, id === bead, epics)) return {};
    const nid = nextBeadId(rec.parent, visited);
    if (nid === "") return epicChain(epics);
    if (nid === null) return {};
    visited.add(nid);
    id = nid;
  }
  return {};
}

export async function resolveEpics(
  bead: string,
  env: Env,
  run: Runner = defaultRunner,
  now: () => number = Date.now,
): Promise<{ epic?: string; epicRoot?: string }> {
  if (safeToken(bead) === null) return {};
  const bd = findOnPath("bd", env);
  if (bd === undefined) return {};
  return walkEpicChain(bd, bead, run, now);
}
