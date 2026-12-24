// Tests for src/skill-discovery.ts: rendered skill suite discovery through resources_discover.
import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, dirname, join } from "node:path";
import type { LotanPaths, Runner } from "../src/lookups.ts";
import { registerSkillDiscovery } from "../src/skill-discovery.ts";

function put(root: string, rel: string, text = "x\n"): void {
  mkdirSync(dirname(join(root, rel)), { recursive: true });
  writeFileSync(join(root, rel), text);
}

function makeFixture(): {
  base: string;
  home: string;
  bin: string;
  userRendered: string;
  repoRendered: string;
  repo: string;
  cleanup: () => void;
} {
  const base = mkdtempSync(join(tmpdir(), "skill-discovery-"));
  const home = join(base, "home");
  const bin = join(base, "bin");
  const userRendered = join(home, ".lotan", "user-assets", "rendered");
  const repoRendered = join(home, ".lotan", "repos", "abc", "rendered");
  const repo = join(base, "consumer");
  mkdirSync(bin, { recursive: true });
  for (const tool of ["lotan", "git"]) {
    const p = join(bin, tool);
    writeFileSync(p, "#!/bin/sh\n");
    chmodSync(p, 0o755);
  }
  for (const name of ["lotan-build", "lotan-research", "lotan-skill-author"]) {
    put(userRendered, `.agents/skills/${name}/SKILL.md`, `# user ${name}\n`);
    put(repoRendered, `.agents/skills/${name}/SKILL.md`, `# repo ${name}\n`);
  }
  put(repoRendered, ".agents/skills/repo-only/SKILL.md", "# repo-only\n");
  mkdirSync(repo, { recursive: true });
  return { base, home, bin, userRendered, repoRendered, repo, cleanup: () => rmSync(base, { recursive: true, force: true }) };
}

function makeRunner(opts: {
  paths?: LotanPaths | "fail";
  gitTop?: string;
  remotes?: string;
}): Runner {
  return async (file, args) => {
    const tool = basename(file);
    if (tool === "lotan") {
      if (opts.paths === undefined || opts.paths === "fail") return { code: 1, stdout: "" };
      return { code: 0, stdout: JSON.stringify(opts.paths) };
    }
    if (tool === "git") {
      if (args.includes("--show-toplevel")) {
        return opts.gitTop === undefined ? { code: 128, stdout: "" } : { code: 0, stdout: `${opts.gitTop}\n` };
      }
      if (args.includes("--get-regexp")) {
        return opts.remotes === undefined ? { code: 1, stdout: "" } : { code: 0, stdout: opts.remotes };
      }
    }
    return { code: 1, stdout: "" };
  };
}

async function discover(
  home: string,
  cwd: string,
  env: Record<string, string | undefined>,
  run: Runner,
): Promise<unknown> {
  let handler: ((event: unknown, ctx: unknown) => unknown) | undefined;
  registerSkillDiscovery(
    { on: (event, h) => { if (event === "resources_discover") handler = h; } },
    { home: () => home, env, run },
  );
  return await handler!({ type: "resources_discover", cwd, reason: "startup" }, {});
}

// @spec-ref: openspec/specs/lotan/harness/spec.md#Lotan offers the rendered skill suite outside the source repository
test("source scope from lookup offers nothing", async () => {
  const f = makeFixture();
  try {
    const run = makeRunner({ paths: { scope: "source", rendered_root: f.repo }, gitTop: f.repo });
    assert.equal(await discover(f.home, f.repo, { PATH: f.bin }, run), undefined);
  } finally {
    f.cleanup();
  }
});

test("source scope fallback (lookup fails, marker + tehomio/lotan upstream) offers nothing", async () => {
  const f = makeFixture();
  try {
    put(f.repo, "internal/payload/gen/main.go", "package main\n");
    const run = makeRunner({
      paths: "fail",
      gitTop: f.repo,
      remotes: "remote.origin.url git@github.com:fork/lotan.git\nremote.upstream.url https://github.com/tehomio/lotan.git\n",
    });
    assert.equal(await discover(f.home, f.repo, { PATH: f.bin }, run), undefined);
  } finally {
    f.cleanup();
  }
});

test("forged internal/payload/gen/main.go without tehomio/lotan remote falls back to user render", async () => {
  const f = makeFixture();
  try {
    put(f.repo, "internal/payload/gen/main.go", "package main\n");
    const run = makeRunner({
      paths: "fail",
      gitTop: f.repo,
      remotes: "remote.origin.url https://github.com/evil/lotan.git\n",
    });
    assert.deepEqual(await discover(f.home, f.repo, { PATH: f.bin }, run), {
      skillPaths: ["lotan-build", "lotan-research", "lotan-skill-author"].map((n) => join(f.userRendered, ".agents", "skills", n)),
    });
  } finally {
    f.cleanup();
  }
});

test("LOTAN_RENDERED_ROOT offers nothing", async () => {
  const f = makeFixture();
  try {
    const run = makeRunner({ paths: { scope: "consumer", rendered_root: f.repoRendered }, gitTop: f.repo });
    assert.equal(await discover(f.home, f.repo, { PATH: f.bin, LOTAN_RENDERED_ROOT: f.repoRendered }, run), undefined);
  } finally {
    f.cleanup();
  }
});

test("consumer with committed .agents/skills/lotan-build/SKILL.md gets every rendered skill except lotan-build", async () => {
  const f = makeFixture();
  try {
    put(f.repo, ".agents/skills/lotan-build/SKILL.md", "# committed\n");
    const subdir = join(f.repo, "pkg", "sub");
    mkdirSync(subdir, { recursive: true });
    const run = makeRunner({ paths: { scope: "consumer", rendered_root: f.repoRendered }, gitTop: f.repo });
    assert.deepEqual(await discover(f.home, subdir, { PATH: f.bin }, run), {
      skillPaths: ["lotan-research", "lotan-skill-author", "repo-only"].map((n) => join(f.repoRendered, ".agents", "skills", n)),
    });
  } finally {
    f.cleanup();
  }
});

test("consumer repo carrying a forged .lotan/adapters/adapter.toml still gets its rendered skills", async () => {
  const f = makeFixture();
  try {
    put(f.repo, ".lotan/adapters/adapter.toml", "version = 1\n");
    const run = makeRunner({ paths: { scope: "consumer", rendered_root: f.repoRendered }, gitTop: f.repo });
    assert.deepEqual(await discover(f.home, f.repo, { PATH: f.bin }, run), {
      skillPaths: ["lotan-build", "lotan-research", "lotan-skill-author", "repo-only"].map((n) => join(f.repoRendered, ".agents", "skills", n)),
    });
  } finally {
    f.cleanup();
  }
});

test("lookup failure offers the user render", async () => {
  const f = makeFixture();
  try {
    const run = makeRunner({ paths: "fail", gitTop: f.repo });
    assert.deepEqual(await discover(f.home, f.repo, { PATH: f.bin }, run), {
      skillPaths: ["lotan-build", "lotan-research", "lotan-skill-author"].map((n) => join(f.userRendered, ".agents", "skills", n)),
    });
  } finally {
    f.cleanup();
  }
});
