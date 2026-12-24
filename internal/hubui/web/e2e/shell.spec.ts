// The workspace shell: sign-in, sidebar and mobile drawer, repository
// switcher at fleet scale, theme toggle and command palette, plus
// an accessibility and console sweep of every top-level route in the shell.
// Runs in desktop/mobile x dark/light projects (playwright.config.ts).
import {
  before,
  expect,
  expectAccessible,
  HUB_TOKEN,
  isMobile,
  manyClients,
  question,
  repoState,
  run,
  snap,
  supervisor,
  test,
  type HubMock,
} from "./fixtures";
import type { Page, TestInfo } from "@playwright/test";

/** Twelve repositories (every fourth stale), one supervisor and some live work. */
function fleet(hub: HubMock) {
  hub.clients = manyClients(12);
  hub.supervisors = [supervisor({ managedRepos: [] })];
  hub.stream("/api/v1/supervisors/sup-1/events", []);
  hub.states = {
    c01: repoState({
      inProgress: [run(), run({ run: "r2", bead: "tevel-def", title: "Wire the drain view", stage: "review" })],
      attention: [run({ run: "r3", bead: "tevel-x9", title: "Flaky release gate", lifecycle: "exhausted", reason: "3 attempts failed", since: before(1_800) })],
      questions: [question()],
      closedThisSession: ["tevel-done1", "tevel-done2"],
    }),
    c02: repoState({ inProgress: [run({ run: "r9", bead: "lotan-w1", title: "Hub UI shell" })] }),
  };
}

/** Opens the sidebar on mobile (drawer); a no-op on desktop. Returns the navigation scope. */
async function openNav(page: Page, testInfo: TestInfo) {
  if (isMobile(testInfo)) {
    await page.getByRole("button", { name: "Open navigation" }).click();
    const drawer = page.getByRole("dialog", { name: "Navigation" });
    await expect(drawer).toBeVisible();
    return drawer;
  }
  return page.getByRole("complementary", { name: "Sidebar" });
}

async function expectNoHorizontalScroll(page: Page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow, "page does not scroll horizontally").toBeLessThanOrEqual(0);
}

