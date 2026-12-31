import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Tokens } from "../src/screens/Tokens";
import type { HubTokenInfo } from "../src/types";

let confirmSpy: ReturnType<typeof vi.fn>;

beforeEach(() => {
  confirmSpy = vi.fn(() => true);
  vi.stubGlobal("confirm", confirmSpy);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  expect(confirmSpy).not.toHaveBeenCalled();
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

/** A hub holding list; POST mints into it, DELETE revokes. */
function mockHub(initial: HubTokenInfo[]) {
  let list = initial;
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    if (url === "/api/v1/tokens" && method === "GET") return json({ tokens: list });
    if (url === "/api/v1/tokens" && method === "POST") {
      const body = JSON.parse(String(init?.body)) as { name: string; repos: string[]; role: string };
      const minted = token({ tokenId: "new", name: body.name, repos: body.repos, role: body.role as HubTokenInfo["role"] });
      list = [...list, minted];
      return json({ ...minted, token: "s3cret-raw-token" }, 201);
    }
    const del = /^\/api\/v1\/tokens\/(.+)$/.exec(url);
    if (del && method === "DELETE") {
      list = list.map((t) => (t.tokenId === del[1] ? { ...t, revokedAt: "2026-01-02T00:00:00Z" } : t));
      return new Response(null, { status: 204 });
    }
    return json({ error: "not-found", message: "no" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const sent = (fetchMock: ReturnType<typeof mockHub>, method: string) =>
  (fetchMock.mock.calls as [string, RequestInit | undefined][]).filter(([, init]) => (init?.method ?? "GET") === method);

const secret = () => screen.queryByLabelText("Token secret") as HTMLInputElement | null;

describe("Tokens", () => {
  // @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Hub dispatch HTTP+SSE API and dashboard views
  it("mints a token showing its secret once, copies it, and forgets it once saved", async () => {
    const fetchMock = mockHub([token({ tokenId: "old", name: "old-worker" })]);
    const writeText = vi.fn(async () => {});
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    render(<Tokens />);

    expect(await screen.findByText("old-worker")).toBeTruthy();

    fireEvent.change(screen.getByLabelText(/Name/), { target: { value: "ci-linux" } });
    fireEvent.change(screen.getByLabelText(/Repositories/), { target: { value: "org/app, org/lib" } });
    fireEvent.click(screen.getByRole("button", { name: "Mint token" }));

    await waitFor(() => expect(secret()?.value).toBe("s3cret-raw-token"));
    expect(secret()?.readOnly).toBe(true);
    expect(JSON.parse(String(sent(fetchMock, "POST")[0][1]?.body))).toEqual({
      name: "ci-linux",
      repos: ["org/app", "org/lib"],
      role: "worker",
    });
    await waitFor(() => expect(screen.getAllByRole("row")).toHaveLength(3)); // header + both tokens

    const copy = screen.getByRole("button", { name: "Copy" });
    await waitFor(() => expect(document.activeElement).toBe(copy));
    fireEvent.click(copy);
    await waitFor(() => expect(screen.getByText("Copied to the clipboard.")).toBeTruthy());
    expect(writeText).toHaveBeenCalledWith("s3cret-raw-token");

    fireEvent.click(screen.getByRole("button", { name: "I have saved it" }));
    expect(secret()).toBeNull();
    expect(document.body.innerHTML).not.toContain("s3cret-raw-token");
    expect(document.activeElement).toBe(screen.getByRole("heading", { level: 1, name: "Tokens" }));
  });

  it("selects the secret for a manual copy when the clipboard is unavailable", async () => {
    mockHub([]);
    vi.stubGlobal("navigator", { ...navigator, clipboard: undefined });
    render(<Tokens />);
    await screen.findByText("No tokens have been minted.");

    fireEvent.change(screen.getByLabelText(/Name/), { target: { value: "ci-linux" } });
    fireEvent.change(screen.getByLabelText(/Repositories/), { target: { value: "*" } });
    fireEvent.click(screen.getByRole("button", { name: "Mint token" }));
    const copy = await screen.findByRole("button", { name: "Copy" });
    await waitFor(() => expect(document.activeElement).toBe(copy));
    fireEvent.click(copy);

    expect(await screen.findByText(/blocked the clipboard: the secret is selected/)).toBeTruthy();
    const input = secret()!;
    expect(document.activeElement).toBe(input);
    expect([input.selectionStart, input.selectionEnd]).toEqual([0, "s3cret-raw-token".length]);
  });

  // @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Hub dispatch HTTP+SSE API and dashboard views
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  it("revokes a token only after confirming in a dialog", async () => {
    const fetchMock = mockHub([token({ tokenId: "t1", name: "ci-mac" }), token({ tokenId: "t2", name: "from-config", source: "config" })]);
    render(<Tokens />);

    fireEvent.click(await screen.findByRole("button", { name: "Revoke ci-mac" }));
    const dialog = screen.getByRole("alertdialog", { name: "Revoke token ci-mac?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(sent(fetchMock, "DELETE")).toHaveLength(0);

    fireEvent.click(screen.getByRole("button", { name: "Revoke ci-mac" }));
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Revoke token" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(sent(fetchMock, "DELETE").map(([url]) => url)).toEqual(["/api/v1/tokens/t1"]);
    const row = screen.getByRole("rowheader", { name: /ci-mac/ }).closest("tr")!;
    await waitFor(() => expect(row.textContent).toContain("revoked"));
    expect(screen.queryByRole("button", { name: "Revoke ci-mac" })).toBeNull();

    // A token from --auth-config warns it comes back on restart.
    fireEvent.click(screen.getByRole("button", { name: "Revoke from-config" }));
    expect(screen.getByRole("alertdialog").textContent).toContain("returns on the next hub restart");
  });

  it("explains invalid fields inline instead of minting", async () => {
    const fetchMock = mockHub([]);
    render(<Tokens />);
    await screen.findByText("No tokens have been minted.");

    fireEvent.click(screen.getByRole("button", { name: "Mint token" }));
    const name = screen.getByLabelText(/Name/);
    expect(name.getAttribute("aria-invalid")).toBe("true");
    expect(screen.getByText("Enter a name for the token.")).toBeTruthy();
    expect(screen.getByText("A worker token needs at least one repository, or * for all.")).toBeTruthy();
    expect(document.activeElement).toBe(name);

    fireEvent.change(name, { target: { value: "ci-linux" } });
    fireEvent.change(screen.getByLabelText(/Repositories/), { target: { value: "org/app, *" } });
    expect(screen.getByText('"*" cannot be combined with other repositories.')).toBeTruthy();
    fireEvent.change(screen.getByLabelText(/Repositories/), { target: { value: "just-a-name" } });
    expect(screen.getByText('"just-a-name" is not owner/repo or *.')).toBeTruthy();
    expect(sent(fetchMock, "POST")).toHaveLength(0);

    // An admin token may leave repositories empty: the hub scopes it to *.
    fireEvent.change(screen.getByLabelText(/Repositories/), { target: { value: "" } });
    fireEvent.change(screen.getByLabelText("Role"), { target: { value: "admin" } });
    fireEvent.click(screen.getByRole("button", { name: "Mint token" }));
    await waitFor(() => expect(sent(fetchMock, "POST")).toHaveLength(1));
    expect(JSON.parse(String(sent(fetchMock, "POST")[0][1]?.body))).toEqual({ name: "ci-linux", repos: [], role: "admin" });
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
    expect(secret()).toBeNull();
  });

  it("lists and mints supervisor tokens and requires a repository scope for them", async () => {
    const fetchMock = mockHub([
      token({ tokenId: "s1", name: "sup-existing", role: "supervisor", repos: ["org/app"] }),
    ]);
    render(<Tokens />);

    const existingRow = (await screen.findByRole("rowheader", { name: /sup-existing/ })).closest("tr")!;
    expect(within(existingRow).getByText("supervisor")).toBeTruthy();

    fireEvent.change(screen.getByLabelText(/Name/), { target: { value: "sup-new" } });
    fireEvent.change(screen.getByLabelText("Role"), { target: { value: "supervisor" } });
    fireEvent.click(screen.getByRole("button", { name: "Mint token" }));
    expect(screen.getByText("A supervisor token needs at least one repository, or * for all.")).toBeTruthy();
    expect(sent(fetchMock, "POST")).toHaveLength(0);

    fireEvent.change(screen.getByLabelText(/Repositories/), { target: { value: "org/app" } });
    fireEvent.click(screen.getByRole("button", { name: "Mint token" }));
    await waitFor(() => expect(secret()?.value).toBe("s3cret-raw-token"));
    expect(JSON.parse(String(sent(fetchMock, "POST")[0][1]?.body))).toEqual({
      name: "sup-new",
      repos: ["org/app"],
      role: "supervisor",
    });
  });
});
