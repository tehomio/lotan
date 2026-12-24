// Offers the rendered Lotan skill suite to Pi through `resources_discover`
// (pi-coding-agent ResourcesDiscoverEvent {cwd, reason} -> ResourcesDiscoverResult {skillPaths}).
//
// SELECTION:
// - When LOTAN_RENDERED_ROOT is set (a scheduler pane already has --skill), or when
//   `lotan --repo <cwd> --json config --paths` reports scope == "source", nothing is offered
//   (stock Pi discovers the source checkout's .agents/skills directly).
// - When the lookup fails, cwd is treated as "source" only if `git -C <cwd> rev-parse
//   --show-toplevel` holds a regular internal/payload/gen/main.go and `git config --get-regexp
//   '^remote\.(origin|upstream)\.url$'` names github.com tehomio/lotan.
// - Otherwise (consumer, user scope, or lookup failure), offers each
//   `<rendered_root>/.agents/skills/<name>` (user render on user scope / lookup failure) whose
//   name is not already a project skill (`<dir>/.agents/skills/<name>/SKILL.md` for cwd and its
//   ancestors up to the git toplevel, Pi's project rule). Never throws.
//
// Registered independently of telemetry: OTEL_SDK_DISABLED and the OTLP config do not affect it.
import { existsSync, lstatSync, readdirSync, statSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, isAbsolute, join, resolve, sep } from "node:path";
import type { Env } from "./env.ts";
import { defaultRunner, findOnPath, gitTopLevel, lotanPaths } from "./lookups.ts";
import type { LotanPaths, Runner } from "./lookups.ts";

export interface SkillDiscoveryDeps {
  home?: () => string;
  env?: Env;
  run?: Runner;
  lookupPaths?: (cwd: string) => Promise<LotanPaths | undefined>;
}

type API = { on: (event: string, handler: (event: any, ctx: any) => unknown) => unknown };

function nonEmpty(v: unknown): string | undefined {
  return typeof v === "string" && v.trim() !== "" ? v.trim() : undefined;
}

function isWithin(root: string, target: string): boolean {
  return target === root || target.startsWith(root.endsWith(sep) ? root : root + sep);
}

