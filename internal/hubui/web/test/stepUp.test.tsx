// A dangerous action refused with 403 step-up-required offers a "Sign in
// again" link to the hub's re-authenticating OIDC sign-in, returning to the
// current page; every other error renders as before, without the link.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { oidcLoginURL } from "../src/api";
import { Tokens } from "../src/screens/Tokens";
import type { HubTokenInfo } from "../src/types";

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const STEP_UP = {
  error: "step-up-required",
  message: "this action needs a sign-in within the last 15m0s; sign in again (/api/v1/auth/oidc/login?reauth=1)",
};

const token: HubTokenInfo = {
  tokenId: "t1",
  name: "ci-mac",
  role: "worker",
  repos: ["org/app"],
  source: "db",
  createdAt: "2026-01-01T00:00:00Z",
};

/** A hub listing one token whose every change is refused with refusal. */
function refusingHub(refusal: { error: string; message: string }) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      if (url === "/api/v1/tokens" && (init?.method ?? "GET") === "GET") return json({ tokens: [token] });
      return json(refusal, 403);
    }),
  );
}

/** The link's target, split into its path and query parameters. */
function target(link: HTMLElement) {
  const u = new URL(link.getAttribute("href")!, "http://hub.test");
  return { path: u.pathname, reauth: u.searchParams.get("reauth"), returnTo: u.searchParams.get("return") };
}

function mint() {
  fireEvent.change(screen.getByLabelText(/Name/), { target: { value: "ci-linux" } });
  fireEvent.change(screen.getByLabelText(/Repositories/), { target: { value: "org/app" } });
  fireEvent.click(screen.getByRole("button", { name: "Mint token" }));
}

beforeEach(() => window.history.replaceState(null, "", "/tokens?filter=ci"));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
});

describe("step-up re-authentication", () => {
  // @spec-ref: openspec/specs/lotan/web/spec.md#Dangerous actions need a recent sign-in
  it("builds a re-authenticating sign-in URL that returns to the given page", () => {
    const u = new URL(oidcLoginURL("/repos/org%2Fapp?tab=prs", { reauth: true }), "http://hub.test");
    expect(u.pathname).toBe("/api/v1/auth/oidc/login");
    expect(u.searchParams.get("reauth")).toBe("1");
    expect(u.searchParams.get("return")).toBe("/repos/org%2Fapp?tab=prs");

    expect(new URL(oidcLoginURL("/"), "http://hub.test").searchParams.has("reauth")).toBe(false);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Dangerous actions need a recent sign-in
  it("offers to sign in again, back to this page, when an action needs a recent sign-in", async () => {
    refusingHub(STEP_UP);
    render(<Tokens />);
    await screen.findByText("ci-mac");

    mint();

    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("needs a sign-in within the last 15m0s");
    const link = within(alert).getByRole("link", { name: /Sign in again/ });
    expect(target(link)).toEqual({ path: "/api/v1/auth/oidc/login", reauth: "1", returnTo: "/tokens?filter=ci" });
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Dangerous actions need a recent sign-in
  it("offers to sign in again inside a confirmation dialog", async () => {
    refusingHub(STEP_UP);
    render(<Tokens />);

    fireEvent.click(await screen.findByRole("button", { name: "Revoke ci-mac" }));
    const dialog = screen.getByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke token" }));

    const link = await within(dialog).findByRole("link", { name: /Sign in again/ });
    expect(target(link)).toMatchObject({ reauth: "1", returnTo: "/tokens?filter=ci" });
  });

  it("shows any other refusal as before, without a sign-in link", async () => {
    refusingHub({ error: "forbidden-role", message: "the operator role cannot use this route" });
    render(<Tokens />);
    await screen.findByText("ci-mac");

    mint();

    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe("forbidden-role: the operator role cannot use this route");
    expect(screen.queryByRole("link", { name: /Sign in again/ })).toBeNull();
  });
});
