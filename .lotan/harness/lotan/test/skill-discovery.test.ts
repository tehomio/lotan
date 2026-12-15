// Tests for src/skill-discovery.ts: which Lotan skill lifecycle wrappers Pi is offered.
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import {
  AUTHORING_SKILL,
  CONTEXT_AUTHORING_SKILL,
  GENERATED_MARKER,
  LEGACY_GENERATED_MARKER,
  LIFECYCLE_SKILLS,
  legacySkillName,
  PERSONA_AUTHORING_SKILL,
  privateWrapperPath,
  registerSkillDiscovery,
} from "../src/skill-discovery.ts";

function put(root: string, rel: string, text = "x\n"): void {
  mkdirSync(dirname(join(root, rel)), { recursive: true });
  writeFileSync(join(root, rel), text);
}

/** A user-scope install under <tmp>/home and an unrelated project directory below it. */
function userInstall(): { home: string; project: string; cleanup: () => void } {
  const base = mkdtempSync(join(tmpdir(), "skill-discovery-"));
  const home = join(base, "home");
  put(home, ".lotan/adapters/adapter.toml");
  for (const name of LIFECYCLE_SKILLS) {
    put(home, `.lotan/skills/${name}.md`);
    put(home, `.lotan/pi-resources/skills/${name}/SKILL.md`, `---\n---\n${GENERATED_MARKER}\n`);
  }
  const project = join(home, "scratch", "empty");
  mkdirSync(project, { recursive: true });
  return { home, project, cleanup: () => rmSync(base, { recursive: true, force: true }) };
}

/** An install made before the rename: .shachar/ core and shachar-* wrapper names. */
function legacyInstall(): { home: string; project: string; cleanup: () => void } {
  const base = mkdtempSync(join(tmpdir(), "skill-discovery-legacy-"));
  const home = join(base, "home");
  put(home, ".shachar/adapters/adapter.toml");
  for (const name of LIFECYCLE_SKILLS.map(legacySkillName)) {
    put(home, `.shachar/skills/${name}.md`);
    put(home, `.shachar/pi-resources/skills/${name}/SKILL.md`, `---\n---\n${LEGACY_GENERATED_MARKER}\n`);
  }
  const project = join(home, "scratch", "empty");
  mkdirSync(project, { recursive: true });
  return { home, project, cleanup: () => rmSync(base, { recursive: true, force: true }) };
}

function discover(home: string, cwd: string): { result: unknown; warnings: string[] } {
  const warnings: string[] = [];
  let handler: ((event: unknown, ctx: unknown) => unknown) | undefined;
  registerSkillDiscovery(
    { on: (event, h) => { if (event === "resources_discover") handler = h; } },
    { home: () => home, warn: (line) => warnings.push(line) },
  );
  return { result: handler!({ type: "resources_discover", cwd, reason: "startup" }, {}), warnings };
}

test("outside any repository every valid user-scope lifecycle wrapper is offered", () => {
  const { home, project, cleanup } = userInstall();
  try {
    assert.deepEqual(discover(home, project), {
      result: { skillPaths: LIFECYCLE_SKILLS.map((name) => privateWrapperPath(home, name)) },
      warnings: [],
    });
  } finally {
    cleanup();
  }
});

test("a legacy .shachar install made before the rename is still offered its shachar-* wrappers", () => {
  const { home, project, cleanup } = legacyInstall();
  try {
    assert.deepEqual(discover(home, project), {
      result: { skillPaths: LIFECYCLE_SKILLS.map((name) => privateWrapperPath(home, legacySkillName(name), ".shachar")) },
      warnings: [],
    });
  } finally {
    cleanup();
  }
});

const REPO_MARKERS: Array<[string, string]> = [
  ["canonical .agents wrapper", `.agents/skills/${AUTHORING_SKILL}/SKILL.md`],
  ["legacy .agents wrapper", `.agents/skills/${legacySkillName(AUTHORING_SKILL)}/SKILL.md`],
  ["canonical core adapter", ".lotan/adapters/adapter.toml"],
  ["legacy core adapter", ".shachar/adapters/adapter.toml"],
];
for (const [label, marker] of REPO_MARKERS) {
  test(`inside a repository install (${label}) nothing is offered: stock Pi discovers the repo wrapper`, () => {
    const { home, project, cleanup } = userInstall();
    try {
      put(join(home, "scratch"), marker);
      assert.deepEqual(discover(home, project), { result: undefined, warnings: [] });
    } finally {
      cleanup();
    }
  });
}

for (const router of [PERSONA_AUTHORING_SKILL, CONTEXT_AUTHORING_SKILL]) {
  for (const [core, name] of [[".lotan", router], [".shachar", legacySkillName(router)]]) {
    test(`a repository carrying only the ${core}/skills/${name} router source is still a repository install`, () => {
      const { home, project, cleanup } = userInstall();
      try {
        put(join(home, "scratch"), `${core}/skills/${name}.md`);
        assert.deepEqual(discover(home, project), { result: undefined, warnings: [] });
      } finally {
        cleanup();
      }
    });
  }
}

test("an absent slot offers nothing silently; a damaged one warns", () => {
  const { home, project, cleanup } = userInstall();
  try {
    rmSync(join(home, ".lotan/pi-resources"), { recursive: true });
    assert.deepEqual(discover(home, project), { result: undefined, warnings: [] });
    put(home, `.lotan/pi-resources/skills/${AUTHORING_SKILL}/SKILL.md`, "my own skill\n");
    const { result, warnings } = discover(home, project);
    assert.equal(result, undefined);
    assert.equal(warnings.length, 1);
  } finally {
    cleanup();
  }
});

test("a damaged slot is omitted with one warning while the valid wrappers are still offered", () => {
  const { home, project, cleanup } = userInstall();
  try {
    put(home, `.lotan/pi-resources/skills/lotan-skill-create/SKILL.md`, "my own skill\n");
    rmSync(join(home, ".lotan/skills/lotan-skill-eval.md"));
    const { result, warnings } = discover(home, project);
    assert.deepEqual(result, {
      skillPaths: LIFECYCLE_SKILLS.filter((n) => n !== "lotan-skill-create" && n !== "lotan-skill-eval").map((name) => privateWrapperPath(home, name)),
    });
    assert.equal(warnings.length, 1);
  } finally {
    cleanup();
  }
});

for (const [label, dirName] of [["canonical", "lotan-skill-audit"], ["legacy", legacySkillName("lotan-skill-audit")]]) {
  test(`a user-level ~/.agents/skills ${label} copy shadows only that skill`, () => {
    const { home, project, cleanup } = userInstall();
    try {
      put(home, `.agents/skills/${dirName}/SKILL.md`);
      const { result, warnings } = discover(home, project);
      assert.deepEqual(result, {
        skillPaths: LIFECYCLE_SKILLS.filter((n) => n !== "lotan-skill-audit").map((name) => privateWrapperPath(home, name)),
      });
      assert.deepEqual(warnings, []);
    } finally {
      cleanup();
    }
  });
}