/** True when `rawUrl` normalizes to host `github.com` and owner/repo `tehomio/lotan`. */
export function isLotanSourceRemote(rawUrl: string): boolean {
  const trimmed = rawUrl.trim();
  if (trimmed === "") return false;
  let host: string;
  let repoPath: string;
  if (/^(?:ssh|git|https?|git\+ssh):\/\//i.test(trimmed)) {
    try {
      const u = new URL(trimmed.replace(/^git\+ssh:\/\//i, "ssh://"));
      host = u.hostname.toLowerCase();
      repoPath = u.pathname.replace(/^\/+/, "");
    } catch {
      return false;
    }
  } else {
    const m = /^(?:[^@/\s]+@)?([^:/\s]+):([^/\s].*)$/.exec(trimmed);
    if (m === null) return false;
    host = m[1]!.toLowerCase();
    repoPath = m[2]!;
  }
  const normalized = repoPath.replace(/\/+$/, "").replace(/\.git$/i, "").toLowerCase();
  return host === "github.com" && normalized === "tehomio/lotan";
}

function isRegularFileNoFollow(path: string): boolean {
  try {
    return lstatSync(path).isFile();
  } catch {
    return false;
  }
}

function isRegularFile(path: string): boolean {
  try {
    return statSync(path).isFile();
  } catch {
    return false;
  }
}

async function isLotanSourceFallback(gitTop: string | undefined, env: Env, run: Runner): Promise<boolean> {
  if (gitTop === undefined) return false;
  if (!isRegularFileNoFollow(join(gitTop, "internal", "payload", "gen", "main.go"))) return false;
  const git = findOnPath("git", env);
  if (git === undefined) return false;
  const r = await run(git, ["-C", gitTop, "config", "--get-regexp", "^remote\\.(origin|upstream)\\.url$"], {
    timeoutMs: 2000,
  });
  if (r.code !== 0) return false;
  for (const line of r.stdout.split(/\r?\n/)) {
    const trimmed = line.trim();
    if (trimmed === "") continue;
    const sp = trimmed.search(/\s/);
    if (sp < 0) continue;
    const url = trimmed.slice(sp + 1).trim();
    if (isLotanSourceRemote(url)) return true;
  }
  return false;
}

function addSkillsFromDir(skillsDir: string, out: Set<string>): void {
  try {
    for (const entry of readdirSync(skillsDir, { withFileTypes: true })) {
      if (existsSync(join(skillsDir, entry.name, "SKILL.md"))) out.add(entry.name);
    }
  } catch {
    // missing or unreadable directory
  }
}

/**
 * Skill names already provided by the project (`<dir>/.agents/skills/<name>/SKILL.md` for `cwd`
 * and its ancestors up to `gitTop`, Pi's project rule) or user `~/.agents/skills`.
 */
function collectProjectSkills(cwd: string, gitTop: string | undefined, homeDir: string): Set<string> {
  const found = new Set<string>();
  const resolvedCwd = resolve(cwd);
  const stop = gitTop !== undefined && isWithin(resolve(gitTop), resolvedCwd) ? resolve(gitTop) : resolvedCwd;
  for (let dir = resolvedCwd; ; dir = dirname(dir)) {
    addSkillsFromDir(join(dir, ".agents", "skills"), found);
    if (dir === stop || dirname(dir) === dir) break;
  }
  if (homeDir !== "" && isAbsolute(homeDir)) {
    addSkillsFromDir(join(homeDir, ".agents", "skills"), found);
  }
  return found;
}

/**
 * The rendered skill paths to offer for `cwd`, or undefined when none should be offered.
 * Never throws.
 */
export async function discoverRenderedSkills(
  cwd: string,
  deps: SkillDiscoveryDeps = {},
): Promise<{ skillPaths: string[] } | undefined> {
  try {
    const env = deps.env ?? process.env;
    if (nonEmpty(env.LOTAN_RENDERED_ROOT) !== undefined) return undefined;
    if (typeof cwd !== "string" || cwd.trim() === "") return undefined;

    const homeFn = deps.home ?? homedir;
    let homeDir = "";
    try {
      const h = homeFn();
      if (typeof h === "string" && isAbsolute(h)) homeDir = h;
    } catch {
      homeDir = "";
    }

    const run = deps.run ?? defaultRunner;
    const lookup =
      deps.lookupPaths ??
      (deps.run !== undefined
        ? (c: string) => lotanPaths(c, env, run, new Map())
        : (c: string) => lotanPaths(c, env, run));

    const paths = await lookup(cwd);
    if (paths?.scope === "source") return undefined;

    const gitTop = await gitTopLevel(cwd, env, run);
    if (paths === undefined) {
      if (await isLotanSourceFallback(gitTop, env, run)) return undefined;
    }

    const userRendered = homeDir !== "" ? join(homeDir, ".lotan", "user-assets", "rendered") : undefined;
    const renderedRoot =
      paths?.scope === "consumer" && paths.rendered_root !== undefined
        ? paths.rendered_root
        : paths?.scope === "user" && paths.rendered_root !== undefined
          ? paths.rendered_root
          : userRendered;
    if (renderedRoot === undefined) return undefined;

    const skillsDir = join(renderedRoot, ".agents", "skills");
    let entries;
    try {
      entries = readdirSync(skillsDir, { withFileTypes: true });
    } catch {
      return undefined;
    }

    const projectSkills = collectProjectSkills(cwd, gitTop, homeDir);
    const names = entries
      .map((e) => e.name)
      .filter((name) => !projectSkills.has(name) && isRegularFile(join(skillsDir, name, "SKILL.md")))
      .sort();
    return names.length > 0 ? { skillPaths: names.map((name) => join(skillsDir, name)) } : undefined;
  } catch {
    return undefined;
  }
}

export function registerSkillDiscovery(pi: API, deps: SkillDiscoveryDeps = {}): void {
  const localCache = deps.run !== undefined ? new Map<string, Promise<LotanPaths | undefined>>() : undefined;
  const run = deps.run ?? defaultRunner;
  const env = deps.env ?? process.env;
  const lookupPaths =
    deps.lookupPaths ??
    (localCache !== undefined
      ? (c: string) => lotanPaths(c, env, run, localCache)
      : (c: string) => lotanPaths(c, env, run));
  const effectiveDeps: SkillDiscoveryDeps = { ...deps, env, run, lookupPaths };
  pi.on("resources_discover", async (event: { cwd?: unknown }) => {
    try {
      const cwd = typeof event?.cwd === "string" ? event.cwd : "";
      return await discoverRenderedSkills(cwd, effectiveDeps);
    } catch {
      return undefined;
    }
  });
}
