// Operational autonomy contracts the Playwright specs leave uncovered: a held
// drain stays active once every child closed, how a deploy card's approval
// tier is read, which recent CI deploy jobs are shown, and when a claimed
// job links to its GitHub Actions run.
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, within } from "@testing-library/react";
import { deployFloor, recentDeployJobs, runURL } from "../src/components/DeployJobs";
import { HubContext, initialHubState } from "../src/hub";
import { SharedDrainList } from "../src/screens/SharedDrains";
import type { AuditEntry, DeployJobView, HubDrainEntry } from "../src/types";
import { drain } from "./fixtures";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function sharedDrain(beadId: string, over: Partial<HubDrainEntry> = {}): HubDrainEntry {
  return {
    hubRepoId: "org/app",
    beadId,
    kind: "epic",
    rank: 0,
    note: "",
    setBy: "admin",
    setAt: "2026-01-01T00:00:00Z",
    allowed: [],
    closeout: null,
    closeoutFails: 0,
    progress: drain({ id: beadId, total: 3, closed: 3, done: true }),
    ...over,
  };
}

function audit(detail: Record<string, unknown>, reason = ""): AuditEntry {
  return {
    auditId: "a1",
    at: "2026-01-01T00:00:00Z",
    actorRole: "supervisor",
    actorName: "lotan-supervisor",
    actorTokenId: "",
    hubRepoId: "org/app",
    action: "deploy.exec",
    target: "app-d1",
    outcome: "denied",
    reason,
    detail,
  };
}

const refusal = (approvalId: string, why: string) =>
  audit({ approvalId }, `hubdeploy: deploy requires an approved approval (${why}; approval is "pending")`);

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/web/spec.md#Hub Web UI surfaces drain holds, wake health counters, and CI-brokered deploy tiers
describe("held drain whose children all closed", () => {
  it("stays among the active drains with its Unhold control, apart from a finished drain", () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(null, { status: 204 })));
    render(
      <HubContext.Provider value={{ ...initialHubState, connected: true }}>
        <SharedDrainList
          hubRepoId="org/app"
          onChanged={() => {}}
          drains={[
            sharedDrain("app-held", { holdCloseout: true, holdReason: "apply prod first", heldBy: "aaron" }),
            // An older hub sets the hold only on the measured view.
            sharedDrain("app-mirror", { progress: drain({ id: "app-mirror", done: true, holdCloseout: true }) }),
            sharedDrain("app-done"),
          ]}
        />
      </HubContext.Provider>,
    );

    const active = screen.getByRole("list", { name: "Shared drains of org/app" });
    expect(within(active).getByRole("button", { name: "Unhold closeout of app-held" })).toBeTruthy();
    expect(within(active).getByRole("button", { name: "Unhold closeout of app-mirror" })).toBeTruthy();
    expect(within(active).queryByText("app-done")).toBeNull();
    expect(screen.getByRole("button", { name: "Completed (1)" })).toBeTruthy();
  });
});

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/web/spec.md#Hub Web UI surfaces drain holds, wake health counters, and CI-brokered deploy tiers
describe("deploy approval tier", () => {
  it("reads the card's own floor first, then a refusal of any republish of the card, else null", () => {
    expect(deployFloor("ap-1", { neverBlanket: true }, null)).toBe("never_blanket");
    expect(deployFloor("ap-1", JSON.stringify({ never_unattended: true }), null)).toBe("never_unattended");

    const entries = [
      refusal("ap-dns~2", "adapter requires approval"),
      refusal("ap-vault~3", "never_unattended: requires per-run RoleAdmin approval"),
      refusal("ap-other", "never_blanket: requires per-run RoleAdmin approval"),
    ];
    expect(deployFloor("ap-vault", {}, entries)).toBe("never_unattended");
    expect(deployFloor("ap-vault~1", {}, entries)).toBe("never_unattended");
    expect(deployFloor("ap-dns", {}, entries)).toBe("routine");
    expect(deployFloor("ap-new", {}, entries)).toBeNull();
    expect(deployFloor("ap-vault", {}, null)).toBeNull();
  });

  it("lists each recent CI deploy job once, newest first, at most five", () => {
    const entries = [
      audit({ jobId: "job-7", approvalId: "ap-v" }),
      audit({ jobId: "job-7" }),
      audit({ approvalId: "ap-x" }),
      ...["job-6", "job-5", "job-4", "job-3", "job-2"].map((jobId) => audit({ jobId })),
      { ...audit({ jobId: "job-1" }), action: "release.exec" },
      refusal("ap-v", "never_blanket: requires per-run RoleAdmin approval"),
    ];
    expect(recentDeployJobs(entries)).toEqual([
      { jobId: "job-7", floor: "never_blanket" },
      { jobId: "job-6", floor: null },
      { jobId: "job-5", floor: null },
      { jobId: "job-4", floor: null },
      { jobId: "job-3", floor: null },
    ]);
  });
});

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/web/spec.md#Hub Web UI surfaces drain holds, wake health counters, and CI-brokered deploy tiers
describe("CI deploy job run link", () => {
  const job = (claim: DeployJobView["claim"], workflowRepo = "org/infra"): DeployJobView => ({
    jobId: "job-1",
    adapter: "vault-prod",
    hubRepoId: "org/app",
    status: "running",
    workflowRepo,
    workflowFile: "deploy.yml",
    workflowRef: "main",
    target: "vault/prod",
    dispatchedAt: "2026-01-01T00:00:00Z",
    claimDeadline: "2026-01-01T00:15:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
    claim,
  });
  const claim = (runId: string, repository: string) => ({ runId, repository, workflowRef: "", claimedAt: "2026-01-01T00:01:00Z" });

  it("links only a well-formed run id and repository", () => {
    expect(runURL(job(claim("991", "org/infra")))).toBe("https://github.com/org/infra/actions/runs/991");
    expect(runURL(job(claim("992", "")))).toBe("https://github.com/org/infra/actions/runs/992");
    expect(runURL(job(null))).toBe("");
    expect(runURL(job(claim("99a", "org/infra")))).toBe("");
    expect(runURL(job(claim("991", "org/infra/../evil")))).toBe("");
    expect(runURL(job(claim("991", "javascript:alert(1)")))).toBe("");
    expect(runURL(job(claim("991", ""), "not a repo"))).toBe("");
  });
});
