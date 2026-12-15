import { randomBytes } from "node:crypto";
import { closeSync, existsSync, fsyncSync, linkSync, openSync, readFileSync, unlinkSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { localLogDir } from "./locallog.ts";
import { ensurePrivateDir } from "./userdir.ts";

interface Cursor {
  offset: number;
  skipping: boolean;
}

// One append-only sequence of small checkpoints per source. An atomic link gives one Stop
// ownership of the next range, even if two Stops read the same bytes. Committing before export
// deliberately favors at-most-once delivery over retries after process death or export failure.
export class ReplayCheckpoint {
  private readonly dir: string;
  private readonly next: number;
  readonly cursor: Cursor;

  constructor(key: string, uid: number | undefined) {
    const state = localLogDir(process.env);
    if (!state) throw new Error("no user state directory");
    const base = join(state, "agy-position-replay");
    ensurePrivateDir(base, uid);
    this.dir = join(base, key);
    ensurePrivateDir(this.dir, uid);

    // Checkpoints are contiguous with no TTL or eviction; locate the tip without scanning.
    let low = 0, high = 1;
    while (existsSync(this.path(high))) { low = high; high *= 2; }
    while (low + 1 < high) {
      const middle = Math.floor((low + high) / 2);
      if (existsSync(this.path(middle))) low = middle;
      else high = middle;
    }
    this.next = low + 1;
    if (low === 0) {
      this.cursor = { offset: 0, skipping: false };
    } else {
      const [offsetText, skipping] = readFileSync(this.path(low), "utf8").split(" ");
      const offset = Number(offsetText);
      if (!Number.isSafeInteger(offset) || offset <= 0 || (skipping !== "0" && skipping !== "1")) {
        throw new Error("invalid position replay checkpoint");
      }
      this.cursor = { offset, skipping: skipping === "1" };
    }
  }

  private path(index: number): string { return join(this.dir, String(index)); }

  claim(offset: number, skipping: boolean): boolean {
    const temp = join(this.dir, `pending-${randomBytes(8).toString("hex")}`);
    try {
      writeFileSync(temp, `${offset} ${skipping ? 1 : 0}`, { flag: "wx", mode: 0o600, flush: true });
      linkSync(temp, this.path(this.next));
      const fd = openSync(this.dir, "r");
      try { fsyncSync(fd); } finally { closeSync(fd); }
      return true;
    } catch {
      return false;
    } finally {
      try { unlinkSync(temp); } catch { /* no staged checkpoint */ }
    }
  }
}
