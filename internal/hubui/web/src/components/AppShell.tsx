// The persistent workspace shell: skip link, a collapsible sidebar (a
// slide-over drawer below 1024px) with the workspaces, a searchable
// repository switcher, theme and session controls, plus the Cmd/Ctrl+K
// command palette. Screens render inside <main id="main-content">.
import * as Dialog from "@radix-ui/react-dialog";
import * as DropdownMenu from "@radix-ui/react-dropdown-menu";
import * as Tooltip from "@radix-ui/react-tooltip";
import {
  Bot,
  Check,
  KeyRound,
  LayoutDashboard,
  LoaderCircle,
  LogOut,
  Menu,
  Monitor,
  Moon,
  PanelLeftClose,
  PanelLeftOpen,
  Radar,
  Search,
  SquareTerminal,
  Sun,
  Waypoints,
  X,
  type LucideIcon,
} from "lucide-react";
import { useCallback, useEffect, useId, useMemo, useState, type ReactNode } from "react";
import { isLive, partitionClients, repoLabel, supervisorAttentionCount, useHub } from "../hub";
import { Link, pathOf, usePath } from "../router";
import { useTheme, type ThemeMode } from "../theme";
import { Button, cx, Kbd, modKey, useAction } from "../ui";
import { CommandPalette } from "./CommandPalette";

const COLLAPSE_KEY = "lotan.hubui.sidebar";

function readCollapsed(): boolean {
  try {
    return window.localStorage.getItem(COLLAPSE_KEY) === "collapsed";
  } catch {
    return false;
  }
}

function isEditable(el: EventTarget | null): boolean {
  if (!(el instanceof HTMLElement)) return false;
  return el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName);
}

/** Wraps a control in a right-side tooltip; a passthrough when disabled. */
function Tip({ label, enabled = true, children }: { label: ReactNode; enabled?: boolean; children: ReactNode }) {
  if (!enabled) return <>{children}</>;
  return (
    <Tooltip.Root>
      <Tooltip.Trigger asChild>{children}</Tooltip.Trigger>
      <Tooltip.Portal>
        <Tooltip.Content
          side="right"
          sideOffset={8}
          className="z-50 max-w-80 rounded-md border border-line bg-elevated px-2 py-1 text-xs text-fg shadow-overlay"
        >
          {label}
        </Tooltip.Content>
      </Tooltip.Portal>
    </Tooltip.Root>
  );
}

function formatServerVersion(version: string | undefined): string {
  const v = version?.trim() ?? "";
  if (!v) return "";
  return /^\d/.test(v) ? `v${v}` : v;
}

function ConnectionStatus({ collapsed }: { collapsed: boolean }) {
  const { connected, hub } = useHub();
  const label = connected ? "Live" : "Reconnecting…";
  const version = formatServerVersion(hub?.serverVersion);
  return (
    <div
      className={cx("flex items-center gap-1.5 text-xs font-medium", collapsed ? "justify-center" : "justify-between")}
      title={version ? `lotan-server ${hub?.serverVersion}` : undefined}
    >
      <p role="status" aria-live="polite" className={cx("m-0 flex items-center gap-1.5", connected ? "text-ok" : "text-warn")}>
        <span
          aria-hidden="true"
          className={cx(
            "size-2 shrink-0 rounded-full",
            connected ? "bg-ok" : "bg-warn motion-safe:animate-pulse",
          )}
        />
        <span className={collapsed ? "sr-only" : undefined}>{label}</span>
      </p>
      {!collapsed && version && (
        <span
          aria-label={`Server version ${version}`}
          className="font-mono text-[0.6875rem] font-normal text-muted tabular-nums"
        >
          {version}
        </span>
      )}
    </div>
  );
}

interface NavItemProps {
  to: string;
  label: string;
  icon: LucideIcon;
  active: boolean;
  collapsed: boolean;
  badge?: number;
  badgeLabel?: string;
}

