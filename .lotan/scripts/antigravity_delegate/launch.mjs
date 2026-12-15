import { spawn, spawnSync } from "node:child_process";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const [persona, parentSessionId, traceparent] = process.argv.slice(2);
const here = dirname(fileURLToPath(import.meta.url));
const binding = spawnSync("python3", [join(here, "resolve.py"), process.cwd(), persona], { encoding: "utf8" });
if (binding.error || binding.status !== 0) {
  console.error(binding.error?.message || binding.stderr || "agy tier resolution failed");
  process.exit(1);
}
const { model, effort } = JSON.parse(binding.stdout);
let input = "";
for await (const chunk of process.stdin) input += chunk;
// pi-subagents wraps the supplied task after this delimiter. The native agy
// agent supplies its own canonical persona, so do not pass the Pi wrapper.
const delimiter = "\n\n<Task>\n";
const boundary = input.indexOf(delimiter);
if (boundary < 0) throw new Error("pi-subagents task delimiter missing");
const taskLine = input.slice(boundary + delimiter.length).split("\n", 1)[0];
const prefix = "SHACHAR_AGY_TASK_V2:";
if (!taskLine.startsWith(prefix)) throw new Error("agy task envelope missing");
const encoded = taskLine.slice(prefix.length);
if (!/^[A-Za-z0-9_-]+$/.test(encoded)) throw new Error("agy task envelope invalid");
const bytes = Buffer.from(encoded, "base64url");
if (bytes.toString("base64url") !== encoded) throw new Error("agy task envelope invalid");
const prompt = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
if (!prompt.trim()) throw new Error("agy task envelope invalid");
const env = { ...process.env, SHACHAR_PI_AGY_PARENT_SESSION: parentSessionId, SHACHAR_PI_AGY_PERSONA: persona };
if (traceparent) env.TRACEPARENT = traceparent;
const child = spawn("agy", ["--agent", `agy-${persona}`, "--model", model, "--effort", effort, "-p", prompt, "--output-format", "json"], { stdio: ["ignore", "pipe", "pipe"], env });
child.stdout.pipe(process.stdout);
child.stderr.pipe(process.stderr);
child.on("error", error => { console.error(`agy launch failed: ${error.message}`); process.exitCode = 1; });
child.on("close", (code, signal) => { if (signal) console.error(`agy terminated by ${signal}`); process.exitCode = code ?? 1; });
