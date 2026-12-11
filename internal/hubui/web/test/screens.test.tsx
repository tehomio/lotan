import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { Backlog } from "../src/screens/Backlog";
import { Overview } from "../src/screens/Overview";
import { RepoPage } from "../src/screens/RepoPage";
import { client, drain, repoState, supervisor } from "./fixtures";
import type { ClientStatus, DrainView, RepoState } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function hubWith(status: ClientStatus, over: Partial<HubState> = {}): HubState {
  return {
    ...initialHubState,
    connected: true,
    hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
    clients: [client({ status, repoName: "tehomio/tevel" })],
    states: { c1: repoState() },
    ...over,
  };
}

function renderRepo(status: ClientStatus, tab: "" | "questions") {
  return render(
    <HubContext.Provider value={hubWith(status)}>
      <RepoPage clientId="c1" tab={tab} />
    </HubContext.Provider>,
  );
}

describe("RepoPage", () => {
  it("renders a live client's friendly name and in-progress runs with an attach link", () => {
    renderRepo("CLIENT_STATUS_LIVE", "");

    expect(screen.getByRole("heading", { level: 1 }).textContent).toContain("tehomio/tevel");
    expect(screen.getByText("Build the thing")).toBeTruthy();
    const attach = screen.getByRole("link", { name: "Attach" });
    expect(attach.getAttribute("href")).toBe("/terminals/c1/m1/t1");
  });

  it("renders a stale client read-only with its actions disabled", () => {
    renderRepo("CLIENT_STATUS_STALE", "questions");

    expect(screen.getByText(/This client is stale/)).toBeTruthy();
    expect(screen.getByText("Ship it?")).toBeTruthy();
    expect((screen.getByRole("button", { name: "Answer" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByLabelText("Answer to q1") as HTMLTextAreaElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "yes" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("answers a question on a live client by posting to the hub", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    renderRepo("CLIENT_STATUS_LIVE", "questions");

    fireEvent.click(screen.getByRole("button", { name: "yes" }));
    fireEvent.click(screen.getByRole("button", { name: "Answer" }));

    await waitFor(() => expect(screen.getByText("Answer sent.")).toBeTruthy());
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/v1/clients/c1/answers");
    expect(JSON.parse(String(init?.body))).toEqual({ run: "r1", questionId: "q1", text: "yes" });
  });
});

describe("Overview", () => {
  it("omits the Supervisor section when none are registered", () => {
    render(
      <HubContext.Provider value={hubWith("CLIENT_STATUS_LIVE")}>
        <Overview />
      </HubContext.Provider>,
    );

    expect(screen.queryByRole("heading", { name: "Supervisor" })).toBeNull();
    expect(screen.getByRole("link", { name: "tehomio/tevel" })).toBeTruthy();
  });

  it("renders the Supervisor card with a 3-segment Attach link when its client is live", () => {
    render(
      <HubContext.Provider
        value={hubWith("CLIENT_STATUS_LIVE", {
          supervisors: [supervisor({ terminalMachine: "", terminalClientId: "c1", terminalId: "term-1" })],
        })}
      >
        <Overview />
      </HubContext.Provider>,
    );

    expect(screen.getByRole("heading", { name: "Supervisor" })).toBeTruthy();
    expect(screen.getByText("watching 2 repos")).toBeTruthy();
    const attach = screen.getByRole("link", { name: "Attach" });
    expect(attach.getAttribute("href")).toBe("/terminals/c1/local/term-1");
  });

  it("omits the Supervisor Attach link when the terminal client is stale", () => {
    render(
      <HubContext.Provider
        value={hubWith("CLIENT_STATUS_STALE", {
          supervisors: [supervisor({ terminalClientId: "c1", terminalId: "term-1" })],
        })}
      >
        <Overview />
      </HubContext.Provider>,
    );

    expect(screen.getByRole("heading", { name: "Supervisor" })).toBeTruthy();
    expect(screen.queryByRole("link", { name: "Attach" })).toBeNull();
  });
});

describe("Backlog", () => {
  it("auto-loads top-level epics on mount, searches on submit, and reloads epics when cleared", async () => {
    const fetchMock = vi.fn(async (url: string) => {
      if (url.includes("epics_only=1")) {
        return new Response(
          JSON.stringify({
            beads: [{ id: "tevel-e1", title: "Top epic", status: "open", priority: 1, type: "epic", labels: [], closedAt: "" }],
            truncated: false,
          }),
          { status: 200 },
        );
      }
      return new Response(
        JSON.stringify({
          beads: [{ id: "tevel-t1", title: "Matched task", status: "open", priority: 2, type: "task", labels: [], closedAt: "" }],
          truncated: false,
        }),
        { status: 200 },
      );
    });
    vi.stubGlobal("fetch", fetchMock);

    render(<Backlog clientId="c1" live={true} />);

    await waitFor(() => expect(screen.getByText("Top epic")).toBeTruthy());
    expect(screen.getByText("Top-level epics")).toBeTruthy();
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/clients/c1/backlog?q=&limit=100&epics_only=1");

    const input = screen.getByPlaceholderText(/Search beads/);
    fireEvent.change(input, { target: { value: "Matched" } });
    fireEvent.submit(input.closest("form")!);

    await waitFor(() => expect(screen.getByText("Matched task")).toBeTruthy());
    expect(screen.getByText("Search results")).toBeTruthy();
    expect(fetchMock.mock.calls[1][0]).toBe("/api/v1/clients/c1/backlog?q=Matched&limit=100");

    fireEvent.change(input, { target: { value: "" } });
    await waitFor(() => expect(screen.getByText("Top epic")).toBeTruthy());
    expect(screen.getByText("Top-level epics")).toBeTruthy();
    expect(fetchMock.mock.calls[2][0]).toBe("/api/v1/clients/c1/backlog?q=&limit=100&epics_only=1");
  });
});

function stateWithDrains(drains: DrainView[]): RepoState {
  const state = repoState();
  state.board!.drains = drains;
  return state;
}

describe("drain closeout", () => {
  const inFlight = drain({
    done: false,
    closeout: { stage: "awaiting-release", prNumber: 7, prUrl: "https://gh/pr/7", detail: "waiting on the release run" },
  });
  const failed = drain({
    id: "tevel-epic2",
    rank: 1,
    done: false,
    closeout: { stage: "release-failed", detail: "release run failed", releaseRunUrl: "https://gh/run/9" },
  });
  const finished = drain({ id: "tevel-epic3", rank: 2, done: true });

  it("renders the closeout stage and links without dimming the drain as done", () => {
    render(
      <HubContext.Provider value={hubWith("CLIENT_STATUS_LIVE", { states: { c1: stateWithDrains([inFlight, failed, finished]) } })}>
        <RepoPage clientId="c1" tab="drains" />
      </HubContext.Provider>,
    );

    expect(screen.getByText("closeout: awaiting-release").closest("tr")!.className).not.toContain("done");
    expect(screen.getByRole("link", { name: "PR #7" }).getAttribute("href")).toBe("https://gh/pr/7");
    expect(screen.getByText("release run failed").closest(".closeout")!.className).toContain("failed");
    expect(screen.getByRole("link", { name: "release run" }).getAttribute("href")).toBe("https://gh/run/9");
    expect(screen.getByText("tevel-epic3").closest("tr")!.className).toContain("done");
  });

  it("counts a closeout drain as active on the Overview", () => {
    // Even if a payload marks the drain done, its closeout keeps it active.
    const doneWithCloseout = { ...inFlight, done: true };
    render(
      <HubContext.Provider value={hubWith("CLIENT_STATUS_LIVE", { states: { c1: stateWithDrains([doneWithCloseout, finished]) } })}>
        <Overview />
      </HubContext.Provider>,
    );

    expect(screen.getByText("active drains").nextElementSibling!.textContent).toBe("1");
  });
});
