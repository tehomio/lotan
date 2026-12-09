// Records what the stock pi-multi-pass 1.14.0 extension itself does with the
// policy files in rotation-vectors.json, so the Go resolver is checked against
// stock behaviour rather than against its own reading of it.
//
// Reproduce (the tarball is the artifact named in provenance.json):
//   mkdir scratch && cd scratch
//   curl -sSLO https://registry.npmjs.org/pi-multi-pass/-/pi-multi-pass-1.14.0.tgz
//   tar xzf pi-multi-pass-1.14.0.tgz
//   node probe.mjs ./package ../rotation-vectors.json     (Node >= 22.18)
//
// probe.mjs copies extensions/multi-sub.ts, appends one export line, and runs
// the extension's own loadEffectiveConfig, subProviderName and PoolManager on a
// scratch agent directory and project directory per case. No credential file
// is created and no network call is made.
import { register } from "node:module";
import { cpSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { pathToFileURL } from "node:url";

const [pkgDir, vectorsPath] = process.argv.slice(2);
if (!pkgDir || !vectorsPath) {
  console.error("usage: node probe.mjs <unpacked package dir> <rotation-vectors.json>");
  process.exit(2);
}

const scratch = mkdtempSync(join(tmpdir(), "stock-probe-"));
const pkg = join(scratch, "package");
cpSync(resolve(pkgDir), pkg, { recursive: true });
const source = readFileSync(join(pkg, "extensions", "multi-sub.ts"), "utf8");
const names = new Set();
for (const m of source.matchAll(/import\s+(type\s+)?\{([^}]*)\}\s+from\s+"(@[^"]+)"/g)) {
  if (m[1]) continue;
  for (const n of m[2].split(",")) {
    const bare = n.trim().split(" as ")[0].trim();
    if (bare && !bare.startsWith("type ")) names.add(bare);
  }
}
process.env.STUB_NAMES = [...names].join(",");
writeFileSync(
  join(pkg, "extensions", "stock-probe.ts"),
  source + "\nexport { loadEffectiveConfig, PoolManager, subProviderName };\n",
);
register(pathToFileURL(join(import.meta.dirname, "hooks.mjs")), import.meta.url);
delete process.env.MULTI_SUB;
const stock = await import(pathToFileURL(join(pkg, "extensions", "stock-probe.ts")));

const doc = JSON.parse(readFileSync(vectorsPath, "utf8"));
for (const c of doc.cases) {
  const agent = mkdtempSync(join(scratch, "agent-"));
  const project = mkdtempSync(join(scratch, "project-"));
  if (c.global !== null) writeFileSync(join(agent, "multi-pass.json"), c.global);
  if (c.project !== null) {
    mkdirSync(join(project, ".pi"));
    writeFileSync(join(project, ".pi", "multi-pass.json"), c.project);
  }
  process.env.PI_AGENT_DIR_STUB = agent;
  const effective = stock.loadEffectiveConfig(project);
  const manager = new stock.PoolManager({});
  manager.loadPools(effective.pools);
  const config = { chains: effective.chains, pools: effective.pools };
  const poolOf = {};
  const successors = {};
  for (const pool of effective.pools) {
    for (const member of pool.members) {
      poolOf[member] = manager.getPoolForProvider(member)?.name ?? null;
      const plan = manager.buildFailoverPlan({ provider: member, id: "m" }, config, { hasAuth: () => true });
      successors[member] = plan.candidates.filter((x) => x.source === "pool").map((x) => x.provider);
    }
  }
  c.stock = {
    subscriptions: effective.subscriptions.map((s) => stock.subProviderName(s)),
    pools: effective.pools.map((p) => ({
      name: p.name,
      baseProvider: p.baseProvider,
      enabled: p.enabled,
      strategy: p.strategy ?? null,
      members: p.members,
    })),
    poolOf,
    successors,
  };
}
writeFileSync(vectorsPath, JSON.stringify(doc, null, 2) + "\n");
rmSync(scratch, { recursive: true, force: true });
