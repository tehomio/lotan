import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { RepoPage } from "../src/screens/RepoPage";
import { client, repoState } from "./fixtures";
import type { ClientStatus } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function hubWith(status: ClientStatus): HubState {
  return {
    ...initialHubState,
    connected: true,
    hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
    clients: [client({ status })],
    states: { c1: repoState() },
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
  it("renders a live client's in-progress runs with an attach link", () => {
    renderRepo("CLIENT_STATUS_LIVE", "");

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
