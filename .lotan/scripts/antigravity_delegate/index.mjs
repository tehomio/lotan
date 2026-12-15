import { createRequire } from "node:module";
import { homedir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const validName = /^[a-z0-9]+(?:-[a-z0-9]+)*$/;

// Use the operator's installed pi-subagents, not a second bundled copy.
function workflowRegistry() {
  const agentDir = process.env.PI_CODING_AGENT_DIR || join(homedir(), ".pi", "agent");
  return createRequire(join(agentDir, "npm", "package.json"))("pi-subagents/workflow-resources");
}

export default function antigravityDelegate(pi) {
  let registrations = [];
  const dispose = () => { for (const registration of registrations) registration.dispose(); registrations = []; };
  pi.on("session_start", (_event, ctx) => {
    dispose();
    const selected = new Set((process.env.SHACHAR_PI_AGY_PERSONAS || "").split(",").map(s => s.trim()).filter(Boolean));
    const sessionId = ctx.sessionManager.getSessionId();
    let traceparent = process.env.TRACEPARENT || "";
    try {
      traceparent ||= JSON.parse(process.env.PI_SUBAGENT_EXTENSION_BINDINGS || "{}")["tevel-telemetry/1"]?.traceparent || "";
    } catch { /* An invalid optional binding must not become authority. */ }
    if (!/^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$/.test(traceparent)) traceparent = "";
    for (const name of selected) {
      if (!validName.test(name)) throw new Error(`Invalid SHACHAR_PI_AGY_PERSONAS name: ${name}`);
    }
    for (const name of selected) {
      const request = {
        version: 1,
        name: `shachar-agy-${name}`,
        definition: {
          description: `Antigravity delegation for ${name}`,
          systemPrompt: "Follow the task using the selected Antigravity agent.",
          runner: { type: "external-cli", command: process.execPath, args: [join(here, "launch.mjs"), name, sessionId, traceparent], promptDelivery: "stdin" },
          defaultAsync: true,
        },
      };
      pi.events.emit("pi-subagents:runtime-agent-register:v1", request);
      if (!request.result?.ok) {
        dispose();
        throw request.result?.error || new Error("pi-subagents runtime registration unavailable");
      }
      registrations.push(request.result.registration);
    }
    try {
      registrations.push(workflowRegistry().registerWorkflowResource({
        sessionId,
        definition: {
          name: "shachar.persona", version: 1,
          resolve(args) {
            if (Object.keys(args).some(k => k !== "persona" && k !== "task")) return { error: "Only persona and task are supported." };
            if (typeof args.persona !== "string" || !validName.test(args.persona)) return { error: "Invalid canonical persona name." };
            if (typeof args.task !== "string" || !args.task.trim()) return { error: "A non-empty task is required." };
            const agent = selected.has(args.persona) ? `shachar-agy-${args.persona}` : args.persona;
            const task = selected.has(args.persona) ? `SHACHAR_AGY_TASK_V2:${Buffer.from(args.task, "utf8").toString("base64url")}` : args.task;
            return { script: `const child = await runs.run("persona", ${JSON.stringify({ agent, task })}); return { persona: ${JSON.stringify(args.persona)}, parentSessionId: ${JSON.stringify(sessionId)}, child };` };
          },
        },
      }));
    } catch (error) { dispose(); throw error; }
  });
  pi.on("session_shutdown", dispose);
}
