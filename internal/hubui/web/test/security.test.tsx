import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { retryPolicy } from "../src/api";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { RepoPage } from "../src/screens/RepoPage";
import { Security } from "../src/screens/Security";
import { client, repoState } from "./fixtures";
import type {
  SecurityAudit,
  SecurityFinding,
  SecurityRotation,
  SecuritySummaryResponse,
} from "../src/types";

const defaultDelays = retryPolicy.delaysMs;

beforeEach(() => {
  retryPolicy.delaysMs = [0, 0, 0];
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  retryPolicy.delaysMs = defaultDelays;
});

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const finding = (over: Partial<SecurityFinding> = {}): SecurityFinding => ({
  findingId: "f-cve-1",
  hubRepoId: "org/app",
  fingerprint: "fp1234567890abcd",
  kind: "cve",
  source: "dependabot",
  externalId: "dep-42",
  severity: "critical",
  status: "pr_linked",
  title: "Remote code execution in stdlib net/http",
  advisoryId: "GHSA-1111-2222-3333",
  packageName: "golang.org/x/net",
  ecosystem: "go",
  installedVersion: "0.24.0",
  fixedVersion: "0.33.0",
  beadId: "lotan-sec1",
  prNumber: 412,
  occurrenceCount: 2,
  firstSeenAt: "2026-04-29T10:00:00Z",
  lastSeenAt: "2026-05-01T11:30:00Z",
  detail: { cvss: 9.8, advisoryUrl: "https://github.com/advisories/GHSA-1111-2222-3333" },
  ...over,
});

const secretFinding = (over: Partial<SecurityFinding> = {}): SecurityFinding =>
  finding({
    findingId: "f-leak-1",
    fingerprint: "fpdeadbeef000001",
    kind: "secret_leak",
    source: "gitleaks",
    severity: "critical",
    status: "open",
    title: "GitHub Personal Access Token detected",
    advisoryId: undefined,
    packageName: undefined,
    ecosystem: undefined,
    installedVersion: undefined,
    fixedVersion: undefined,
    filePath: "config/deploy.env",
    lineNumber: 14,
    commitSha: "deadbeef1234567890abcdef",
    ruleId: "github-pat",
    secretType: "github-pat",
    beadId: "lotan-p0",
    prNumber: undefined,
    rotationId: "rot-1",
    occurrenceCount: 1,
    detail: undefined,
    ...over,
  });

const rotation = (over: Partial<SecurityRotation> = {}): SecurityRotation => ({
  rotationId: "rot-1",
  hubRepoId: "org/app",
  ruleName: "github-deploy-token",
  triggerKind: "secret_leak",
  findingId: "f-leak-1",
  approvalId: "ap-rot-1",
  backend: "vault_kv_v2",
  targetRef: "secret/data/app/github",
  status: "pending_approval",
  actor: "security-flow",
  startedAt: "2026-05-01T11:45:00Z",
  ...over,
});

const audit = (over: Partial<SecurityAudit> = {}): SecurityAudit => ({
  auditId: "audit-1",
  hubRepoId: "org/app",
  headSha: "abcdef1234567890",
  triggerKind: "scheduled",
  beadId: "lotan-aud1",
  status: "completed",
  matchedPathsCount: 18,
  findingsCount: 1,
  startedAt: "2026-04-30T06:00:00Z",
  completedAt: "2026-04-30T06:12:00Z",
  summary: "Periodic review-appsec audit completed",
  ...over,
});

const summary = (over: Partial<SecuritySummaryResponse> = {}): SecuritySummaryResponse => {
  const a = audit();
  return {
    hubRepoId: "org/app",
    openTotal: 2,
    openSecretLeaks: 1,
    bySeverity: { critical: 2 },
    byKind: { cve: 1, secret_leak: 1 },
    byStatus: { open: 1, pr_linked: 1 },
    pendingRotations: 1,
    lastAudit: a,
    audits: [a],
    ...over,
  };
};

function renderSecurity(hubRepoId = "org/app", state: Partial<HubState> = {}) {
  const value: HubState = {
    ...initialHubState,
    connected: true,
    hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
    ...state,
  };
  const view = render(
    <HubContext.Provider value={value}>
      <Security hubRepoId={hubRepoId} />
    </HubContext.Provider>,
  );
  return {
    ...view,
    rerenderHub(next: Partial<HubState>) {
      view.rerender(
        <HubContext.Provider value={{ ...value, ...next }}>
          <Security hubRepoId={hubRepoId} />
        </HubContext.Provider>,
      );
    },
  };
}

