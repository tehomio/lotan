import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { Tokens } from "../src/screens/Tokens";
import type { HubTokenInfo } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const token = (over: Partial<HubTokenInfo> = {}): HubTokenInfo => ({
  tokenId: "t1",
  name: "ci-mac",
  role: "worker",
  repos: ["org/app"],
  source: "db",
  createdAt: "2026-01-01T00:00:00Z",
  ...over,
});

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

describe("Tokens", () => {
  it("mints a token showing its secret once, then revokes it", async () => {
    let list = [token({ tokenId: "old", name: "old-worker" })];
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      if (url === "/api/v1/tokens" && method === "GET") return json({ tokens: list });
      if (url === "/api/v1/tokens" && method === "POST") {
        const body = JSON.parse(String(init?.body)) as { name: string; repos: string[]; role: string };
        const minted = token({ tokenId: "new", name: body.name, repos: body.repos });
        list = [...list, minted];
        return json({ ...minted, token: "s3cret-raw-token" }, 201);
      }
      if (url === "/api/v1/tokens/new" && method === "DELETE") {
        list = list.map((t) => (t.tokenId === "new" ? { ...t, revokedAt: "2026-01-02T00:00:00Z" } : t));
        return new Response(null, { status: 204 });
      }
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<Tokens />);

    expect(await screen.findByText("old-worker")).toBeTruthy();

    fireEvent.change(screen.getByLabelText(/Name/), { target: { value: "ci-linux" } });
    fireEvent.change(screen.getByLabelText(/Repositories/), { target: { value: "org/app, org/lib" } });
    fireEvent.click(screen.getByRole("button", { name: "Mint token" }));

    expect((await screen.findByTestId("minted-token")).textContent).toBe("s3cret-raw-token");
    const post = fetchMock.mock.calls.find(([, init]) => init?.method === "POST");
    expect(JSON.parse(String(post?.[1]?.body))).toEqual({ name: "ci-linux", repos: ["org/app", "org/lib"], role: "worker" });
    await waitFor(() => expect(screen.getAllByRole("row")).toHaveLength(3)); // header + both tokens

    fireEvent.click(screen.getByRole("button", { name: "I have saved it" }));
    expect(screen.queryByTestId("minted-token")).toBeNull();
    expect(document.body.textContent).not.toContain("s3cret-raw-token");

    const row = screen.getAllByText("ci-linux").map((el) => el.closest("tr")).find(Boolean)!;
    fireEvent.click(row.querySelector("button")!);
    await waitFor(() => expect(row.textContent).toContain("revoked"));
    expect(fetchMock.mock.calls.some(([url, init]) => url === "/api/v1/tokens/new" && init?.method === "DELETE")).toBe(true);
  });

  it("shows the hub's refusal of a duplicate name", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (_url: string, init?: RequestInit) =>
        init?.method === "POST" ? json({ error: "token-exists", message: "name taken" }, 409) : json({ tokens: [] }),
      ),
    );
    render(<Tokens />);
    await screen.findByText("No tokens have been minted.");

    fireEvent.change(screen.getByLabelText(/Name/), { target: { value: "dup" } });
    fireEvent.change(screen.getByLabelText(/Repositories/), { target: { value: "*" } });
    fireEvent.click(screen.getByRole("button", { name: "Mint token" }));

    expect(await screen.findByText("token-exists: name taken")).toBeTruthy();
    expect(screen.queryByTestId("minted-token")).toBeNull();
  });
});
