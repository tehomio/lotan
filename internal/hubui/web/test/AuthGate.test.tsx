import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { App } from "../src/App";

const TOKEN = "0123456789abcdef0123456789abcdef";

class FakeEventSource {
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  constructor(readonly url: string) {}
  addEventListener() {}
  close() {}
}

/** A hub that answers 401 until a session is created with TOKEN. */
function stubHub() {
  let signedIn = false;
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    if (url === "/api/v1/auth/session" && init?.method === "POST") {
      const { token } = JSON.parse(String(init.body)) as { token: string };
      if (token !== TOKEN) {
        return new Response(JSON.stringify({ error: "unauthenticated", message: "no" }), { status: 401 });
      }
      signedIn = true;
      return new Response(null, { status: 204 });
    }
    if (url === "/api/v1/hub") {
      return signedIn
        ? new Response(JSON.stringify({ serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" }), { status: 200 })
        : new Response(JSON.stringify({ error: "unauthenticated", message: "no" }), { status: 401 });
    }
    return new Response("{}", { status: 404 });
  });
  vi.stubGlobal("fetch", fetchMock);
  vi.stubGlobal("EventSource", FakeEventSource);
  return fetchMock;
}

const sessionPosts = (fetchMock: ReturnType<typeof stubHub>) =>
  fetchMock.mock.calls.filter(([url]) => url === "/api/v1/auth/session");

beforeEach(() => window.history.replaceState(null, "", "/"));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("AuthGate", () => {
  it("shows on a 401 and signs in through POST /api/v1/auth/session", async () => {
    const fetchMock = stubHub();
    render(<App />);

    const input = await screen.findByLabelText(/Hub token/);
    expect(screen.getByText("~/.shachar/server.token")).toBeTruthy();
    fireEvent.change(input, { target: { value: "wrong-token" } });
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
    expect(await screen.findByText("The hub did not accept that token.")).toBeTruthy();

    fireEvent.change(screen.getByLabelText(/Hub token/), { target: { value: TOKEN } });
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));

    await waitFor(() => expect(screen.queryByLabelText(/Hub token/)).toBeNull());
    expect(screen.getByRole("link", { name: "Overview" })).toBeTruthy();
    const posts = sessionPosts(fetchMock);
    expect(posts.map(([, init]) => JSON.parse(String(init?.body)))).toEqual([{ token: "wrong-token" }, { token: TOKEN }]);
  });

  it("consumes a #token= fragment once and clears it from the address bar", async () => {
    const fetchMock = stubHub();
    window.history.replaceState(null, "", `/terminals?x=1#token=${TOKEN}`);
    render(<App />);

    await waitFor(() => expect(screen.getByRole("link", { name: "Overview" })).toBeTruthy());
    expect(window.location.hash).toBe("");
    expect(window.location.pathname + window.location.search).toBe("/terminals?x=1");
    expect(sessionPosts(fetchMock)).toHaveLength(1);
    expect(fetchMock.mock.calls.every(([url]) => !String(url).includes(TOKEN))).toBe(true);
  });
});
