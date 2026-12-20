import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { HubContext, initialHubState } from "../src/hub";
import { RepoPage } from "../src/screens/RepoPage";
import { Supervisors } from "../src/screens/Supervisors";
import { client, repoState } from "./fixtures";
import type { ServerApproval, AuditEntry, ReleaseTrainView } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const train = (over: Partial<ReleaseTrainView> = {}): ReleaseTrainView => ({
  hubRepoId: "org/app",
  mode: "patch-only",
  lastMajorTag: "v1.0.0",
  deployHold: false,
  releaseHold: false,
  holdReason: "",
  promptApprovalId: "",
  updatedBy: "",
  updatedAt: "",
  ...over,
});

const approval = (over: Partial<ServerApproval> = {}): ServerApproval => ({
  approvalId: "ap-1",
  hubRepoId: "org/app",
  kind: "release-train",
  targetRef: "v1.1.0",
  summary: "Open the capability window for v1.1.0",
  details: {},
  status: "pending",
  decidedBy: "",
  decisionNote: "",
  createdAt: "2026-01-01T00:00:00Z",
  ...over,
});

const audit = (over: Partial<AuditEntry> = {}): AuditEntry => ({
  auditId: "au-1",
  at: "2026-01-01T00:00:00Z",
  actorRole: "admin",
  actorName: "ops",
  actorTokenId: "t1",
  hubRepoId: "org/app",
  action: "release_train.open",
  target: "org/app",
  outcome: "ok",
  reason: "",
  detail: {},
  ...over,
});

const body = (init?: RequestInit) => JSON.parse(String(init?.body));

describe("ReleaseTrainPanel", () => {
  function renderRepo({
    clientStatus = "CLIENT_STATUS_LIVE" as const,
    connected = true,
  }: {
    clientStatus?: "CLIENT_STATUS_LIVE" | "CLIENT_STATUS_STALE";
    connected?: boolean;
  } = {}) {
    render(
      <HubContext.Provider
        value={{
          ...initialHubState,
          connected,
          hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
          clients: [client({ repoName: "org/app", hubRepoId: "org/app", status: clientStatus })],
          states: { c1: repoState() },
        }}
      >
        <RepoPage clientId="c1" tab="" />
      </HubContext.Provider>,
    );
  }

  it("shows the mode and opens the capability window from the pending-approval prompt", async () => {
    let rt = train();
    let pending = [approval()];
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      if (url === "/api/v1/repos/org%2Fapp/release-train" && method === "GET") return json(rt);
      if (url.startsWith("/api/v1/approvals?")) return json({ approvals: pending });
      if (url === "/api/v1/repos/org%2Fapp/release-train/open" && method === "POST") {
        rt = train({ mode: "accepting-capabilities" });
        pending = [];
        return json(rt);
      }
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);
    renderRepo();

    expect(await screen.findByText("patch-only")).toBeTruthy();
    expect(screen.getByText(/Open the capability window for v1\.1\.0/)).toBeTruthy();
    const listed = fetchMock.mock.calls.map(([u]) => u).find((u) => u.startsWith("/api/v1/approvals?"));
    expect(new URLSearchParams(listed!.split("?")[1]).toString()).toBe(
      "hub_repo_id=org%2Fapp&status=pending&kind=release-train",
    );

    fireEvent.change(screen.getByLabelText("Reason for the next change"), { target: { value: "ship it" } });
    fireEvent.click(screen.getByRole("button", { name: "Open capability window" }));

    expect(await screen.findByText("accepting capabilities")).toBeTruthy();
    const open = fetchMock.mock.calls.find(([u]) => u.endsWith("/release-train/open"));
    expect(open?.[1]?.method).toBe("POST");
    expect(body(open?.[1])).toEqual({ note: "ship it" });
    await waitFor(() => expect(screen.queryByRole("button", { name: "Open capability window" })).toBeNull());
  });

  it("keeps the capability window openable in patch-only mode without a pending approval", async () => {
    let rt = train();
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      if (url.endsWith("/release-train") && method === "GET") return json(rt);
      if (url.startsWith("/api/v1/approvals?")) return json({ approvals: [] });
      if (url.endsWith("/release-train/open") && method === "POST") {
        rt = train({ mode: "accepting-capabilities" });
        return json(rt);
      }
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);
    renderRepo();

    fireEvent.click(await screen.findByRole("button", { name: "Open capability window" }));
    expect(await screen.findByText("accepting capabilities")).toBeTruthy();
    expect(fetchMock.mock.calls.some(([u]) => u.endsWith("/release-train/open"))).toBe(true);
  });

  it("toggles the deploy and release holds with the typed reason", async () => {
    let rt = train({ mode: "accepting-capabilities" });
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      if (url.endsWith("/release-train") && method === "GET") return json(rt);
      if (url.startsWith("/api/v1/approvals?")) return json({ approvals: [] });
      if (url.endsWith("/release-train/holds") && method === "POST") {
        rt = { ...rt, ...body(init), holdReason: body(init).reason ?? "" };
        return json(rt);
      }
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);
    renderRepo();

    const deploy = (await screen.findByLabelText("Deploy hold")) as HTMLInputElement;
    expect(screen.queryByRole("button", { name: "Open capability window" })).toBeNull();
    fireEvent.change(screen.getByLabelText("Reason for the next change"), { target: { value: "incident" } });
    fireEvent.click(deploy);
    await waitFor(() => expect((screen.getByLabelText("Deploy hold") as HTMLInputElement).checked).toBe(true));
    fireEvent.click(screen.getByLabelText("Release hold"));
    await waitFor(() => expect((screen.getByLabelText("Release hold") as HTMLInputElement).checked).toBe(true));

    const posts = fetchMock.mock.calls.filter(([u]) => u.endsWith("/release-train/holds"));
    expect(posts.map(([, init]) => body(init))).toEqual([
      { deployHold: true, reason: "incident" },
      { releaseHold: true, reason: "incident" },
    ]);
    expect(screen.getByText("incident")).toBeTruthy();
  });

  it("shows the server's refusal when a non-human token toggles a hold", async () => {
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      if (url.endsWith("/release-train") && (init?.method ?? "GET") === "GET") return json(train());
      if (url.startsWith("/api/v1/approvals?")) return json({ approvals: [] });
      return json({ error: "human-only", message: "needs a human session" }, 403);
    });
    vi.stubGlobal("fetch", fetchMock);
    renderRepo();

    fireEvent.click(await screen.findByLabelText("Release hold"));
    expect(await screen.findByText("human-only: needs a human session")).toBeTruthy();
  });

  it("keeps server-owned controls clickable while the worker client is stale, and disables them only when disconnected from the hub", async () => {
    let rt = train({ mode: "accepting-capabilities" });
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      if (url.endsWith("/release-train") && method === "GET") return json(rt);
      if (url.startsWith("/api/v1/approvals?")) return json({ approvals: [] });
      if (url.endsWith("/release-train/holds") && method === "POST") {
        rt = { ...rt, ...body(init), mode: body(init).patchOnly ? "patch-only" : rt.mode };
        return json(rt);
      }
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);

    renderRepo({ clientStatus: "CLIENT_STATUS_STALE", connected: true });
    const enterPatchOnly = (await screen.findByRole("button", { name: "Enter patch-only" })) as HTMLButtonElement;
    expect(enterPatchOnly.disabled).toBe(false);
    expect((screen.getByLabelText("Release hold") as HTMLInputElement).disabled).toBe(false);
    fireEvent.click(enterPatchOnly);
    expect(await screen.findByText("patch-only")).toBeTruthy();

    cleanup();
    renderRepo({ clientStatus: "CLIENT_STATUS_LIVE", connected: false });
    expect(((await screen.findByLabelText("Release hold")) as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "Open capability window" }) as HTMLButtonElement).disabled).toBe(true);
  });
});

