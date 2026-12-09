// Shared fixture loaders for the harness telemetry adapter tests.
//
// House rules every module in this package follows (the harness loads the
// extension through jiti and the tests run under node's type stripping):
//   - import local modules with explicit `.ts` extensions;
//   - use `import type` for types (verbatimModuleSyntax);
//   - no enums, namespaces or constructor parameter properties (erasable TS only);
//   - no barrel / re-export file.
//
// The Go fixtures are read from disk at call time; values are never re-typed.
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import type { OTLPFile } from "../src/otlpfile.ts";

// test/ -> lotan -> harness -> .shachar -> repo root
const repoRoot = new URL("../../../../", import.meta.url);

export const contractVectorsPath: string = fileURLToPath(
  new URL("internal/telemetry/testdata/contract-vectors.json", repoRoot),
);
export const workflowTreesPath: string = fileURLToPath(
  new URL("internal/sessiontrace/testdata/workflow-trees.json", repoRoot),
);
// The shared Go/TypeScript contract of the user OTLP config file (design D1).
export const otlpVectorsPath: string = fileURLToPath(
  new URL("internal/telemetry/testdata/otlp-config-vectors.json", repoRoot),
);

// The shared Go/TypeScript agreement on the extended user file (contract user-file-format).
export const userVectorsPath: string = fileURLToPath(
  new URL("internal/telemetry/testdata/user-config-vectors.json", repoRoot),
);

/**
 * A readOTLPFile dependency for tests that construct the adapter themselves: no user config file.
 * Without it the default reader would read the operator's real ~/.config/shachar/otlp.env.
 */
export const NO_OTLP_FILE = (): OTLPFile => ({ path: "" });

export interface DetailTokens {
  step: string | null;
  mol: string | null;
  arm: string | null;
  parent: string | null;
  domain: string | null;
  bead: string | null;
  outcome: string | null;
}

export interface ContractVectors {
  description: string;
  samples: Record<string, string>;
  span_ids: { trace_id: string; identity: string; span_id: string }[];
  details: { detail: string; tokens: DetailTokens }[];
  safe_tokens: { token: string; ok: boolean }[];
  preamble_details: { form: string; detail: string }[];
  position_lines: { form: string; line: string; phase: string; tokens: DetailTokens }[];
}

export interface TreeVectorSpan {
  key: string;
  name: string;
  parent: string;
  start: number;
  end: number | "session_end";
  attrs: Record<string, string | number>;
}

export interface TreeVector {
  name: string;
  reports: { phase: string; detail: string }[];
  spans: TreeVectorSpan[];
  current: (string | null)[];
  metrics: { name: string; attrs: Record<string, string>; value: number }[];
}

export interface WorkflowTrees {
  description: string;
  vectors: TreeVector[];
}

export function loadContractVectors(): ContractVectors {
  return JSON.parse(readFileSync(contractVectorsPath, "utf8")) as ContractVectors;
}

export function loadWorkflowTrees(): WorkflowTrees {
  return JSON.parse(readFileSync(workflowTreesPath, "utf8")) as WorkflowTrees;
}

export interface OTLPVectorValue {
  value: string;
  source: "env" | "file";
}

export interface OTLPVectorCase {
  name: string;
  env: Record<string, string>;
  file: { content: string; mode: string; content_repeat?: number } | null;
  expect: {
    refusal: string | null;
    effective: Record<string, OTLPVectorValue>;
    traces_url: string | null;
    headers: Record<string, string> | null;
  };
}

export interface OTLPVectors {
  description: string;
  paths: { name: string; env: Record<string, string>; path: string }[];
  cases: OTLPVectorCase[];
  endpoint_cases: { name: string; endpoint: string; allowed: boolean }[];
}

export function loadOTLPVectors(): OTLPVectors {
  return JSON.parse(readFileSync(otlpVectorsPath, "utf8")) as OTLPVectors;
}

export interface UserVectorCase {
  name: string;
  content: string;
  env: Record<string, string>;
  expect: {
    refused: boolean;
    rule?: string;
    disabled: boolean;
    sdk_disabled: boolean;
    local_log_max_bytes: number;
    file_values?: Record<string, string>;
    effective: Record<string, OTLPVectorValue>;
    signals_off: string[];
    resource_attributes: Record<string, string>;
    resource_attributes_add: Record<string, string>;
  };
}

export interface UserVectors {
  description: string;
  cases: UserVectorCase[];
  endpoint_cases: { name: string; endpoint: string; allowed: boolean; config_allowed: boolean }[];
  attribute_cases: { name: string; local: Record<string, string>; add: Record<string, string>; allowed: boolean }[];
}

export function loadUserVectors(): UserVectors {
  return JSON.parse(readFileSync(userVectorsPath, "utf8")) as UserVectors;
}
