// Operational autonomy in the hub UI: an admin's confirmed closeout hold on a
// shared drain, supervisor wake delivery counters, the never_blanket approval
// tier on deploy cards and the status of CI-brokered deploy jobs.
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { DeployJobsPanel } from "../src/components/DeployJobs";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { SharedDrainRow } from "../src/screens/SharedDrains";
import { ServerApprovals, Supervisors } from "../src/screens/Supervisors";
import type { AuditEntry, DeployJobView, HubDrainEntry, ServerApproval } from "../src/types";
import { drain, supervisor } from "./fixtures";

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

/** Stubs fetch with GET routes by path (else 404); every other call answers 204 and is recorded. */
function stubHub(routes: Record<string, () => unknown>) {
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    const path = url.split("?")[0];
    if ((init?.method ?? "GET") !== "GET") return new Response(null, { status: 204 });
    return path in routes ? json(routes[path]()) : json({ error: "not-found", message: "no" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const hub = (over: Partial<HubState> = {}): HubState => ({
  ...initialHubState,
  connected: true,
  hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
  ...over,
});

const renderHub = (ui: ReactNode, state = hub()) => render(<HubContext.Provider value={state}>{ui}</HubContext.Provider>);

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function sharedDrain(over: Partial<HubDrainEntry> = {}): HubDrainEntry {
  return {
    hubRepoId: "org/app",
    beadId: "app-e1",
    kind: "epic",
    rank: 0,
    note: "",
    setBy: "admin",
    setAt: "2026-01-01T00:00:00Z",
    allowed: [],
    closeout: null,
    closeoutFails: 0,
    progress: drain({ id: "app-e1", title: "Vault auth cutover" }),
    ...over,
  };
}

const writes = (fetchMock: ReturnType<typeof stubHub>) =>
  fetchMock.mock.calls
    .filter(([, init]) => init?.method && init.method !== "GET")
    .map(([url, init]) => [init?.method, url, JSON.parse(String(init?.body))]);

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/web/spec.md#Hub Web UI surfaces drain holds, wake health counters, and CI-brokered deploy tiers
describe("Shared drain closeout hold", () => {
  it("shows a held drain's badge and reason, and releases it only after confirming Unhold", async () => {
    const fetchMock = stubHub({});
    const onChanged = vi.fn();
    renderHub(
      <ul>
        <SharedDrainRow
          drain={sharedDrain({ holdCloseout: true, holdReason: "waiting on the vault/prod apply", heldBy: "aaron" })}
          onChanged={onChanged}
        />
      </ul>,
    );

    expect(screen.getByText("closeout held")).toBeTruthy();
    expect(screen.getByText("Closeout held by aaron:")).toBeTruthy();
    expect(screen.getByText("waiting on the vault/prod apply")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Hold closeout of app-e1" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Unhold closeout of app-e1" }));
    const dialog = screen.getByRole("alertdialog", { name: "Release the closeout hold on app-e1?" });
    expect(writes(fetchMock)).toEqual([]);
    fireEvent.click(within(dialog).getByRole("button", { name: "Unhold closeout" }));

    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(writes(fetchMock)).toEqual([["PUT", "/api/v1/repos/org%2Fapp/drains/app-e1/hold", { holdCloseout: false }]]);
  });

  it("holds an active drain's closeout with the confirmed reason", async () => {
    const fetchMock = stubHub({});
    const onChanged = vi.fn();
    renderHub(
      <ul>
        <SharedDrainRow drain={sharedDrain()} onChanged={onChanged} />
      </ul>,
    );
    expect(screen.queryByText("closeout held")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Hold closeout of app-e1" }));
    const dialog = screen.getByRole("alertdialog", { name: "Hold the closeout of app-e1?" });
    fireEvent.change(within(dialog).getByLabelText(/Reason/), { target: { value: "  apply prod first  " } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Hold closeout" }));

    await waitFor(() => expect(onChanged).toHaveBeenCalled());
    expect(writes(fetchMock)).toEqual([
      ["PUT", "/api/v1/repos/org%2Fapp/drains/app-e1/hold", { holdCloseout: true, reason: "apply prod first" }],
    ]);
  });
});

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/web/spec.md#Hub Web UI surfaces drain holds, wake health counters, and CI-brokered deploy tiers
describe("Supervisor wake counters", () => {
  it("counts each supervisor's delivered, skipped and dropped wakes on its card", () => {
    stubHub({ "/api/v1/approvals": () => ({ approvals: [] }), "/api/v1/audit": () => ({ entries: [] }) });
    renderHub(
      <Supervisors />,
      hub({ supervisors: [supervisor({ host: "control-01", wakesDelivered: 1204, wakesSkipped: 3, wakesDropped: 1 })] }),
    );

    const wakes = within(screen.getByRole("article", { name: "control-01" })).getByRole("list", { name: "Wakes" });
    expect(within(wakes).getAllByRole("listitem").map((li) => li.textContent)).toEqual([
      "1,204 delivered",
      "3 skipped",
      "1 dropped",
    ]);
  });
});

function audit(over: Partial<AuditEntry>): AuditEntry {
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
    reason: "",
    detail: {},
    ...over,
  };
}

function deployCard(approvalId: string, adapter: string): ServerApproval {
  return {
    approvalId,
    hubRepoId: "org/app",
    kind: "deploy",
    targetRef: adapter,
    summary: `Deploy ${adapter} for ${adapter}`,
    details: { adapter, bead: "", commit: "a1b2c3d4e5f6", changedFiles: [], dangerous: false, callout: "" },
    status: "pending",
    decidedBy: "",
    decisionNote: "",
    createdAt: "2026-01-01T00:00:00Z",
  };
}

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/web/spec.md#Hub Web UI surfaces drain holds, wake health counters, and CI-brokered deploy tiers
describe("Deploy approval tiers", () => {
  it("badges a never_blanket adapter's card from the hub's audited refusal and a routine one as blanket-eligible", async () => {
    stubHub({
      "/api/v1/approvals": () => ({ approvals: [deployCard("ap-vault", "vault-prod"), deployCard("ap-dns", "dns")] }),
      "/api/v1/audit": () => ({
        entries: [
          audit({
            reason:
              'hubdeploy: deploy requires an approved approval (never_blanket: requires per-run RoleAdmin approval; approval is "pending")',
            detail: { adapter: "vault-prod", approvalId: "ap-vault", approval: "pending" },
          }),
          audit({
            auditId: "a2",
            reason: 'hubdeploy: deploy requires an approved approval (adapter requires approval; approval is "pending")',
            detail: { adapter: "dns", approvalId: "ap-dns", approval: "pending" },
          }),
        ],
      }),
    });
    renderHub(<ServerApprovals />);

    const vault = (await screen.findByText("Deploy vault-prod for vault-prod")).closest("article")!;
    const dns = screen.getByText("Deploy dns for dns").closest("article")!;
    await waitFor(() => expect(within(vault).getByText("Approval tier:", { exact: false }).parentElement?.textContent).toBe(
      "Approval tier: never_blanket · per-run approval",
    ));
    expect(within(vault).getByText(/blanket deploy authorization does not apply/)).toBeTruthy();
    expect(within(dns).getByText("Approval tier:", { exact: false }).parentElement?.textContent).toBe(
      "Approval tier: blanket-eligible",
    );
    expect(within(dns).queryByText(/never_blanket/)).toBeNull();
  });
});

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/web/spec.md#Hub Web UI surfaces drain holds, wake health counters, and CI-brokered deploy tiers
describe("CI deploy jobs", () => {
  const job = (over: Partial<DeployJobView>): DeployJobView => ({
    jobId: "job-1",
    adapter: "vault-prod",
    hubRepoId: "org/app",
    status: "dispatched",
    workflowRepo: "org/infra",
    workflowFile: "deploy.yml",
    workflowRef: "main",
    target: "vault/prod",
    dispatchedAt: "2026-01-01T00:00:00Z",
    claimDeadline: "2026-01-01T00:15:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
    ...over,
  });

  it("lists the repository's recent CI deploy jobs with their status, tier and result", async () => {
    stubHub({
      "/api/v1/audit": () => ({
        entries: [
          audit({ auditId: "a3", outcome: "ok", detail: { adapter: "dns", jobId: "job-2", dispatched: true } }),
          audit({ auditId: "a2", outcome: "ok", detail: { adapter: "vault-prod", approvalId: "ap-vault", jobId: "job-1", dispatched: true } }),
          audit({
            reason: 'hubdeploy: deploy requires an approved approval (never_blanket: requires per-run RoleAdmin approval; approval is "pending")',
            detail: { adapter: "vault-prod", approvalId: "ap-vault" },
          }),
        ],
      }),
      "/api/v1/repos/org%2Fapp/deploy-jobs/job-1": () =>
        job({
          status: "failed",
          claim: { runId: "991", repository: "org/infra", workflowRef: "org/infra/.github/workflows/deploy.yml@refs/heads/main", claimedAt: "2026-01-01T00:01:00Z" },
          result: { status: "failed", summary: "terraform apply failed on vault_policy.ci", plan: { add: 1, change: 0, destroy: 2 }, reportedAt: "2026-01-01T00:05:00Z" },
        }),
      "/api/v1/repos/org%2Fapp/deploy-jobs/job-2": () => job({ jobId: "job-2", adapter: "dns", target: "dns", status: "running" }),
    });
    renderHub(<DeployJobsPanel hubRepoId="org/app" />);

    const panel = await screen.findByRole("region", { name: /CI deploy jobs/ });
    const rows = within(panel).getAllByRole("listitem");
    expect(rows).toHaveLength(2);
    expect(rows[0].textContent).toContain("Status: Running");
    expect(rows[0].textContent).not.toContain("never_blanket");
    expect(rows[1].textContent).toContain("Status: Failed");
    expect(rows[1].textContent).toContain("Approval tier: never_blanket · per-run approval");
    expect(rows[1].textContent).toContain("Plan: 1 to add, 0 to change, 2 to destroy");
    expect(within(rows[1]).getByText("terraform apply failed on vault_policy.ci")).toBeTruthy();
    expect(within(rows[1]).getByRole("link", { name: /#991/ }).getAttribute("href")).toBe(
      "https://github.com/org/infra/actions/runs/991",
    );
  });

});