describe("Security tab", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Security tab and ChangeSecurity SSE updates in Hub Web UI
  it("renders KPI strip, P0 secret-leak banner, findings, rotations & audits with strictly read-only GET calls", async () => {
    const fCve = finding();
    const fLeak = secretFinding();
    const rot1 = rotation();
    const rot2 = rotation({
      rotationId: "rot-2",
      ruleName: "db-password",
      triggerKind: "scheduled",
      findingId: undefined,
      approvalId: undefined,
      backend: "vault_approle",
      targetRef: "auth/approle/role/app",
      status: "succeeded",
      verifyPassed: true,
      startedAt: "2026-04-28T06:00:00Z",
      completedAt: "2026-04-28T06:01:00Z",
    });

    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      expect(init?.method ?? "GET").toBe("GET");
      if (url === "/api/v1/repos/org%2Fapp/security/summary") return json(summary());
      if (url === "/api/v1/repos/org%2Fapp/security/findings") return json({ hubRepoId: "org/app", findings: [fLeak, fCve] });
      if (url === "/api/v1/repos/org%2Fapp/security/rotations") return json({ hubRepoId: "org/app", rotations: [rot1, rot2] });
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);

    renderSecurity();

    // P0 secret-leak containment banner (zero raw secret bytes).
    const banner = await screen.findByRole("alert");
    expect(banner.textContent).toContain("P0 Containment");
    expect(banner.textContent).toContain("1 active secret leak detected");
    expect(banner.textContent).toContain("config/deploy.env:14");
    expect(banner.textContent).toContain("Raw secret values are stripped");

    // Findings table & rotations & audits all appear.
    expect(await screen.findByText("Remote code execution in stdlib net/http")).toBeTruthy();
    expect(screen.getByText("GitHub Personal Access Token detected")).toBeTruthy();
    expect(screen.getAllByText("github-deploy-token").length).toBeGreaterThanOrEqual(1);
    expect(screen.getAllByText("db-password").length).toBeGreaterThanOrEqual(1);
    expect(screen.getByText("Periodic review-appsec audit completed")).toBeTruthy();

    // Zero mutation controls on the Security tab.
    const buttons = screen.getAllByRole("button");
    expect(buttons.every((b) => /^Details for /.test(b.getAttribute("aria-label") ?? ""))).toBe(true);
    expect(screen.queryByRole("button", { name: /rotate|dismiss|approve|reject|trigger|audit/i })).toBeNull();
  });

  it("filters findings via query parameters and clears filters", async () => {
    const fCve = finding();
    const fLeak = secretFinding();
    const fetchMock = vi.fn(async (url: string) => {
      if (url === "/api/v1/repos/org%2Fapp/security/summary") return json(summary());
      if (url === "/api/v1/repos/org%2Fapp/security/rotations") return json({ hubRepoId: "org/app", rotations: [] });
      if (url.startsWith("/api/v1/repos/org%2Fapp/security/findings")) {
        const qs = new URLSearchParams(url.split("?")[1] ?? "");
        const list = [fLeak, fCve].filter(
          (item) =>
            (!qs.get("kind") || item.kind === qs.get("kind")) &&
            (!qs.get("severity") || item.severity === qs.get("severity")) &&
            (!qs.get("status") || item.status === qs.get("status")) &&
            (!qs.get("source") || item.source === qs.get("source")),
        );
        return json({ hubRepoId: "org/app", findings: list });
      }
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);

    renderSecurity();
    expect(await screen.findByText("Remote code execution in stdlib net/http")).toBeTruthy();
    expect(screen.getByText("GitHub Personal Access Token detected")).toBeTruthy();

    fireEvent.change(screen.getByLabelText("Filter by kind"), { target: { value: "cve" } });
    fireEvent.change(screen.getByLabelText("Filter by severity"), { target: { value: "critical" } });
    fireEvent.change(screen.getByLabelText("Filter by status"), { target: { value: "pr_linked" } });
    fireEvent.change(screen.getByLabelText("Filter by source"), { target: { value: "dependabot" } });

    await waitFor(() => expect(screen.queryByText("GitHub Personal Access Token detected")).toBeNull());
    expect(screen.getByText("Remote code execution in stdlib net/http")).toBeTruthy();

    const lastFindingsUrl = fetchMock.mock.calls
      .map(([u]) => u)
      .filter((u) => u.includes("/security/findings"))
      .at(-1)!;
    expect(Object.fromEntries(new URLSearchParams(lastFindingsUrl.split("?")[1]))).toEqual({
      kind: "cve",
      severity: "critical",
      status: "pr_linked",
      source: "dependabot",
    });

    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    expect(await screen.findByText("GitHub Personal Access Token detected")).toBeTruthy();
  });

  it("opens a read-only redacted detail drawer and never renders detail for secret_leak findings", async () => {
    const fCve = finding();
    const fLeak = secretFinding();
    const fetchMock = vi.fn(async (url: string) => {
      if (url === "/api/v1/repos/org%2Fapp/security/summary") return json(summary());
      if (url === "/api/v1/repos/org%2Fapp/security/findings") return json({ hubRepoId: "org/app", findings: [fLeak, fCve] });
      if (url === "/api/v1/repos/org%2Fapp/security/rotations") return json({ hubRepoId: "org/app", rotations: [] });
      if (url === "/api/v1/repos/org%2Fapp/security/findings/f-cve-1") return json(fCve);
      if (url === "/api/v1/repos/org%2Fapp/security/findings/f-leak-1") {
        // Even if a buggy response ever attached detail to a secret_leak, the UI refuses to render it.
        return json({ ...fLeak, detail: { leaked: "NEVER_RENDER_THIS_TOKEN" } });
      }
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);

    renderSecurity();
    expect(await screen.findByText("Remote code execution in stdlib net/http")).toBeTruthy();

    // Open CVE detail drawer.
    fireEvent.click(screen.getByRole("button", { name: "Details for Remote code execution in stdlib net/http" }));
    const cveDialog = await screen.findByRole("dialog");
    expect(within(cveDialog).getByText("GHSA-1111-2222-3333")).toBeTruthy();
    expect(within(cveDialog).getByText(/cvss/)).toBeTruthy();
    fireEvent.click(within(cveDialog).getByRole("button", { name: "Close finding details" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    // Open secret_leak detail drawer: detail is suppressed and zero-echo notice shown.
    fireEvent.click(screen.getByRole("button", { name: "Details for GitHub Personal Access Token detected" }));
    const leakDialog = await screen.findByRole("dialog");
    expect(within(leakDialog).getByText(/Zero-echo containment/)).toBeTruthy();
    expect(leakDialog.textContent).not.toContain("NEVER_RENDER_THIS_TOKEN");
    expect(within(leakDialog).getByText("config/deploy.env:14")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Security tab and ChangeSecurity SSE updates in Hub Web UI
  it("refreshes automatically on SSE security events (securityVersion) and toggles the P0 banner cleanly", async () => {
    let currentTitle = "Initial CVE finding";
    let openSecretLeaks = 0;
    const fetchMock = vi.fn(async (url: string) => {
      if (url === "/api/v1/repos/org%2Fapp/security/summary") {
        return json(summary({ openSecretLeaks, openTotal: 1 + openSecretLeaks }));
      }
      if (url === "/api/v1/repos/org%2Fapp/security/findings") {
        const list = openSecretLeaks > 0 ? [secretFinding(), finding({ title: currentTitle })] : [finding({ title: currentTitle })];
        return json({ hubRepoId: "org/app", findings: list });
      }
      if (url === "/api/v1/repos/org%2Fapp/security/rotations") return json({ hubRepoId: "org/app", rotations: [] });
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);

    const view = renderSecurity("org/app", { securityVersion: 0 });
    expect(await screen.findByText("Initial CVE finding")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();

    currentTitle = "Updated CVE finding after SSE";
    openSecretLeaks = 1;
    view.rerenderHub({ securityVersion: 1 });
    expect(await screen.findByText("Updated CVE finding after SSE")).toBeTruthy();
    expect(await screen.findByRole("alert")).toBeTruthy();

    openSecretLeaks = 0;
    view.rerenderHub({ securityVersion: 2 });
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  });

  it("renders standalone, 501 unsupported, empty, and retryable error states", async () => {
    // 1. Standalone loop: zero API calls.
    const standaloneFetch = vi.fn();
    vi.stubGlobal("fetch", standaloneFetch);
    renderSecurity("");
    expect(screen.getByText(/This loop is standalone/)).toBeTruthy();
    expect(standaloneFetch).not.toHaveBeenCalled();
    cleanup();

    // 2. HTTP 501 unsupported hub: clean status message, no retry alert.
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => json({ error: "not-implemented", message: "not supported" }, 501)),
    );
    renderSecurity("org/app");
    expect(await screen.findByText(/Security API is not supported by this hub \(HTTP 501\)/)).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    cleanup();

    // 3. Empty state: zero findings/rotations/audits, no P0 banner.
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url.endsWith("/security/summary")) {
          return json({
            hubRepoId: "org/app",
            openTotal: 0,
            openSecretLeaks: 0,
            bySeverity: {},
            byKind: {},
            byStatus: {},
            pendingRotations: 0,
            audits: [],
          });
        }
        if (url.endsWith("/security/findings")) return json({ hubRepoId: "org/app", findings: [] });
        if (url.endsWith("/security/rotations")) return json({ hubRepoId: "org/app", rotations: [] });
        return json({ error: "not-found", message: "no" }, 404);
      }),
    );
    renderSecurity("org/app");
    expect(await screen.findByText("No security findings recorded for this repository.")).toBeTruthy();
    expect(screen.getByText("No credential rotations recorded for this repository.")).toBeTruthy();
    expect(screen.getByText("No periodic AppSec audits recorded for this repository.")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    cleanup();

    // 4. Retryable error recovers via inline Retry button.
    let down = true;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (down) return Promise.reject(new TypeError("Hub unreachable"));
        if (url.endsWith("/security/summary")) return json(summary({ openSecretLeaks: 0, openTotal: 0, audits: [] }));
        if (url.endsWith("/security/findings")) return json({ hubRepoId: "org/app", findings: [] });
        if (url.endsWith("/security/rotations")) return json({ hubRepoId: "org/app", rotations: [] });
        return json({ error: "not-found", message: "no" }, 404);
      }),
    );
    renderSecurity("org/app");
    const retrySummary = await screen.findByRole("button", { name: "Retry loading security summary" });
    expect(screen.getByRole("button", { name: "Retry loading security findings" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Retry loading credential rotations" })).toBeTruthy();

    down = false;
    fireEvent.click(retrySummary);
    fireEvent.click(screen.getByRole("button", { name: "Retry loading security findings" }));
    fireEvent.click(screen.getByRole("button", { name: "Retry loading credential rotations" }));
    expect(await screen.findByText("No security findings recorded for this repository.")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("mounts inside RepoPage on the security tab route", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url.endsWith("/release-train")) {
          return json({
            hubRepoId: "org/app",
            mode: "patch-only",
            lastMajorTag: "",
            deployHold: false,
            releaseHold: false,
            holdReason: "",
            promptApprovalId: "",
            updatedBy: "",
            updatedAt: "",
            forgeConfigured: false,
          });
        }
        if (url.endsWith("/drains")) return json({ hubRepoId: "org/app", drains: [] });
        if (url.endsWith("/security/summary")) return json(summary({ openSecretLeaks: 0, openTotal: 0, audits: [] }));
        if (url.endsWith("/security/findings")) return json({ hubRepoId: "org/app", findings: [] });
        if (url.endsWith("/security/rotations")) return json({ hubRepoId: "org/app", rotations: [] });
        return json({ error: "not-found", message: "no" }, 404);
      }),
    );

    render(
      <HubContext.Provider
        value={{
          ...initialHubState,
          connected: true,
          hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
          clients: [client({ repoName: "org/app", hubRepoId: "org/app", mode: "worker" })],
          states: { c1: repoState() },
        }}
      >
        <RepoPage clientId="c1" tab="security" />
      </HubContext.Provider>,
    );

    const securityLink = screen.getByRole("link", { name: "Security" });
    expect(securityLink.getAttribute("aria-current")).toBe("page");
    expect(await screen.findByText("No security findings recorded for this repository.")).toBeTruthy();
  });
});
