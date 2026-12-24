// Bounded subprocess lookups (lotan version; lotan config --paths; git toplevel; bead epic chain).
// Every subprocess is argv-only (child_process.execFile, shell:false) with an explicit time budget:
// lotan --version / config --paths / git rev-parse 2000 ms; bd show chain 5000 ms total across <= 16 calls.
// Any failure degrades to "unknown" (undefined / {}); lookups never throw.
import { execFile } from "node:child_process";
import { accessSync, constants, statSync } from "node:fs";
import { isAbsolute, join, resolve } from "node:path";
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

export async function lotanVersion(env: Env, run: Runner = defaultRunner): Promise<string | undefined> {
  const path = findOnPath("lotan", env);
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

export type LotanScope = "source" | "consumer" | "user";

export interface LotanPaths {
  scope: LotanScope;
  rendered_root?: string;
  owner_repo_key?: string;
  repo_key?: string;
}

const VALID_SCOPES: ReadonlySet<string> = new Set(["source", "consumer", "user"]);
const pathsCache = new Map<string, Promise<LotanPaths | undefined>>();

export function clearLotanPathsCache(): void {
  pathsCache.clear();
}

function nonEmptyString(v: unknown): string | undefined {
  return typeof v === "string" && v.trim() !== "" ? v.trim() : undefined;
}

/**
 * Shared cached lookup for `lotan --repo <cwd> --json config --paths` (argv-only, 2000 ms).
 * Cached per resolved cwd; never throws.
 */
export function lotanPaths(
  cwd: string,
  env: Env = process.env,
  run: Runner = defaultRunner,
  cache: Map<string, Promise<LotanPaths | undefined>> = pathsCache,
): Promise<LotanPaths | undefined> {
  if (typeof cwd !== "string" || cwd.trim() === "") return Promise.resolve(undefined);
  let key: string;
  try {
    key = resolve(cwd);
  } catch {
    return Promise.resolve(undefined);
  }
  const cached = cache.get(key);
  if (cached !== undefined) return cached;
  const p = (async (): Promise<LotanPaths | undefined> => {
    try {
      const lotan = findOnPath("lotan", env);
      if (lotan === undefined) return undefined;
      const r = await run(lotan, ["--repo", cwd, "--json", "config", "--paths"], { timeoutMs: 2000 });
      if (r.code !== 0) return undefined;
      const parsed: unknown = JSON.parse(r.stdout);
      if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) return undefined;
      const obj = parsed as Record<string, unknown>;
      const scope = nonEmptyString(obj.scope);
      if (scope === undefined || !VALID_SCOPES.has(scope)) return undefined;
      const renderedRaw = nonEmptyString(obj.rendered_root);
      const rendered_root = renderedRaw !== undefined && isAbsolute(renderedRaw) ? renderedRaw : undefined;
      const owner_repo_key = nonEmptyString(obj.owner_repo_key);
      const repo_key = nonEmptyString(obj.repo_key);
      return {
        scope: scope as LotanScope,
        ...(rendered_root === undefined ? {} : { rendered_root }),
        ...(owner_repo_key === undefined ? {} : { owner_repo_key }),
        ...(repo_key === undefined ? {} : { repo_key }),
      };
    } catch {
      return undefined;
    }
  })();
  cache.set(key, p);
  return p;
}

/** Bounded `git -C <cwd> rev-parse --show-toplevel` (argv-only, 2000 ms). Never throws. */
export async function gitTopLevel(
  cwd: string,
  env: Env = process.env,
  run: Runner = defaultRunner,
): Promise<string | undefined> {
  if (typeof cwd !== "string" || cwd.trim() === "") return undefined;
  try {
    const git = findOnPath("git", env);
    if (git === undefined) return undefined;
    const r = await run(git, ["-C", cwd, "rev-parse", "--show-toplevel"], { timeoutMs: 2000 });
    if (r.code !== 0) return undefined;
    const top = nonEmptyString(r.stdout);
    return top !== undefined && isAbsolute(top) ? top : undefined;
  } catch {
    return undefined;
  }
}
