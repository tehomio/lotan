// Tests for src/env.ts: resource attributes, binding, mode, stuck threshold (enablement: exportplan.test.ts).
import { test } from "node:test";
import assert from "node:assert/strict";
import { parseResourceAttributes, readBinding, buildBinding, resolveMode, sdkDisabled, stuckSeconds } from "../src/env.ts";
import type { Binding } from "../src/env.ts";
import { formatTraceparent } from "../src/contract.ts";

const TP = formatTraceparent("0123456789abcdef0123456789abcdef", "0123456789abcdef");
const bind = (v: unknown, ns = "tevel-telemetry/1") => ({ PI_SUBAGENT_EXTENSION_BINDINGS: JSON.stringify({ [ns]: v }) });

test("sdkDisabled: OTEL_SDK_DISABLED=true, trimmed and case-insensitive", () => {
  assert.equal(sdkDisabled({ OTEL_SDK_DISABLED: " True " }), true);
  assert.equal(sdkDisabled({ OTEL_SDK_DISABLED: "false" }), false);
  assert.equal(sdkDisabled({}), false);
});

test("parseResourceAttributes", () => {
  assert.deepEqual(parseResourceAttributes(undefined), {});
  assert.deepEqual(
    parseResourceAttributes(" a = b ,c=d%20e,=x,novalue,bad=%E0%A4%A,k=v=w,, e="),
    { a: "b", c: "d e", k: "v=w", e: "" },
  );
});

test("readBinding: absent, malformed and non-object values", () => {
  assert.equal(readBinding({}), undefined);
  assert.equal(readBinding({ PI_SUBAGENT_EXTENSION_BINDINGS: "{nope" }), undefined);
  assert.equal(readBinding({ PI_SUBAGENT_EXTENSION_BINDINGS: "[1]" }), undefined);
  assert.equal(readBinding(bind(["x"])), undefined);
  assert.equal(readBinding(bind("x")), undefined);
  assert.equal(readBinding(bind(null)), undefined);
  assert.equal(readBinding(bind({ depth: 2 }, "other/1")), undefined);
});

test("readBinding: valid fields kept", () => {
  const good = {
    traceparent: TP, depth: 3, persona: "reviewer", usage_sink: "/tmp/sink.jsonl", workflow: "review-panel", step: "scope",
    round: 2, arm: "arm-1", bead: "tevel-abc.1", run: "run-1", epic: "tevel-e", epic_root: "tevel-r",
    shachar_version: "shachar 1.2.3",
  };
  assert.deepEqual(readBinding(bind(good)), good);
  // a legacy domain key is accepted and ignored
  assert.deepEqual(readBinding(bind({ ...good, domain: "go" })), good);
});

test("readBinding: bad fields dropped, good fields kept", () => {
  const b = readBinding(bind({
    traceparent: "00-zz", depth: 0, persona: "", usage_sink: "relative/path", workflow: "Bad", step: "1x", round: 0,
    arm: "UPPER", bead: "ok-bead", run: 5, domain: "", epic: "-x", epic_root: "root", shachar_version: "",
  }));
  assert.deepEqual(b, { bead: "ok-bead", epic_root: "root" });
});

test("readBinding: numeric/size boundaries", () => {
  assert.equal(readBinding(bind({ depth: 64 }))?.depth, 64);
  assert.equal(readBinding(bind({ depth: 65 }))?.depth, undefined);
  assert.equal(readBinding(bind({ depth: 1.5 }))?.depth, undefined);
  assert.equal(readBinding(bind({ round: 1 }))?.round, 1);
  assert.equal(readBinding(bind({ round: 1.5 }))?.round, undefined);
  assert.equal(readBinding(bind({ persona: "a".repeat(128) }))?.persona?.length, 128);
  assert.equal(readBinding(bind({ persona: "a".repeat(129) }))?.persona, undefined);
  assert.equal(readBinding(bind({ persona: "é".repeat(65) }))?.persona, undefined); // 130 bytes
  assert.equal(readBinding(bind({ usage_sink: "/" + "a".repeat(4095) }))?.usage_sink?.length, 4096);
  assert.equal(readBinding(bind({ usage_sink: "/" + "a".repeat(4096) }))?.usage_sink, undefined);
  assert.equal(readBinding(bind({ usage_sink: "/a\0b" }))?.usage_sink, undefined);
  assert.equal(readBinding(bind({ shachar_version: "v".repeat(129) }))?.shachar_version, undefined);
});