describe("Supervisors server approvals and audit log", () => {
  it("approves and rejects pending approvals through the decide endpoint", async () => {
    let list = [approval(), approval({ approvalId: "ap-2", kind: "deploy", summary: "Deploy v1.1.0", targetRef: "" })];
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      if (url === "/api/v1/approvals?status=pending") return json({ approvals: list });
      if (url.startsWith("/api/v1/audit")) return json({ entries: [] });
      const m = /^\/api\/v1\/approvals\/([^/]+)\/decide$/.exec(url);
      if (m && method === "POST") {
        list = list.filter((a) => a.approvalId !== m[1]);
        return json(approval({ approvalId: m[1], status: "approved" }));
      }
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(
      <HubContext.Provider value={initialHubState}>
        <Supervisors />
      </HubContext.Provider>,
    );

    expect(await screen.findByText("Deploy v1.1.0")).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Note for ap-1"), { target: { value: "lgtm" } });
    const first = screen.getByText(/Open the capability window/).closest("article")!;
    fireEvent.click(within(first).getByRole("button", { name: "Approve" }));
    await waitFor(() => expect(screen.queryByText(/Open the capability window/)).toBeNull());

    const second = screen.getByText("Deploy v1.1.0").closest("article")!;
    fireEvent.click(within(second).getByRole("button", { name: "Reject" }));
    expect(await screen.findByText("No approvals are waiting on you.")).toBeTruthy();

    const decides = fetchMock.mock.calls.filter(([u]) => u.endsWith("/decide"));
    expect(decides.map(([u, init]) => [u, init?.method, body(init)])).toEqual([
      ["/api/v1/approvals/ap-1/decide", "POST", { decision: "approve", note: "lgtm" }],
      ["/api/v1/approvals/ap-2/decide", "POST", { decision: "reject", note: "" }],
    ]);
  });

  it("lists audited actions and re-queries with the repository and action filters", async () => {
    const fetchMock = vi.fn(async (url: string) => {
      if (url.startsWith("/api/v1/approvals")) return json({ approvals: [] });
      if (url === "/api/v1/audit") return json({ entries: [audit(), audit({ auditId: "au-2", action: "deploy.exec", outcome: "denied", reason: "hold" })] });
      if (url.startsWith("/api/v1/audit?")) return json({ entries: [audit({ auditId: "au-3", action: "deploy.exec", outcome: "denied", reason: "hold" })] });
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(
      <HubContext.Provider value={initialHubState}>
        <Supervisors />
      </HubContext.Provider>,
    );

    expect(await screen.findByRole("cell", { name: "release_train.open" })).toBeTruthy();
    expect(screen.getAllByRole("row")).toHaveLength(3); // header + two entries

    fireEvent.change(screen.getByLabelText("Filter by action"), { target: { value: "deploy.exec" } });
    fireEvent.change(screen.getByLabelText("Filter by repository"), { target: { value: "org/app" } });
    await waitFor(() => expect(screen.getAllByRole("row")).toHaveLength(2));
    expect(screen.queryByRole("cell", { name: "release_train.open" })).toBeNull();
    const last = fetchMock.mock.calls.map(([u]) => u).filter((u) => u.startsWith("/api/v1/audit")).at(-1)!;
    expect(Object.fromEntries(new URLSearchParams(last.split("?")[1]))).toEqual({
      hub_repo_id: "org/app",
      action: "deploy.exec",
    });
  });
});
