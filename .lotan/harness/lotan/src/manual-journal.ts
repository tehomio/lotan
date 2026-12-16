// One metadata-only journal per manual molecule root. The Go baseline importer owns the wire
// schema and the fold; this adapter only records observations and hands off the closed file.
import { appendFileSync, closeSync, openSync, unlinkSync } from "node:fs";
import { join } from "node:path";
import { parseDetail } from "./contract.ts";
import type { Env } from "./env.ts";
import type { LocalLogReporter } from "./locallog.ts";
import { findOnPath, type Runner } from "./lookups.ts";
import { withBudget } from "./otel.ts";
import type { PositionTracker, Report, WorkflowNode } from "./tracker.ts";
import type { ChatInfo, RollUp } from "./usage.ts";

export const HUMAN_QUESTION_TOOLS: readonly string[] = ["ask_user_question"];

const ROOT = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;
const TOKEN = /^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$/;
const MODEL = /^[A-Za-z0-9][A-Za-z0-9._:+-]{0,127}(\/[A-Za-z0-9][A-Za-z0-9._:+-]{0,127})?$/;
const OUTCOMES = new Set(["completed", "superseded", "blocked", "exhausted", "abandoned"]);

type Chat = Partial<Pick<ChatInfo, "provider" | "requestModel" | "effort">> & { tier?: string };
type Event = "run.spawned" | "worker.started" | "worker.phase" | "input.requested" | "input.answered" | "worker.usage" | "worker.finished";

interface Deps {
  now: () => number;
  randomHex: (bytes: number) => string;
  sinkDir: string;
  run: Runner;
  env: Env;
  localLogReport: LocalLogReporter;
  lotanVersion?: string;
  harnessName: string;
  harnessVersion?: string;
  humanQuestionTools?: readonly string[];
  persona: () => string;
  rollup: RollUp;
}

interface Root {
  mol: string;
  bead: string;
  spawn: string;
  path: string;
  fd: number;
  seq: number;
  questions: Set<string>;
  failed: boolean;
}

function token(v: string | undefined, pattern = TOKEN): string | undefined {
  return v !== undefined && pattern.test(v) ? v : undefined;
}

// The importer accepts typed position fields, not raw detail, domain, or arbitrary tokens.
function extraPosition(detail: string): Map<string, string> {
  const fields = new Map<string, string>();
  for (const match of detail.matchAll(/(?:^|\s)(mol|parent|lane|packages)=([^\s]*)/g)) fields.set(match[1]!, match[2]!);
  return fields;
}

function positionPackages(raw: string | undefined): number | undefined {
  if (raw === undefined || !/^\d+$/.test(raw)) return undefined;
  const n = Number(raw);
  return Number.isSafeInteger(n) ? n : undefined;
}

function phaseData(r: Report, w: WorkflowNode, detail: ReturnType<typeof parseDetail>, fields: Map<string, string>): Record<string, unknown> {
  const lane = fields.get("lane");
  return {
    phase: r.phase,
    line: r.seq,
    mol: w.mol,
    parent: w.parentStep ?? "",
    step: detail.step ?? undefined,
    arm: detail.arm ?? undefined,
    lane: lane === "direct" || lane === "single" || lane === "multi" ? lane : undefined,
    packages: positionPackages(fields.get("packages")),
    outcome: detail.outcome !== null && OUTCOMES.has(detail.outcome) ? detail.outcome : undefined,
  };
}

function topLevel(w: WorkflowNode | undefined, tracker: PositionTracker): WorkflowNode | undefined {
  // Parents always point back to an earlier node (resolve runs before opening a workflow).
  while (w !== undefined) {
    const p = w.parent;
    if (p.kind === "worker") return w.parentStep === null ? w : undefined;
    const mol = p.kind === "workflow" ? p.mol : tracker.steps()[p.step]?.mol;
    w = mol == null ? undefined : tracker.workflowOf(mol);
  }
  return undefined;
}

export class ManualJournal {
  private readonly tools: Set<string>;
  private readonly open = new Map<string, Root>();
  private readonly invalid = new Set<string>();
  private readonly questions = new Map<string, Root>();
  private readonly handoffs = new Set<Promise<void>>();
  private chat: Chat = {};
  private current?: Root;

  constructor(privateDeps: Deps) {
    this.deps = privateDeps;
    this.tools = new Set(privateDeps.humanQuestionTools ?? HUMAN_QUESTION_TOOLS);
  }

  private readonly deps: Deps;

  observeChat(chat: Chat): void {
    for (const k of ["provider", "requestModel", "effort", "tier"] as const) {
      const v = token(chat[k], k === "requestModel" ? MODEL : TOKEN);
      if (v !== undefined) this.chat[k] = v;
    }
  }

  position(r: Report, tracker: PositionTracker): void {
    try {
      this.recordPosition(r, tracker);
    } catch {
      // A journal failure must not prevent the traces from consuming this report.
    } finally {
      const mol = tracker.current()?.mol;
      const top = mol == null ? undefined : topLevel(tracker.workflowOf(mol), tracker);
      this.current = top === undefined ? undefined : this.open.get(top.mol);
    }
  }

  private recordPosition(r: Report, tracker: PositionTracker): void {
    const fields = extraPosition(r.detail);
    if (!this.validPositionMolecule(fields)) return;
    const detail = parseDetail(r.detail);
    const w = detail.mol === null ? undefined : tracker.workflowOf(detail.mol);
    if (w === undefined) return;
    const top = topLevel(w, tracker);
    if (top === undefined) return;
    const root = this.rootForReport(r, w, top, fields.get("parent"));
    if (root === undefined) return;
    this.append(root, r.time, "worker.phase", phaseData(r, w, detail, fields));
    if (top === w && top.endReport === r.seq - 1) this.finish(root, r.time);
  }

