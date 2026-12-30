// Builds the standalone Pi (ESM) and Antigravity (CommonJS command) Lotan bundles.
// Both carry their OpenTelemetry dependencies and are generated, gitignored outputs.
// The payload generator runs this before collecting the user-scope harness assets.
//
//   node build.mjs           write both bundles (mise run harness-telemetry:bundle)
//   node build.mjs --check   rebuild and compare both bundles, failing on drift or absence
//
// The output bytes depend only on the tracked adapter source, package-lock.json and the pinned
// toolchain (esbuild): no timestamp, absolute path, host name or random value.
//
// The first lines of the output are the banner: a generated-file notice naming the rebuild command,
// then REQUIRE_SHIM. The shim gives the CommonJS modules inlined into the ESM bundle (@grpc/grpc-js
// and its dependencies require node built-ins such as http2 at run time) a `require`: esbuild's
// __require helper uses a `require` in scope and otherwise throws "Dynamic require ... is not
// supported" under native ESM. It is a `var` so it may also redeclare the `require` parameter of the
// CommonJS wrapper the harness's loader (jiti) evaluates the bundle in.
import { mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import * as esbuild from "esbuild";

/** The adapter source directory (this file's directory). */
export const SOURCE_DIR = dirname(fileURLToPath(import.meta.url));
/** Where the generated bundle is written and read. */
export const BUNDLE_PATH = join(SOURCE_DIR, "..", "pi", "extensions", "lotan", "index.js");
export const AGY_BUNDLE_PATH = join(SOURCE_DIR, "..", "gemini", "plugins", "lotan", "index.cjs");
export const REBUILD_COMMAND = "mise run harness-telemetry:bundle";
/** The banner lines after the notice: a `require` for the inlined CommonJS modules (see header). */
export const REQUIRE_SHIM = [
  `import { createRequire as __lotanCreateRequire } from "node:module";`,
  `var require = __lotanCreateRequire(import.meta.url);`,
];

/** The banner: the generated-file notice line, then REQUIRE_SHIM (no trailing newline). */
export function banner() {
  return [
    `// GENERATED from .lotan/harness/lotan by build.mjs; do not edit. Rebuild: ${REBUILD_COMMAND}`,
    ...REQUIRE_SHIM,
  ].join("\n");
}

// @opentelemetry/otlp-grpc-exporter-base's ESM build loads @grpc/grpc-js via
// createRequire(import.meta.url), which esbuild cannot statically inline into a
// standalone bundle. Its CJS entry uses plain require("@grpc/grpc-js") and bundles cleanly.
const otlpGrpcCjsPlugin = {
  name: "otlp-grpc-exporter-base-cjs",
  setup(b) {
    b.onResolve({ filter: /^@opentelemetry\/otlp-grpc-exporter-base$/ }, (args) => {
      if (args.kind === "require-call") return null;
      return b.resolve(args.path, { resolveDir: args.resolveDir, kind: "require-call" });
    });
  },
};

/** Builds the bundle from `root` into `outfile`. */
export async function build(outfile = BUNDLE_PATH, root = SOURCE_DIR, agy = false) {
  mkdirSync(dirname(outfile), { recursive: true });
  await esbuild.build({
    absWorkingDir: root,
    entryPoints: [agy ? "src/agy-main.ts" : "index.ts"],
    outfile,
    bundle: true,
    platform: "node",
    format: agy ? "cjs" : "esm",
    target: "node20",
    minify: false,
    sourcemap: false,
    legalComments: "eof",
    external: ["@earendil-works/pi-coding-agent"],
    mainFields: ["module", "main"],
    plugins: [otlpGrpcCjsPlugin],
    banner: { js: agy ? banner().split("\n")[0] : banner() },
    logLevel: "warning",
  });
  return outfile;
}

/**
 * The one comparison helper the bundle test and `--check` share: undefined when the bytes are
 * identical, else a message naming the path, saying it differs from a fresh build, and giving the
 * first differing byte, both lengths and the rebuild command.
 */
export function compareBundles(built, existing, existingPath = BUNDLE_PATH) {
  if (Buffer.compare(built, existing) === 0) return undefined;
  let i = 0;
  while (i < built.length && i < existing.length && built[i] === existing[i]) i++;
  return `${existingPath} differs from a fresh build (first difference at byte ${i}; fresh build ${built.length} bytes, file ${existing.length}); run: ${REBUILD_COMMAND}`;
}

/** Rebuilds into a temporary directory and compares with the file at `existingPath`. */
export async function check(existingPath = BUNDLE_PATH, root = SOURCE_DIR, agy = false) {
  const dir = mkdtempSync(join(tmpdir(), "lotan-telemetry-bundle-"));
  try {
    const out = await build(join(dir, agy ? "index.cjs" : "index.js"), root, agy);
    let existing;
    try {
      existing = readFileSync(existingPath);
    } catch {
      return `${existingPath} is missing; run: ${REBUILD_COMMAND}`;
    }
    return compareBundles(readFileSync(out), existing, existingPath);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

/** Whether this file is the process's entry script; argv[1] is resolved, as import.meta.url already is. */
function isEntryScript() {
  if (process.argv[1] === undefined) return false;
  try {
    return realpathSync(process.argv[1]) === fileURLToPath(import.meta.url);
  } catch {
    return false;
  }
}

if (isEntryScript()) {
  for (const [path, agy] of [[BUNDLE_PATH, false], [AGY_BUNDLE_PATH, true]]) {
    if (process.argv.includes("--check")) {
      const problem = await check(path, SOURCE_DIR, agy);
      if (problem !== undefined) {
        process.stderr.write(`${problem}\n`);
        process.exit(1);
      }
      process.stdout.write(`${path} matches a fresh build\n`);
    } else {
      const out = await build(path, SOURCE_DIR, agy);
      process.stdout.write(`wrote ${out}\n`);
    }
  }
}
