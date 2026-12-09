import { randomBytes } from "node:crypto";
import { closeSync, constants, fstatSync, openSync } from "node:fs";
import { tmpdir } from "node:os";
import { isAbsolute } from "node:path";
import { ReplayCheckpoint } from "./agy-checkpoint.ts";
import { hash } from "./agy-state.ts";
import { defaultRunner } from "./lookups.ts";
import { ManualJournal } from "./manual-journal.ts";
import { ManualTraces } from "./manual.ts";
import type { Instruments, Providers } from "./otel.ts";
import { PositionFileReader } from "./sources.ts";
import { PositionTracker } from "./tracker.ts";
import { sinkDir } from "./usage-io.ts";
import { RollUp } from "./usage.ts";

// A hook cannot mutate its spawning CLI's env. Manual sessions may supply the existing
// position sink before launch. Only the root consumes it, at Stop, never from tool arguments.
export async function journalManualTurn(
  conversation: string, now: number, model: string | undefined,
  providers: Providers, instruments: Instruments, interrupted: boolean,
): Promise<void> {
  const path = process.env.TEVEL_TELEMETRY_POSITION_FILE;
  const uid = process.getuid?.();
  if (!path || !isAbsolute(path) || process.env.TEVEL_SCHEDULER_RUN || process.platform !== "linux" || uid === undefined) return;
  const fd = openSync(path, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const st = fstatSync(fd, { bigint: true });
    if (!st.isFile() || st.uid !== BigInt(uid) || st.nlink !== 1n || (st.mode & 0o077n)) return;
    const key = hash(conversation, String(st.dev), String(st.ino), String(st.birthtimeNs));
    const checkpoint = new ReplayCheckpoint(key, uid);
    const { offset, skipping } = checkpoint.cursor;
    if (BigInt(offset) >= st.size) return; // append-only: never rewind a previously observed source
    const reader = new PositionFileReader(`/proc/self/fd/${fd}`, offset, skipping);
    const lines = reader.readRecorded();
    if (reader.bytesRead === offset) return;
    // Keep an unfinished batch available for the next turn. On cancellation/error or when
    // the bounded reader leaves a backlog, close what we observed as incomplete.
    if (!interrupted && (!reader.hitLimit || BigInt(reader.bytesRead) === st.size)) {
      const tracker = new PositionTracker();
      lines.forEach((line, i) => tracker.apply({ ...line, time: line.time ?? 0, seq: i + 1 }));
      if (tracker.workflows().some(w => w.parent.kind === "worker" && w.parentStep === null && w.endReport === null)) return;
    }
    // The baseline wire requires monotone times. Never substitute the Stop time for a legacy
    // position, clamp a clock regression, or export a duration with an unknown boundary.
    let last = 0;
    const timed = [];
    for (const line of lines) {
      if (line.time === undefined || line.time < last) break;
      last = line.time;
      timed.push({ ...line, time: line.time });
    }
    if (timed.length !== lines.length || timed.length === 0) {
      checkpoint.claim(reader.bytesRead, reader.skippingLine);
      return;
    }
    const dir = sinkDir(undefined, tmpdir(), uid);
    if (!dir || !checkpoint.claim(reader.bytesRead, reader.skippingLine)) return;
    const end = Math.max(last, now);
    const manual = new ManualTraces({ tracer: providers.tracer, instruments, identity: {
      harnessName: "agy", resolveEpics: async () => ({}),
    } });
    const journal = new ManualJournal({
      now: () => end, randomHex: n => randomBytes(n).toString("hex"), sinkDir: dir,
      run: (file, args) => defaultRunner(file, args, { timeoutMs: 600 }), env: process.env,
      localLogReport: () => {}, harnessName: "agy", persona: () => "agy", rollup: new RollUp(),
    });
    journal.observeChat({ requestModel: model });
    await manual.apply(timed, { position: (report, tracker) => journal.position(report, tracker) });
    await Promise.all([manual.shutdown(end), journal.shutdown(650)]);
  } finally { closeSync(fd); }
}