  private rootForReport(r: Report, w: WorkflowNode, top: WorkflowNode, parent: string | undefined): Root | undefined {
    if (top !== w || top.firstReport !== r.seq - 1) return this.open.get(top.mol);
    // An unresolved nonempty parent token is not an independent root.
    return parent ? undefined : this.start(top, r.time);
  }

  private validPositionMolecule(fields: Map<string, string>): boolean {
    const mol = fields.get("mol");
    if (mol === undefined || mol === "") return false;
    if (ROOT.test(mol)) return true;
    if (!fields.get("parent") && !this.invalid.has(mol)) {
      this.invalid.add(mol);
      this.report(this.deps.sinkDir, "invalid-root");
    }
    return false;
  }

  questionStart(id: string, tool: string, time: number): void {
    const root = this.current;
    if (root === undefined || root.failed || !this.tools.has(tool) || this.questions.has(id)) return;
    if (!this.append(root, time, "input.requested")) return;
    this.questions.set(id, root);
    root.questions.add(id);
  }

  questionEnd(id: string, time: number): void {
    const root = this.questions.get(id);
    if (root === undefined) return;
    this.questions.delete(id);
    root.questions.delete(id);
    this.append(root, time, "input.answered");
  }

  async shutdown(budgetMs = 10_000): Promise<void> {
    const time = this.deps.now();
    for (const root of this.open.values()) this.finish(root, time);
    await withBudget(Promise.all(this.handoffs), budgetMs);
  }

  private start(w: WorkflowNode, time: number): Root | undefined {
    const spawn = this.deps.randomHex(4);
    if (!/^[a-f0-9]{8}$/.test(spawn)) return undefined;
    const path = join(this.deps.sinkDir, `manual-${w.mol}-${process.pid}-${spawn}.jsonl`);
    let fd: number;
    try {
      fd = openSync(path, "wx", 0o600);
    } catch {
      this.report(path, "open-failed");
      return undefined;
    }
    const root = { mol: w.mol, bead: w.bead ?? "", spawn, path, fd, seq: 0, questions: new Set<string>(), failed: false };
    this.open.set(w.mol, root);
    this.deps.rollup.openSegment(root.mol);
    // The accepted wire schema requires these keys; explicit unknowns are not guessed identities.
    this.append(root, time, "run.spawned", {
      spawn,
      persona: token(this.deps.persona()) ?? "unknown",
      provider: this.chat.provider ?? "unknown",
      model: this.chat.requestModel ?? "unknown",
      effort: this.chat.effort ?? "unknown",
      tier: this.chat.tier ?? "unknown",
      shachar_version: token(this.deps.lotanVersion), // the run-record fingerprint wire name (events.RunSpawnedShacharVersionKey)
      harness: { name: this.deps.harnessName, version: token(this.deps.harnessVersion) ?? "unknown" },
    });
    this.append(root, time, "worker.started", { spawn });
    return root;
  }

  private append(root: Root, time: number, event: Event, data?: Record<string, unknown>): boolean {
    if (root.failed) return false;
    try {
      const ts = new Date(time).toISOString().replace(".000Z", "Z");
      const actor = event === "run.spawned" ? "scheduler" : event === "input.answered" ? "human" : "worker";
      appendFileSync(root.fd, JSON.stringify({
        seq: root.seq + 1, ts, run: `manual-${root.mol}`, actor, event,
        data: { molecule_root: root.mol, goal_bead: root.bead, ...data },
      }) + "\n");
      root.seq++;
      return true;
    } catch {
      this.fail(root, "append-failed");
      return false;
    }
  }

  private finish(root: Root, time: number): void {
    this.open.delete(root.mol);
    if (this.current === root) this.current = undefined;
    // If a tool outlives the root, cap its input interval at the root boundary. The importer
    // requires worker.finished to be last, and a later answer cannot go to a different root.
    for (const id of root.questions) this.questionEnd(id, time);
    try {
      const usage = this.deps.rollup.closeSegment(root.mol, token(this.deps.persona()) ?? "unknown",
        this.deps.harnessName, token(this.deps.harnessVersion) ?? "unknown");
      this.append(root, time, "worker.usage", { ...usage, spawn: root.spawn });
      this.append(root, time, "worker.finished", { spawn: root.spawn });
    } catch {
      this.fail(root, "finish-failed");
    }
    try {
      closeSync(root.fd);
    } catch {
      this.fail(root, "close-failed");
    }
    if (root.failed) return;
    const pending = this.handoff(root.path);
    this.handoffs.add(pending);
    void pending.then(() => this.handoffs.delete(pending));
  }

  private async handoff(path: string): Promise<void> {
    try {
      const executable = findOnPath("lotan", this.deps.env);
      if (executable !== undefined) {
        const result = await this.deps.run(executable, ["baseline", "fold", "--manual-journal", path], { timeoutMs: 10_000 });
        if (result.code === 0) {
          unlinkSync(path);
          return;
        }
      }
    } catch {
      // Never include subprocess output, which can contain arbitrary text.
    }
    this.report(path, "fold-failed; journal retained");
  }

  private fail(root: Root, rule: string): void {
    if (root.failed) return;
    root.failed = true;
    this.report(root.path, rule);
  }

  private report(path: string, rule: string): void {
    try {
      this.deps.localLogReport({ path, rule: `manual-journal: ${rule}` });
    } catch {
      // Local reporting is best effort too.
    }
  }
}