test("buildBinding: defined fields only, JSON round-trips", () => {
  const b: Binding = { traceparent: TP, depth: 1, persona: undefined, round: 2 };
  const out = buildBinding(b);
  assert.deepEqual(out, { traceparent: TP, depth: 1, round: 2 });
  assert.deepEqual(JSON.parse(JSON.stringify(out)), out);
  assert.equal(Object.getPrototypeOf(out), Object.prototype);
  assert.deepEqual(readBinding(bind(out)), { traceparent: TP, depth: 1, round: 2 });
});

test("resolveMode: binding beats TRACEPARENT and TEVEL_SCHEDULER_RUN", () => {
  const env = { TRACEPARENT: TP, TEVEL_SCHEDULER_RUN: "r1" };
  const b: Binding = { depth: 2 };
  assert.deepEqual(resolveMode(env, b), { kind: "subagent", depth: 2, binding: b });
  assert.equal((resolveMode(env, {}) as { depth: number }).depth, 1);
});

test("resolveMode: scheduler by traceparent, by run id, else manual", () => {
  const m = resolveMode({ TRACEPARENT: TP }, undefined);
  assert.equal(m.kind, "scheduler");
  assert.equal(m.kind === "scheduler" && m.parent?.spanId, "0123456789abcdef");
  assert.deepEqual(resolveMode({ TEVEL_SCHEDULER_RUN: "r" }, undefined), { kind: "scheduler" });
  assert.deepEqual(resolveMode({ TRACEPARENT: "garbage", TEVEL_SCHEDULER_RUN: "r" }, undefined), { kind: "scheduler" });
  assert.deepEqual(resolveMode({ TRACEPARENT: "garbage", TEVEL_SCHEDULER_RUN: "" }, undefined), { kind: "manual" });
  assert.deepEqual(resolveMode({}, undefined), { kind: "manual" });
});

test("stuckSeconds", () => {
  const s = (v?: string) => stuckSeconds({ TEVEL_TELEMETRY_TOOL_STUCK_SECONDS: v });
  assert.equal(s(undefined), 600);
  assert.equal(s("abc"), 600);
  assert.equal(s("-5"), 600);
  assert.equal(s("1.5"), 600);
  assert.equal(s(""), 600);
  assert.equal(s("30"), 60);
  assert.equal(s("0"), 60);
  assert.equal(s(" 120 "), 120);
  assert.equal(s("60"), 60);
});

test("env functions do not mutate the env object", () => {
  const env = Object.freeze({ OTEL_EXPORTER_OTLP_ENDPOINT: "http://h", TRACEPARENT: TP });
  sdkDisabled(env);
  resolveMode(env, readBinding(env));
  stuckSeconds(env);
  assert.deepEqual({ ...env }, { OTEL_EXPORTER_OTLP_ENDPOINT: "http://h", TRACEPARENT: TP });
});

test("bindings: lotan-telemetry/1 (lotan_version) is read before tevel-telemetry/1 and written under the lotan namespace", () => {
  const both = {
    PI_SUBAGENT_EXTENSION_BINDINGS: JSON.stringify({
      "tevel-telemetry/1": { depth: 1, shachar_version: "old" },
      "lotan-telemetry/1": { depth: 2, lotan_version: "1.0.0", shachar_version: "ignored" },
    }),
  };
  assert.deepEqual(readBinding(both), { depth: 2, shachar_version: "1.0.0" });
  assert.deepEqual(readBinding(bind({ depth: 3, shachar_version: "0.7.0" })), { depth: 3, shachar_version: "0.7.0" });
  const b: Binding = { depth: 1, shachar_version: "1.0.0" };
  assert.deepEqual(buildBinding(b, "lotan"), { depth: 1, lotan_version: "1.0.0" });
  assert.deepEqual(buildBinding(b), { depth: 1, shachar_version: "1.0.0" });
});

test("namespace: LOTAN_TELEMETRY_NAMESPACE, else the user file's, else tevel", async () => {
  const { resolveNamespace } = await import("../src/attrs.ts");
  assert.equal(resolveNamespace({ LOTAN_TELEMETRY_NAMESPACE: "tevel" }, "lotan"), "tevel");
  assert.equal(resolveNamespace({ LOTAN_TELEMETRY_NAMESPACE: "bogus" }, "lotan"), "lotan");
  assert.equal(resolveNamespace({}, undefined), "tevel");
});