test.describe("sign in", () => {
  // @spec-ref: openspec/specs/lotan/web/spec.md#Browser session cookie, auto-start, machine-ID salt, and dashboard UI branding
  test("rejects a wrong token, keeps a token across a network error and signs in", async ({ page, hub }, testInfo) => {
    fleet(hub);
    hub.requireAuth().allowConsole(/401 \(Unauthorized\)/).allowConsole(/503 \(Service Unavailable\)/);
    const methods = page.waitForResponse("**/api/v1/auth/methods");
    await page.goto("/");

    await expect(page.getByRole("heading", { name: "Sign in to the lotan hub" })).toBeVisible();
    // A hub without OIDC offers no SSO.
    await methods;
    await expect(page.getByRole("link", { name: "Sign in with SSO" })).toHaveCount(0);
    await expectAccessible(page, testInfo, "auth-gate");
    await snap(page, testInfo, "auth-gate");

    const input = page.getByLabel("Hub token");
    await input.fill("not-the-token");
    await page.getByRole("button", { name: "Sign in" }).click();
    await expect(page.getByRole("alert")).toHaveText("The hub did not accept that token.");
    await expect(input).toHaveValue("");

    // A hub outage keeps what was typed so the operator can simply retry.
    let outage = true;
    hub.on("POST", "/api/v1/auth/session", (req) => {
      if (outage) return { status: 503, json: { error: "unavailable", message: "hub restarting" } };
      hub.signedIn = (req.body as { token: string }).token === HUB_TOKEN;
      return hub.signedIn ? { status: 204 } : { status: 401, json: { error: "unauthenticated", message: "no" } };
    });
    await input.fill(HUB_TOKEN);
    await page.getByRole("button", { name: "Sign in" }).click();
    await expect(page.getByRole("alert")).toContainText("Could not reach the hub");
    await expect(input).toHaveValue(HUB_TOKEN);
    await expectAccessible(page, testInfo, "auth-gate-error");
    await snap(page, testInfo, "auth-gate-error");

    outage = false;
    await page.getByRole("button", { name: "Sign in" }).click();
    await expect(page.getByRole("heading", { name: "Overview", level: 1 })).toBeVisible();
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Clients can discover sign-in methods and version
  // @spec-ref: openspec/specs/lotan/web/spec.md#The admin token remains a fallback
  test("offers SSO beside the admin token when the hub lists oidc, returning to the page it started from", async ({ page, hub }, testInfo) => {
    fleet(hub);
    hub.requireAuth().allowConsole(/401 \(Unauthorized\)/);
    hub.authMethods = ["token", "oidc"];
    let started: URLSearchParams | null = null;
    hub.on("GET", "/api/v1/auth/oidc/login", (req) => {
      started = req.search;
      return { status: 200, json: { redirected: "to the identity provider" } };
    });
    await page.goto("/terminals?machine=m1");

    const sso = page.getByRole("link", { name: "Sign in with SSO" });
    await expect(sso).toBeVisible();
    // The token form is unchanged and keeps focus; SSO sits after it in tab order.
    await expect(page.getByLabel("Hub token")).toBeFocused();
    await expect(page.getByRole("button", { name: "Sign in", exact: true })).toBeDisabled();
    await expectAccessible(page, testInfo, "auth-gate-sso");
    await snap(page, testInfo, "auth-gate-sso");

    await sso.focus();
    await page.keyboard.press("Enter");
    await expect.poll(() => started?.get("return")).toBe("/terminals?machine=m1");
    await expect(page).toHaveURL(/\/api\/v1\/auth\/oidc\/login\?return=/);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#The admin token remains a fallback
  test("signs in with the admin token on a hub that offers SSO", async ({ page, hub }) => {
    fleet(hub);
    hub.requireAuth().allowConsole(/401 \(Unauthorized\)/);
    hub.authMethods = ["token", "oidc"];
    await page.goto("/");

    await expect(page.getByRole("link", { name: "Sign in with SSO" })).toBeVisible();
    await page.getByLabel("Hub token").fill(HUB_TOKEN);
    await page.getByRole("button", { name: "Sign in", exact: true }).click();
    await expect(page.getByRole("heading", { name: "Overview", level: 1 })).toBeVisible();
  });
});

test.describe("workspace shell", () => {
  // @spec-ref: openspec/specs/lotan/web/spec.md#Deterministic Playwright and WCAG 2.2 AA verification suite (`mise run hubui:verify`)
  test("overview renders in the shell with live status and accessible landmarks", async ({ page, hub }, testInfo) => {
    fleet(hub);
    await page.goto("/");

    await expect(page.getByRole("heading", { name: "Overview", level: 1 })).toBeVisible();
    await expect(page.getByRole("main")).toBeVisible();
    await expect(page.getByRole("status").filter({ hasText: /Live/ }).first()).toBeAttached();
    const versionHost = isMobile(testInfo)
      ? page.locator("header").first()
      : page.getByRole("complementary", { name: "Sidebar" });
    await expect(versionHost.getByText("v0.14.0")).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "overview");
    await snap(page, testInfo, "overview");

    // The skip link is the first stop and moves focus to the content.
    await page.keyboard.press("Tab");
    const skip = page.getByRole("link", { name: "Skip to content" });
    await expect(skip).toBeFocused();
    await page.keyboard.press("Enter");
    await expect(page.locator("#main-content")).toBeFocused();
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI workspace navigation, theme toggle, and command palette
  test("the repository switcher scales to a dozen repos, filters and navigates", async ({ page, hub }, testInfo) => {
    fleet(hub);
    await page.goto("/");
    const nav = await openNav(page, testInfo);

    const repos = nav.getByRole("region", { name: "Repositories" });
    await expect(repos.getByRole("link")).toHaveCount(12);
    await expect(nav.getByRole("link", { name: /Supervisors/ })).toContainText("1");
    if (isMobile(testInfo)) {
      await expectAccessible(page, testInfo, "drawer");
      await snap(page, testInfo, "drawer");
    }

    await repos.getByLabel("Filter repositories").fill("lum");
    await expect(repos.getByRole("link")).toHaveCount(1);
    await repos.getByLabel("Filter repositories").fill("zzz");
    await expect(repos.getByRole("status")).toHaveText("No repositories match “zzz”.");
    await repos.getByLabel("Filter repositories").fill("tevel");
    await repos.getByRole("link", { name: /tehomio\/tevel/ }).click();

    await expect(page).toHaveURL(/\/repos\/c01$/);
    await expect(page.getByRole("heading", { level: 1 })).toContainText("tehomio/tevel");
    if (isMobile(testInfo)) await expect(page.getByRole("dialog", { name: "Navigation" })).toBeHidden();
    const nav2 = await openNav(page, testInfo);
    await expect(nav2.getByRole("link", { name: /tehomio\/tevel/ })).toHaveAttribute("aria-current", "page");
    if (isMobile(testInfo)) await page.keyboard.press("Escape");

    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo");
    await snap(page, testInfo, "repo");
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI workspace navigation, theme toggle, and command palette
  test("the desktop sidebar collapses to a rail and remembers it", async ({ page, hub }, testInfo) => {
    test.skip(isMobile(testInfo), "the rail is desktop-only; mobile uses the drawer");
    fleet(hub);
    await page.goto("/");
    const sidebar = page.getByRole("complementary", { name: "Sidebar" });

    await sidebar.getByRole("button", { name: "Collapse sidebar" }).click();
    await expect(sidebar.getByRole("button", { name: "Expand sidebar" })).toBeVisible();
    await page.reload();
    await expect(sidebar.getByRole("button", { name: "Expand sidebar" })).toBeVisible();
    await expect(sidebar.getByRole("link", { name: "Overview" })).toBeVisible();
    await sidebar.getByRole("link", { name: "Terminals" }).hover();
    await expect(page.getByRole("tooltip", { name: "Terminals" })).toBeVisible();
    await expectAccessible(page, testInfo, "sidebar-collapsed");
    await snap(page, testInfo, "sidebar-collapsed");

    await sidebar.getByRole("button", { name: "Expand sidebar" }).click();
    await expect(sidebar.getByRole("region", { name: "Repositories" }).getByRole("link")).toHaveCount(12);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI workspace navigation, theme toggle, and command palette
  test("the theme toggle switches immediately and persists across reloads", async ({ page, hub }, testInfo) => {
    fleet(hub);
    await page.goto("/");
    const html = page.locator("html");
    const initial = testInfo.project.name.endsWith("light") ? "light" : "dark";
    const other = initial === "dark" ? "light" : "dark";
    await expect(html).toHaveAttribute("data-theme", initial);

    const nav = await openNav(page, testInfo);
    await nav.getByRole("button", { name: /^Theme:/ }).click();
    await page.getByRole("menuitemradio", { name: other === "dark" ? "Dark" : "Light" }).click();
    await expect(html).toHaveAttribute("data-theme", other);
    await page.reload();
    await expect(html).toHaveAttribute("data-theme", other);
    await expect(page.getByRole("heading", { name: "Overview", level: 1 })).toBeVisible();
    await expectAccessible(page, testInfo, `overview-${other}`);
    await snap(page, testInfo, `overview-toggled-${other}`);

    // "System" forgets the choice and follows the emulated OS preference again.
    const nav2 = await openNav(page, testInfo);
    await nav2.getByRole("button", { name: /^Theme:/ }).click();
    await page.getByRole("menuitemradio", { name: "System" }).click();
    await expect(html).toHaveAttribute("data-theme", initial);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI workspace navigation, theme toggle, and command palette
  test("the command palette opens with Ctrl/Cmd+K or / and jumps anywhere by keyboard", async ({ page, hub }, testInfo) => {
    fleet(hub);
    await page.goto("/");
    await expect(page.getByRole("heading", { name: "Overview", level: 1 })).toBeVisible();

    await page.keyboard.press("ControlOrMeta+k");
    const palette = page.getByRole("dialog", { name: "Command palette" });
    await expect(palette).toBeVisible();
    const box = palette.getByRole("combobox");
    await expect(box).toBeFocused();
    await expect(palette.getByRole("group", { name: "Repositories" }).getByRole("option")).toHaveCount(12);
    await expectAccessible(page, testInfo, "palette");
    await snap(page, testInfo, "palette");

    await box.fill("lotan back");
    await expect(palette.getByRole("option").first()).toHaveText(/tehomio\/lotan › Backlog/);
    await snap(page, testInfo, "palette-filtered");
    await page.keyboard.press("Enter");
    await expect(palette).toBeHidden();
    await expect(page).toHaveURL(/\/repos\/c02\/backlog$/);

    await page.locator("body").press("/");
    await expect(palette).toBeVisible();
    await box.fill("superv");
    await page.keyboard.press("ArrowDown");
    await expect(palette.getByRole("option", { selected: true })).toContainText("box");
    await page.keyboard.press("Enter");
    await expect(page).toHaveURL(/\/supervisors\/sup-1$/);

    await page.keyboard.press("ControlOrMeta+k");
    await box.fill("nothing-matches-this");
    await expect(palette.getByRole("status")).toContainText("Nothing matches");
    await page.keyboard.press("Escape");
    await expect(palette).toBeHidden();
  });
});

test.describe("route sweep", () => {
  for (const [name, path, heading] of [
    ["supervisors", "/supervisors", "Supervisors"],
    ["supervisor-detail", "/supervisors/sup-1", "box"],
    ["terminals", "/terminals", "Terminals"],
    ["tokens", "/tokens", "Tokens"],
    ["repo-questions", "/repos/c01/questions", "tehomio/tevel"],
  ] as const) {
    // @spec-ref: openspec/specs/lotan/web/spec.md#Deterministic Playwright and WCAG 2.2 AA verification suite (`mise run hubui:verify`)
    test(`${name} renders accessibly inside the shell`, async ({ page, hub }, testInfo) => {
      fleet(hub);
      await page.goto(path);
      await expect(page.getByRole("heading", { level: 1 })).toContainText(heading);
      await expectNoHorizontalScroll(page);
      await expectAccessible(page, testInfo, name);
      await snap(page, testInfo, name);
    });
  }
});
