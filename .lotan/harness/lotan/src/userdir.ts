// The per-user private directory under the OS temp dir shared by the manual position file
// (sources.ts) and the subagent usage sink (usage-io.ts): `<tmp>/lotan-telemetry-<uid>`, 0700,
// a real directory owned by the current user. The temp dir is world-writable, so a pre-planted
// symlink or a foreign-owned directory is refused rather than written through.
//
// Only node:fs/path. ensurePrivateDir throws; callers decide how to degrade.
import { chmodSync, lstatSync, mkdirSync } from "node:fs";
import { join } from "node:path";

/** `<root>/lotan-telemetry-<uid>` ("user" when the platform has no uid). */
export function userTempDir(root: string, uid: number | undefined): string {
  return join(root, `lotan-telemetry-${uid ?? "user"}`);
}

/**
 * mkdir -p `dir` (0700), then require a real directory (not a symlink) owned by `uid` when known,
 * and strip any group/other permission bits. Throws on any violation.
 */
export function ensurePrivateDir(dir: string, uid: number | undefined): void {
  mkdirSync(dir, { recursive: true, mode: 0o700 });
  const st = lstatSync(dir);
  if (st.isSymbolicLink() || !st.isDirectory()) {
    throw new Error("telemetry directory is not a real directory");
  }
  if (uid !== undefined && st.uid !== uid) {
    throw new Error("telemetry directory is not owned by the current user");
  }
  if ((st.mode & 0o077) !== 0) chmodSync(dir, 0o700);
}
