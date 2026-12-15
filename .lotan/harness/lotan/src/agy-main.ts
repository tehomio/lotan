import { writeSync } from "node:fs";
import type { EventName } from "./agy-hooks.ts";

const event = process.argv[2] as EventName;

function respond(value: Record<string, unknown>): never {
  // agy 1.5.25 treats {} as a legacy deny. No stdout means no decision, even on timeout.
  if (event !== "PreToolUse") {
    try { writeSync(1, `${JSON.stringify(value)}\n`); } catch { /* disconnected caller */ }
  }
  process.exit(0);
}

async function run(): Promise<Record<string, unknown>> {
  const { EVENT_NAMES, handleHook } = await import("./agy-hooks.ts");
  if (!EVENT_NAMES.includes(event)) return {};
  const chunks: Buffer[] = [];
  let size = 0;
  for await (const chunk of process.stdin) {
    size += chunk.length;
    if (size > 2 * 1024 * 1024) return {};
    chunks.push(chunk);
  }
  return handleHook(event, JSON.parse(Buffer.concat(chunks, size).toString("utf8")));
}

// Start the deadline before loading the SDK, inside agy's outer manifest timeout.
setTimeout(() => respond({}), 2400);
void run().then(respond, () => respond({}));