function NavItem({ to, label, icon: Icon, active, collapsed, badge = 0, badgeLabel }: NavItemProps) {
  return (
    <li>
      <Tip label={label} enabled={collapsed}>
        <Link
          to={to}
          aria-current={active ? "page" : undefined}
          className={cx(
            "relative flex h-8 items-center gap-2.5 rounded-md px-2.5 text-sm font-medium no-underline transition-colors",
            active ? "bg-hover text-fg" : "text-muted hover:bg-hover hover:text-fg",
            collapsed && "justify-center px-0",
          )}
        >
          <Icon aria-hidden="true" className={cx("size-4 shrink-0", active && "text-accent")} />
          <span className={collapsed ? "sr-only" : "min-w-0 flex-1 truncate"}>{label}</span>
          {badge > 0 && (
            <span
              className={cx(
                "rounded-full bg-danger-solid px-1.5 text-[0.6875rem] font-semibold text-on-accent tabular-nums",
                collapsed && "absolute top-0 right-0.5 px-1 text-[0.625rem] leading-4",
              )}
            >
              {badge}
              <span className="sr-only"> {badgeLabel}</span>
            </span>
          )}
        </Link>
      </Tip>
    </li>
  );
}

function RepoSwitcher({ collapsed, path, onNavigate }: { collapsed: boolean; path: string; onNavigate?: () => void }) {
  const { clients, states } = useHub();
  const [filter, setFilter] = useState("");
  const filterId = useId();
  const headingId = useId();
  const q = filter.trim().toLowerCase();
  const { buildClients, watcherRunners } = useMemo(() => partitionClients(clients), [clients]);
  const liveRunners = useMemo(() => watcherRunners.filter((c) => isLive(c)).length, [watcherRunners]);
  const repos = useMemo(
    () =>
      buildClients
        .map((c) => ({ c, label: repoLabel(c, buildClients) }))
        .filter(({ c, label }) => !q || [label, c.repoKey, c.host].some((v) => v?.toLowerCase().includes(q))),
    [buildClients, q],
  );

  return (
    <section aria-labelledby={headingId} className="flex min-h-0 flex-1 flex-col">
      <div className={cx("flex items-center justify-between px-2.5 pt-4 pb-1.5", collapsed && "justify-center px-0")}>
        <h2 id={headingId} className={cx("text-[0.6875rem] font-semibold tracking-wide text-muted uppercase", collapsed && "sr-only")}>
          Repositories
        </h2>
        {!collapsed && <span className="text-[0.6875rem] text-muted tabular-nums">{buildClients.length}</span>}
        {collapsed && <span aria-hidden="true" className="h-px w-6 bg-line" />}
      </div>
      {!collapsed && buildClients.length > 0 && (
        <div className="px-1.5 pb-1.5">
          <label htmlFor={filterId} className="sr-only">
            Filter repositories
          </label>
          <div className="relative">
            <Search aria-hidden="true" className="pointer-events-none absolute top-1/2 left-2 size-3.5 -translate-y-1/2 text-muted" />
            <input
              id={filterId}
              type="search"
              value={filter}
              onChange={(e) => setFilter(e.target.value)}
              placeholder="Filter repositories"
              autoComplete="off"
              spellCheck={false}
              className="h-8 w-full rounded-md border border-line-strong bg-inset pr-2 pl-7 text-[0.8125rem] text-fg placeholder:text-subtle"
            />
          </div>
        </div>
      )}
      <div className="scrollbar-thin min-h-0 flex-1 overflow-y-auto px-1.5 pb-2">
        {buildClients.length === 0 ? (
          !collapsed && <p className="px-2.5 py-1 text-xs text-muted">No repositories registered yet.</p>
        ) : repos.length === 0 ? (
          <p role="status" className="px-2.5 py-1 text-xs text-muted">
            No repositories match “{filter.trim()}”.
          </p>
        ) : (
          <ul className="flex flex-col gap-0.5">
            {repos.map(({ c, label }) => {
              const to = pathOf("repos", c.clientId);
              const active = path === to || path.startsWith(`${to}/`);
              const live = isLive(c);
              const fleet = states[c.clientId]?.board?.fleet;
              const waiting = (fleet?.attention.length ?? 0) + (fleet?.questions.length ?? 0);
              return (
                <li key={c.clientId}>
                  <Tip label={<span className="font-mono">{collapsed ? label : c.repoKey || c.clientId}</span>}>
                    <Link
                      to={to}
                      aria-current={active ? "page" : undefined}
                      className={cx(
                        "relative flex h-8 items-center gap-2.5 rounded-md px-2.5 text-[0.8125rem] no-underline transition-colors",
                        active ? "bg-hover font-medium text-fg" : "text-muted hover:bg-hover hover:text-fg",
                        collapsed && "justify-center px-0",
                      )}
                    >
                      <span
                        aria-hidden="true"
                        className={cx(
                          "size-2 shrink-0 rounded-full",
                          live ? "bg-ok" : "border border-line-strong bg-transparent",
                          collapsed && "absolute top-1 right-1.5",
                        )}
                      />
                      {collapsed ? (
                        <span aria-hidden="true" className="font-mono text-xs font-semibold uppercase">
                          {label.replace(/^.*\//, "").slice(0, 2)}
                        </span>
                      ) : (
                        <span className="min-w-0 flex-1 truncate">{label}</span>
                      )}
                      {collapsed && <span className="sr-only">{label}</span>}
                      {!live && <span className="sr-only"> (stale)</span>}
                      {waiting > 0 && !collapsed && (
                        <span className="rounded-full bg-warn-tint px-1.5 text-[0.6875rem] font-semibold text-warn tabular-nums">
                          {waiting}
                          <span className="sr-only"> waiting</span>
                        </span>
                      )}
                    </Link>
                  </Tip>
                </li>
              );
            })}
          </ul>
        )}
      </div>
      {watcherRunners.length > 0 && (
        <div className={cx("shrink-0 border-t border-line px-1.5 py-1.5", collapsed && "px-2")}>
          <Tip
            label={`Watcher runners (${liveRunners}/${watcherRunners.length} live)`}
            enabled={collapsed}
          >
            <Link
              to="/#watcher-runners"
              onClick={() => {
                onNavigate?.();
                if (path === "/" || path === "") {
                  document.getElementById("watcher-runners")?.scrollIntoView?.();
                }
              }}
              className={cx(
                "relative flex h-8 items-center gap-2.5 rounded-md px-2.5 text-[0.8125rem] font-medium text-muted no-underline transition-colors hover:bg-hover hover:text-fg",
                collapsed && "justify-center px-0",
              )}
            >
              <Radar aria-hidden="true" className="size-4 shrink-0" />
              <span className={collapsed ? "sr-only" : "min-w-0 flex-1 truncate"}>Watcher runners</span>
              {!collapsed && (
                <span className="text-[0.6875rem] text-muted tabular-nums">
                  {liveRunners}/{watcherRunners.length}
                </span>
              )}
              {collapsed && <span className="sr-only"> ({liveRunners} of {watcherRunners.length} live)</span>}
            </Link>
          </Tip>
        </div>
      )}
    </section>
  );
}

const THEME_OPTIONS: { mode: ThemeMode; label: string; icon: LucideIcon }[] = [
  { mode: "dark", label: "Dark", icon: Moon },
  { mode: "light", label: "Light", icon: Sun },
  { mode: "system", label: "System", icon: Monitor },
];

function ThemeMenu({ collapsed }: { collapsed: boolean }) {
  const { mode, theme, setMode } = useTheme();
  const current = THEME_OPTIONS.find((o) => o.mode === mode) ?? THEME_OPTIONS[0];
  const Icon = theme === "light" ? Sun : Moon;
  return (
    <DropdownMenu.Root>
      <Tip label={`Theme: ${current.label}`} enabled={collapsed}>
        <DropdownMenu.Trigger asChild>
          <Button
            variant="ghost"
            size={collapsed ? "icon" : "md"}
            aria-label={`Theme: ${current.label}`}
            className={collapsed ? "" : "w-full justify-start px-2.5"}
          >
            <Icon aria-hidden="true" className="size-4" />
            {!collapsed && <span>Theme: {current.label}</span>}
          </Button>
        </DropdownMenu.Trigger>
      </Tip>
      <DropdownMenu.Portal>
        <DropdownMenu.Content
          side={collapsed ? "right" : "top"}
          align="start"
          sideOffset={6}
          className="z-50 min-w-40 rounded-lg border border-line bg-elevated p-1 text-sm text-fg shadow-overlay"
        >
          <DropdownMenu.Label className="px-2 py-1 text-[0.6875rem] font-semibold tracking-wide text-muted uppercase">
            Theme
          </DropdownMenu.Label>
          <DropdownMenu.RadioGroup value={mode} onValueChange={(v) => setMode(v as ThemeMode)}>
            {THEME_OPTIONS.map((o) => (
              <DropdownMenu.RadioItem
                key={o.mode}
                value={o.mode}
                className="flex h-8 cursor-pointer items-center gap-2 rounded-md px-2 outline-none data-[highlighted]:bg-hover"
              >
                <o.icon aria-hidden="true" className="size-4 text-muted" />
                <span className="flex-1">{o.label}</span>
                <DropdownMenu.ItemIndicator>
                  <Check aria-hidden="true" className="size-4 text-accent" />
                </DropdownMenu.ItemIndicator>
              </DropdownMenu.RadioItem>
            ))}
          </DropdownMenu.RadioGroup>
        </DropdownMenu.Content>
      </DropdownMenu.Portal>
    </DropdownMenu.Root>
  );
}

interface SidebarProps {
  collapsed: boolean;
  /** Desktop only: collapses or expands the rail. */
  onToggleCollapsed?: () => void;
  /** Drawer only: closes the drawer. */
  onClose?: () => void;
  onOpenPalette: () => void;
  onSignOut: () => void;
  signingOut: boolean;
}

function SidebarContent({
  collapsed,
  onToggleCollapsed,
  onClose,
  onOpenPalette,
  onSignOut,
  signingOut,
}: SidebarProps) {
  const path = usePath();
  const hubState = useHub();
  const pending = supervisorAttentionCount(hubState);
  const mod = modKey();
  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className={cx("flex h-14 shrink-0 items-center gap-2 px-3", collapsed && "justify-center px-0")}>
        <Link
          to="/"
          aria-label={collapsed ? "lotan hub" : undefined}
          className={cx("flex min-w-0 items-center gap-2 text-fg no-underline", collapsed && "hidden")}
        >
          <span className="flex size-7 shrink-0 items-center justify-center rounded-md bg-accent-solid text-on-accent">
            <Waypoints aria-hidden="true" className="size-4" />
          </span>
          <span className="truncate text-[0.9375rem] font-semibold tracking-tight">lotan hub</span>
        </Link>
        {!collapsed && <span className="flex-1" />}
        {onToggleCollapsed && (
          <Tip label={collapsed ? "Expand sidebar" : "Collapse sidebar"}>
            <Button
              variant="ghost"
              size="icon"
              onClick={onToggleCollapsed}
              aria-label={collapsed ? "Expand sidebar" : "Collapse sidebar"}
              aria-expanded={!collapsed}
            >
              {collapsed ? (
                <PanelLeftOpen aria-hidden="true" className="size-4" />
              ) : (
                <PanelLeftClose aria-hidden="true" className="size-4" />
              )}
            </Button>
          </Tip>
        )}
        {onClose && (
          <Dialog.Close asChild>
            <Button variant="ghost" size="icon" aria-label="Close navigation">
              <X aria-hidden="true" className="size-4" />
            </Button>
          </Dialog.Close>
        )}
      </div>

      <div className={cx("flex shrink-0 flex-col gap-2 px-3 pb-2", collapsed && "items-center px-1.5")}>
        <ConnectionStatus collapsed={collapsed} />
        <Tip label={`Search · ${mod} K`} enabled={collapsed}>
          <button
            type="button"
            onClick={onOpenPalette}
            aria-label={collapsed ? "Open command palette" : undefined}
            aria-keyshortcuts="Control+K Meta+K"
            className={cx(
              "flex h-8 items-center gap-2 rounded-md border border-line-strong bg-inset text-[0.8125rem] text-muted transition-colors hover:text-fg",
              collapsed ? "w-8 justify-center" : "w-full px-2.5",
            )}
          >
            <Search aria-hidden="true" className="size-3.5 shrink-0" />
            {!collapsed && (
              <>
                <span className="flex-1 text-left">Search or jump to…</span>
                <Kbd className="pointer-coarse:hidden">{mod} K</Kbd>
              </>
            )}
          </button>
        </Tip>
      </div>

      <nav aria-label="Primary" className={cx("shrink-0 px-1.5", collapsed && "px-2")}>
        <ul className="flex flex-col gap-0.5">
          <NavItem to="/" label="Overview" icon={LayoutDashboard} active={path === "/" || path === ""} collapsed={collapsed} />
          <NavItem
            to="/supervisors"
            label="Supervisors"
            icon={Bot}
            active={path.startsWith("/supervisors")}
            collapsed={collapsed}
            badge={pending}
            badgeLabel={pending === 1 ? "escalation needs you" : "escalations need you"}
          />
          <NavItem to="/terminals" label="Terminals" icon={SquareTerminal} active={path.startsWith("/terminals")} collapsed={collapsed} />
          <NavItem to="/tokens" label="Tokens" icon={KeyRound} active={path === "/tokens"} collapsed={collapsed} />
        </ul>
      </nav>

      <RepoSwitcher collapsed={collapsed} path={path} onNavigate={onClose} />

      <div className={cx("flex shrink-0 flex-col gap-0.5 border-t border-line p-1.5", collapsed && "items-center")}>
        <ThemeMenu collapsed={collapsed} />
        <Tip label="Sign out" enabled={collapsed}>
          <Button
            variant="ghost"
            size={collapsed ? "icon" : "md"}
            onClick={onSignOut}
            disabled={signingOut}
            aria-label={collapsed ? "Sign out" : undefined}
            className={collapsed ? "" : "w-full justify-start px-2.5"}
          >
            {signingOut ? (
              <LoaderCircle aria-hidden="true" className="size-4 motion-safe:animate-spin" />
            ) : (
              <LogOut aria-hidden="true" className="size-4" />
            )}
            {!collapsed && <span>Sign out</span>}
          </Button>
        </Tip>
      </div>
    </div>
  );
}

export function AppShell({
  children,
  onSignOut,
  notice,
  onDismissNotice,
}: {
  children: ReactNode;
  /** Ends the session; the app re-probes the hub afterwards. */
  onSignOut: () => Promise<void>;
  /** A dismissible shell-level message (for example, auth disabled on the hub). */
  notice?: string;
  onDismissNotice?: () => void;
}) {
  const path = usePath();
  const { hub } = useHub();
  const serverVersion = formatServerVersion(hub?.serverVersion);
  const [collapsed, setCollapsed] = useState(readCollapsed);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [paletteOpen, setPaletteOpen] = useState(false);
  const signOut = useAction();

  const toggleCollapsed = () =>
    setCollapsed((c) => {
      try {
        window.localStorage.setItem(COLLAPSE_KEY, c ? "expanded" : "collapsed");
      } catch {
        // Storage unavailable: the choice lasts for this page only.
      }
      return !c;
    });

  // Navigating from the drawer closes it.
  useEffect(() => setDrawerOpen(false), [path]);

  useEffect(() => {
    // Another modal surface (confirm dialog, drawer, open menu) keeps the
    // keyboard; the shortcuts only open the palette over the plain shell.
    const otherModalOpen = () =>
      document.querySelector('[role="dialog"], [role="alertdialog"], [role="menu"]') !== null;
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && !e.altKey && !e.shiftKey && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setPaletteOpen((open) => (open ? false : !otherModalOpen()));
      } else if (e.key === "/" && !e.metaKey && !e.ctrlKey && !e.altKey && !isEditable(e.target)) {
        if (otherModalOpen()) return;
        e.preventDefault();
        setPaletteOpen(true);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const runSignOut = useCallback(() => {
    setDrawerOpen(false);
    void signOut.run(onSignOut);
  }, [onSignOut, signOut.run]);
  const openPalette = () => {
    setDrawerOpen(false);
    setPaletteOpen(true);
  };

  const sidebarProps = {
    onOpenPalette: openPalette,
    onSignOut: runSignOut,
    signingOut: signOut.busy,
  };

  return (
    <Tooltip.Provider delayDuration={300} skipDelayDuration={150}>
      <a
        href="#main-content"
        className="fixed top-2 left-2 z-[60] -translate-y-20 rounded-md bg-accent-solid px-3 py-2 text-sm font-medium text-on-accent focus:translate-y-0"
      >
        Skip to content
      </a>
      <div className="flex min-h-dvh bg-canvas text-fg">
        <aside
          aria-label="Sidebar"
          className={cx(
            "sticky top-0 hidden h-dvh shrink-0 border-r border-line bg-panel lg:block",
            collapsed ? "w-[3.75rem]" : "w-64",
          )}
        >
          <SidebarContent collapsed={collapsed} onToggleCollapsed={toggleCollapsed} {...sidebarProps} />
        </aside>

        <Dialog.Root open={drawerOpen} onOpenChange={setDrawerOpen}>
          <div className="flex min-w-0 flex-1 flex-col">
            <header className="sticky top-0 z-30 flex h-14 items-center gap-2 border-b border-line bg-panel/95 px-3 backdrop-blur lg:hidden">
              <Dialog.Trigger asChild>
                <Button variant="ghost" size="icon" aria-label="Open navigation">
                  <Menu aria-hidden="true" className="size-5" />
                </Button>
              </Dialog.Trigger>
              <Link to="/" className="flex items-center gap-2 text-fg no-underline">
                <span className="flex size-7 items-center justify-center rounded-md bg-accent-solid text-on-accent">
                  <Waypoints aria-hidden="true" className="size-4" />
                </span>
                <span className="text-[0.9375rem] font-semibold tracking-tight">lotan hub</span>
              </Link>
              {serverVersion && (
                <span
                  aria-label={`Server version ${serverVersion}`}
                  className="font-mono text-xs text-muted tabular-nums"
                >
                  {serverVersion}
                </span>
              )}
              <span className="flex-1" />
              <ConnectionStatus collapsed />
              <Button variant="ghost" size="icon" aria-label="Open command palette" onClick={openPalette}>
                <Search aria-hidden="true" className="size-4" />
              </Button>
            </header>

            {signOut.error && (
              <div
                role="alert"
                className="flex items-start gap-3 border-b border-line bg-danger-tint px-4 py-2.5 text-sm text-danger lg:px-8"
              >
                <p className="flex-1">Sign out failed: {signOut.error}</p>
                <Button variant="ghost" size="sm" onClick={signOut.clearError}>
                  Dismiss
                </Button>
              </div>
            )}
            {notice && (
              <div
                role="status"
                className="flex items-start gap-3 border-b border-line bg-accent-tint px-4 py-2.5 text-sm text-fg lg:px-8"
              >
                <p className="flex-1">{notice}</p>
                {onDismissNotice && (
                  <Button variant="ghost" size="sm" onClick={onDismissNotice}>
                    Dismiss
                  </Button>
                )}
              </div>
            )}

            <main id="main-content" tabIndex={-1} className="screen w-full min-w-0 flex-1 outline-none">
              <div className="mx-auto w-full max-w-[1400px] px-4 py-5 sm:px-6 lg:px-8 lg:py-6">{children}</div>
            </main>
          </div>

          <Dialog.Portal>
            <Dialog.Overlay className="fixed inset-0 z-40 bg-scrim lg:hidden" />
            <Dialog.Content
              aria-describedby={undefined}
              className="fixed inset-y-0 left-0 z-50 w-[min(18rem,86vw)] border-r border-line bg-panel shadow-overlay lg:hidden"
            >
              <Dialog.Title className="sr-only">Navigation</Dialog.Title>
              <SidebarContent collapsed={false} onClose={() => setDrawerOpen(false)} {...sidebarProps} />
            </Dialog.Content>
          </Dialog.Portal>
        </Dialog.Root>
      </div>
      <CommandPalette open={paletteOpen} onOpenChange={setPaletteOpen} onSignOut={runSignOut} />
    </Tooltip.Provider>
  );
}

/** A full-page placeholder shown while the first hub probe is in flight. */
export function ShellSkeleton() {
  return (
    <div className="flex min-h-dvh bg-canvas" role="status" aria-live="polite">
      <span className="sr-only">Connecting to the lotan hub…</span>
      <div aria-hidden="true" className="hidden w-64 shrink-0 flex-col gap-3 border-r border-line bg-panel p-3 lg:flex">
        <div className="h-8 w-32 rounded-md bg-hover motion-safe:animate-pulse" />
        <div className="h-8 rounded-md bg-hover motion-safe:animate-pulse" />
        {Array.from({ length: 6 }, (_, i) => (
          <div key={i} className="h-6 rounded-md bg-hover motion-safe:animate-pulse" />
        ))}
      </div>
      <div aria-hidden="true" className="flex flex-1 flex-col gap-4 p-6">
        <div className="h-7 w-48 rounded-md bg-hover motion-safe:animate-pulse" />
        <div className="flex flex-wrap gap-4">
          {Array.from({ length: 3 }, (_, i) => (
            <div key={i} className="h-36 min-w-64 flex-1 rounded-xl border border-line bg-panel motion-safe:animate-pulse" />
          ))}
        </div>
      </div>
    </div>
  );
}
