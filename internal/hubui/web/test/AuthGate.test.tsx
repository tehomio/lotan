import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { App } from "../src/App";

const TOKEN = "0123456789abcdef0123456789abcdef";

class FakeEventSource {
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  constructor(readonly url: string) {}
  addEventListener() {}
  close() {}
}

/**
 * A hub that answers 401 until a session is created with TOKEN (or always
 * 200 when auth is off); DELETE /api/v1/auth/session signs out again.
 * methods, when set, is what GET /api/v1/auth/methods lists ("fail" answers
 * 500); unset, the route is unknown (404), as on an older hub.
 */
function stubHub({
  signedIn: initiallySignedIn = false,
  authOff = false,
  methods,
}: { signedIn?: boolean; authOff?: boolean; methods?: string[] | "fail" } = {}) {
  let signedIn = initiallySignedIn || authOff;
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    if (url === "/api/v1/auth/methods" && methods !== undefined) {
      return methods === "fail"
        ? new Response(JSON.stringify({ error: "internal", message: "boom" }), { status: 500 })
        : new Response(JSON.stringify({ serverVersion: "dev", methods, capabilities: ["origin-check"] }), { status: 200 });
    }
    if (url === "/api/v1/auth/session" && init?.method === "DELETE") {
      signedIn = authOff;
      return new Response(null, { status: 204 });
    }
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
  // @spec-ref: openspec/specs/lotan/web/spec.md#`lotan-server` loopback default, bearer authentication, and legacy opt-in
  // @spec-ref: openspec/specs/lotan/web/spec.md#Browser session cookie, auto-start, machine-ID salt, and dashboard UI branding
  it("shows on a 401 and signs in through POST /api/v1/auth/session", async () => {
    const fetchMock = stubHub();
    render(<App />);

    const input = await screen.findByLabelText(/Hub token/);
    expect(screen.getByText("~/.lotan/server.token")).toBeTruthy();
    fireEvent.change(input, { target: { value: "wrong-token" } });
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
    expect(await screen.findByText("The hub did not accept that token.")).toBeTruthy();

    fireEvent.change(screen.getByLabelText(/Hub token/), { target: { value: TOKEN } });
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));

    await waitFor(() => expect(screen.queryByLabelText(/Hub token/)).toBeNull());
    expect(screen.getByRole("link", { name: "Overview" })).toBeTruthy();
    expect(screen.getAllByText("lotan hub").length).toBeGreaterThan(0);
    const posts = sessionPosts(fetchMock);
    expect(posts.map(([, init]) => JSON.parse(String(init?.body)))).toEqual([{ token: "wrong-token" }, { token: TOKEN }]);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#`lotan-server` loopback default, bearer authentication, and legacy opt-in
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

  it("keeps the typed token when the hub cannot be reached, so a retry needs no re-paste", async () => {
    const fetchMock = stubHub();
    render(<App />);
    const input = (await screen.findByLabelText(/Hub token/)) as HTMLInputElement;
    fetchMock.mockImplementationOnce(async () => {
      throw new TypeError("Failed to fetch");
    });

    fireEvent.change(input, { target: { value: TOKEN } });
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));

    expect((await screen.findByRole("alert")).textContent).toContain("Could not reach the hub");
    expect((screen.getByLabelText(/Hub token/) as HTMLInputElement).value).toBe(TOKEN);
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
    await waitFor(() => expect(screen.getByRole("link", { name: "Overview" })).toBeTruthy());
  });
});

describe("SSO sign-in", () => {
  const methodsFetched = (fetchMock: ReturnType<typeof stubHub>) =>
    expect(fetchMock.mock.calls.some(([url]) => url === "/api/v1/auth/methods")).toBe(true);

  // @spec-ref: openspec/specs/lotan/web/spec.md#Clients can discover sign-in methods and version
  it("offers a Sign in with SSO link to the hub's OIDC sign-in, returning to this page, when the hub lists oidc", async () => {
    stubHub({ methods: ["token", "oidc"] });
    window.history.replaceState(null, "", "/terminals?x=1");
    render(<App />);

    const link = await screen.findByRole("link", { name: "Sign in with SSO" });
    expect(link.getAttribute("href")).toBe(`/api/v1/auth/oidc/login?${new URLSearchParams({ return: "/terminals?x=1" })}`);
    expect(screen.getByLabelText(/Hub token/)).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Clients can discover sign-in methods and version
  it.each<[string, string[] | "fail" | undefined]>([
    ["the hub offers only the token", ["token"]],
    ["the methods call fails", "fail"],
    ["the hub predates the methods route", undefined],
  ])("shows no SSO link when %s", async (_, methods) => {
    const fetchMock = stubHub({ methods });
    render(<App />);

    await screen.findByLabelText(/Hub token/);
    await waitFor(() => methodsFetched(fetchMock));
    // Let the answer (or failure) settle before asserting the link stays absent.
    await act(() => new Promise((r) => setTimeout(r, 10)));
    expect(screen.queryByRole("link", { name: "Sign in with SSO" })).toBeNull();
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#The admin token remains a fallback
  it("keeps admin-token sign-in working when the hub also offers SSO", async () => {
    const fetchMock = stubHub({ methods: ["token", "oidc"] });
    render(<App />);

    await screen.findByRole("link", { name: "Sign in with SSO" });
    fireEvent.change(screen.getByLabelText(/Hub token/), { target: { value: TOKEN } });
    fireEvent.click(screen.getByRole("button", { name: "Sign in" }));

    await waitFor(() => expect(screen.getByRole("link", { name: "Overview" })).toBeTruthy());
    expect(sessionPosts(fetchMock).map(([, init]) => JSON.parse(String(init?.body)))).toEqual([{ token: TOKEN }]);
  });
});

describe("Sign out", () => {
  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  it("ends the session and returns to the sign-in screen", async () => {
    const fetchMock = stubHub({ signedIn: true });
    render(<App />);

    fireEvent.click(await screen.findByRole("button", { name: "Sign out" }));

    expect(await screen.findByLabelText(/Hub token/)).toBeTruthy();
    expect(sessionPosts(fetchMock).map(([, init]) => init?.method)).toEqual(["DELETE"]);
  });

  it("keeps the dashboard and explains why when the hub does not require sign-in", async () => {
    stubHub({ authOff: true });
    render(<App />);

    fireEvent.click(await screen.findByRole("button", { name: "Sign out" }));

    expect(await screen.findByText(/does not require sign-in/)).toBeTruthy();
    expect(screen.queryByLabelText(/Hub token/)).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
    await waitFor(() => expect(screen.queryByText(/does not require sign-in/)).toBeNull());
  });
});
