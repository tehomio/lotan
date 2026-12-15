import { createHash, randomBytes } from "node:crypto";
import { closeSync, constants, fstatSync, openSync, readSync, renameSync, unlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { safeToken, type Position } from "./contract.ts";
import { ensurePrivateDir, userTempDir } from "./userdir.ts";

export function hash(...parts: (string | number)[]): string {
  return createHash("sha256").update(JSON.stringify(parts)).digest("hex");
}

interface Start {
  time: number;
  position?: Position;
}

const MAX_ENTRY_BYTES = 640;

/** Bounded, per-user rendezvous for independent command processes. A slot collision or expiration
 * loses timing and attribution together; neither can join unrelated calls. */
export class AgyState {
  private readonly dir: string | undefined;
  constructor() {
    const uid = process.getuid?.();
    const base = userTempDir(tmpdir(), uid);
    const dir = join(base, "agy-v2");
    try {
      ensurePrivateDir(base, uid);
      ensurePrivateDir(dir, uid);
      this.dir = dir;
    } catch { /* Timing loss must not prevent independent replay. */ }
  }

  get(key: string, now: number): Start | undefined {
    if (!this.dir) return undefined;
    try {
      const fd = openSync(join(this.dir, key.slice(0, 3)), constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
      try {
        const stat = fstatSync(fd);
        if (!stat.isFile() || stat.nlink !== 1 || (stat.mode & 0o077) || stat.size > MAX_ENTRY_BYTES) return undefined;
        const buf = Buffer.alloc(MAX_ENTRY_BYTES);
        const len = readSync(fd, buf, 0, buf.length, 0);
        const [found, stamp, workflowText, stepText, roundText, arm] = buf.subarray(0, len).toString().split(" ");
        const time = Number(stamp);
        if (found !== key || !Number.isSafeInteger(time) || time <= 0 || time > now || now - time >= 86400000) return undefined;
        const workflow = safeToken(workflowText), step = safeToken(stepText), round = Number(roundText);
        const position = workflow && step && Number.isSafeInteger(round) && round >= 1
          ? { workflow, step, round, arm: safeToken(arm) ?? undefined } : undefined;
        return { time, position };
      } finally { closeSync(fd); }
    } catch { return undefined; }
  }

  set(key: string, time: number, position?: Position): void {
    if (!this.dir) return;
    const temp = join(this.dir, `pending-${randomBytes(8).toString("hex")}`);
    try {
      const fd = openSync(temp, "wx", 0o600);
      try {
        try {
          const fields = position ? [position.workflow, position.step, position.round, position.arm ?? ""] : [];
          writeFileSync(fd, [key, time, ...fields].join(" "));
        } finally { closeSync(fd); }
        renameSync(temp, join(this.dir, key.slice(0, 3)));
      } finally {
        try { unlinkSync(temp); } catch { /* already renamed */ }
      }
    } catch { /* best effort */ }
  }
}
