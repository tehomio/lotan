// Module-loader hooks for probe.mjs: every bare import of the stock extension
// (the Pi SDK and third-party packages) resolves to an inert stub module, so
// the extension's own policy functions load without Pi. The one stub that
// matters is getAgentDir, which returns the scratch directory probe.mjs sets
// in PI_AGENT_DIR_STUB; Pi's own getAgentDir is not part of the inspected
// artifact.
import { builtinModules } from "node:module";

const inert = () =>
  "new Proxy(function () {}, { get: (_t, p) => (p === 'prototype' ? {} : undefined), apply: () => undefined, construct: () => ({}) })";

export async function resolve(specifier, context, next) {
  const local = specifier.startsWith(".") || specifier.startsWith("file:") || specifier.startsWith("/");
  if (local || specifier.startsWith("node:") || builtinModules.includes(specifier)) {
    return next(specifier, context);
  }
  return { url: "stub:" + specifier, shortCircuit: true };
}

export async function load(url, context, next) {
  if (!url.startsWith("stub:")) return next(url, context);
  const names = (process.env.STUB_NAMES || "").split(",").filter(Boolean);
  const exports = names.map((n) =>
    n === "getAgentDir"
      ? "export const getAgentDir = () => process.env.PI_AGENT_DIR_STUB;"
      : `export const ${n} = ${inert()};`,
  );
  exports.push(`export default ${inert()};`);
  return { format: "module", source: exports.join("\n"), shortCircuit: true };
}
