// Cmd/Ctrl+K quick switcher: one filterable list of every route, repository
// (and, once you type, each repository tab), supervisor and theme. A Radix
// Dialog holding a WAI-ARIA combobox: focus stays in the input while
// arrow keys move aria-activedescendant through the listbox.
import * as Dialog from "@radix-ui/react-dialog";
import {
  Bot,
  CornerDownLeft,
  FolderGit2,
  KeyRound,
  LayoutDashboard,
  LogOut,
  MessageSquare,
  Monitor,
  Moon,
  Radar,
  Search,
  SquareTerminal,
  Sun,
  type LucideIcon,
} from "lucide-react";
import { useEffect, useId, useMemo, useState, type KeyboardEvent } from "react";
import { clientRepoScope, isLive, isSupervisorDegraded, isSupervisorLive, partitionClients, repoLabel, useHub } from "../hub";
import { navigate, pathOf } from "../router";
import { REPO_TABS } from "../screens/RepoPage";
import { setThemeMode } from "../theme";
import { cx, Kbd } from "../ui";

export interface PaletteItem {
  id: string;
  group: string;
  label: string;
  /** Secondary text, also matched by the filter. */
  hint?: string;
  icon: LucideIcon;
  /** Listed only once the query is non-empty (keeps the default list short). */
  searchOnly?: boolean;
  run: () => void;
}

/**
 * Scores label against a case-insensitive subsequence query: higher is a
 * better match, -1 is none. Contiguous runs and word starts score highest.
 */
export function fuzzyScore(query: string, text: string): number {
  const q = query.trim().toLowerCase();
  if (!q) return 0;
  const t = text.toLowerCase();
  const direct = t.indexOf(q);
  if (direct >= 0) return 1000 - direct + (direct === 0 || /\W/.test(t[direct - 1]) ? 200 : 0);
  let score = 0;
  let ti = 0;
  let prev = -2;
  for (const ch of q) {
    if (ch === " ") continue;
    const at = t.indexOf(ch, ti);
    if (at < 0) return -1;
    score += at === prev + 1 ? 8 : 1;
    if (at === 0 || /\W/.test(t[at - 1])) score += 4;
    prev = at;
    ti = at + 1;
  }
  return score;
}

function usePaletteItems(onSignOut: () => void): PaletteItem[] {
  const { clients, supervisors } = useHub();
  return useMemo(() => {
    const go = (to: string) => () => navigate(to);
    const items: PaletteItem[] = [
      { id: "nav-overview", group: "Go to", label: "Overview", icon: LayoutDashboard, run: go("/") },
      { id: "nav-supervisors", group: "Go to", label: "Supervisors", icon: Bot, run: go("/supervisors") },
      { id: "nav-terminals", group: "Go to", label: "Terminals", icon: SquareTerminal, run: go("/terminals") },
      { id: "nav-tokens", group: "Go to", label: "Tokens", icon: KeyRound, run: go("/tokens") },
    ];
    const { buildClients, watcherRunners } = partitionClients(clients);
    for (const c of buildClients) {
      const label = repoLabel(c, buildClients);
      const hint = [c.repoKey !== label ? c.repoKey : "", c.host, isLive(c) ? "" : "stale"].filter(Boolean).join(" · ");
      items.push({
        id: `repo-${c.clientId}`,
        group: "Repositories",
        label,
        hint,
        icon: FolderGit2,
        run: go(pathOf("repos", c.clientId)),
      });
      for (const [key, tab] of REPO_TABS) {
        if (!key) continue;
        items.push({
          id: `repo-${c.clientId}-${key}`,
          group: "Repository tabs",
          label: `${label} › ${tab}`,
          hint: c.repoKey,
          icon: FolderGit2,
          searchOnly: true,
          run: go(pathOf("repos", c.clientId, key)),
        });
      }
    }
    for (const r of watcherRunners) {
      const label = r.host || r.clientId;
      const scope = clientRepoScope(r);
      const hint = [scope, isLive(r) ? "" : "stale"].filter(Boolean).join(" · ");
      items.push({
        id: `runner-${r.clientId}`,
        group: "Watcher runners",
        label,
        hint,
        icon: Radar,
        run: () => {
          navigate("/#watcher-runners");
          document.getElementById("watcher-runners")?.scrollIntoView?.();
        },
      });
    }
    for (const s of supervisors) {
      const label = s.host || s.supervisorId;
      const statusHint = isSupervisorLive(s) ? "" : isSupervisorDegraded(s) ? "degraded" : "stale";
      const hint = [s.supervisorId, statusHint].filter(Boolean).join(" · ");
      items.push({
        id: `sup-${s.supervisorId}`,
        group: "Supervisors",
        label,
        hint,
        icon: Bot,
        run: go(pathOf("supervisors", s.supervisorId)),
      });
      items.push({
        id: `sup-${s.supervisorId}-chat`,
        group: "Supervisors",
        label: `${label} › Chat & wakes`,
        hint: s.supervisorId,
        icon: MessageSquare,
        searchOnly: true,
        run: go(pathOf("supervisors", s.supervisorId, "chat")),
      });
    }
    items.push(
      { id: "theme-dark", group: "Theme", label: "Dark theme", icon: Moon, run: () => setThemeMode("dark") },
      { id: "theme-light", group: "Theme", label: "Light theme", icon: Sun, run: () => setThemeMode("light") },
      { id: "theme-system", group: "Theme", label: "System theme", icon: Monitor, run: () => setThemeMode("system") },
      { id: "sign-out", group: "Session", label: "Sign out", icon: LogOut, searchOnly: true, run: onSignOut },
    );
    return items;
  }, [clients, supervisors, onSignOut]);
}

function filterItems(items: PaletteItem[], query: string): PaletteItem[] {
  if (!query.trim()) return items.filter((i) => !i.searchOnly);
  const scored: { item: PaletteItem; score: number; order: number }[] = [];
  items.forEach((item, order) => {
    // The label ranks first; the group name and hint still find an item
    // ("superv" finds every supervisor by host).
    const score = Math.max(fuzzyScore(query, item.label), fuzzyScore(query, `${item.group} ${item.hint ?? ""}`) - 300);
    if (score >= 0) scored.push({ item, score, order });
  });
  scored.sort((a, b) => b.score - a.score || a.order - b.order);
  // One heading per group: groups appear in the order of their best match and
  // keep rank order inside, so the top result stays first.
  const groups = new Map<string, PaletteItem[]>();
  for (const { item } of scored) {
    const g = groups.get(item.group);
    if (g) g.push(item);
    else groups.set(item.group, [item]);
  }
  return [...groups.values()].flat();
}

export function CommandPalette({
  open,
  onOpenChange,
  onSignOut,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onSignOut: () => void;
}) {
  const items = usePaletteItems(onSignOut);
  const [query, setQuery] = useState("");
  const [active, setActive] = useState(0);
  const baseId = useId();
  const listId = `${baseId}-list`;
  const results = useMemo(() => filterItems(items, query), [items, query]);
  const optionId = (i: number) => `${baseId}-opt-${i}`;

  useEffect(() => {
    if (!open) setQuery("");
  }, [open]);
  useEffect(() => setActive(0), [query, open]);
  // Live hub updates can shrink the list while it is open; never point past it.
  const current = Math.min(active, Math.max(results.length - 1, 0));
  useEffect(() => {
    document.getElementById(optionId(current))?.scrollIntoView?.({ block: "nearest" });
  }, [current]);

  const choose = (item: PaletteItem | undefined) => {
    if (!item) return;
    onOpenChange(false);
    item.run();
  };

  const onKeyDown = (e: KeyboardEvent<HTMLInputElement>) => {
    const n = results.length;
    if (e.key === "ArrowDown") {
      e.preventDefault();
      if (n) setActive((current + 1) % n);
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      if (n) setActive((current - 1 + n) % n);
    } else if (e.key === "Home" && n) {
      e.preventDefault();
      setActive(0);
    } else if (e.key === "End" && n) {
      e.preventDefault();
      setActive(n - 1);
    } else if (e.key === "Enter") {
      e.preventDefault();
      choose(results[current]);
    }
  };

  // filterItems keeps each group contiguous, so consecutive runs are the groups.
  const groups: { name: string; entries: { item: PaletteItem; index: number }[] }[] = [];
  results.forEach((item, index) => {
    const last = groups[groups.length - 1];
    if (last && last.name === item.group) last.entries.push({ item, index });
    else groups.push({ name: item.group, entries: [{ item, index }] });
  });

  return (
    <Dialog.Root open={open} onOpenChange={onOpenChange}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-50 bg-scrim" />
        <Dialog.Content
          aria-describedby={undefined}
          className="fixed top-[12vh] left-1/2 z-50 flex max-h-[min(34rem,76vh)] w-[min(40rem,calc(100vw-1.5rem))] -translate-x-1/2 flex-col overflow-hidden rounded-xl border border-line bg-elevated text-fg shadow-overlay"
        >
          <Dialog.Title className="sr-only">Command palette</Dialog.Title>
          <div className="flex items-center gap-2 border-b border-line px-3">
            <Search aria-hidden="true" className="size-4 shrink-0 text-muted" />
            <input
              autoFocus
              role="combobox"
              aria-expanded={results.length > 0}
              aria-controls={results.length ? listId : undefined}
              aria-autocomplete="list"
              aria-activedescendant={results.length ? optionId(current) : undefined}
              aria-label="Search pages, repositories and actions"
              placeholder="Jump to a page, repository or action…"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              onKeyDown={onKeyDown}
              spellCheck={false}
              autoComplete="off"
              className="h-12 min-w-0 flex-1 bg-transparent text-[0.9375rem] text-fg outline-none placeholder:text-subtle"
            />
            <Kbd className="pointer-coarse:hidden">Esc</Kbd>
          </div>
          {results.length > 0 ? (
            <div
              id={listId}
              role="listbox"
              aria-label="Results"
              className="scrollbar-thin min-h-0 flex-1 overflow-y-auto p-1.5"
            >
              {groups.map((g) => (
                <div key={`${g.name}-${g.entries[0].index}`} role="group" aria-label={g.name} className="mb-1">
                  <div aria-hidden="true" className="px-2.5 pt-2 pb-1 text-[0.6875rem] font-semibold tracking-wide text-muted uppercase">
                    {g.name}
                  </div>
                  {g.entries.map(({ item, index }) => {
                    const Icon = item.icon;
                    const selected = index === current;
                    return (
                      <div
                        key={item.id}
                        id={optionId(index)}
                        role="option"
                        aria-selected={selected}
                        onMouseMove={() => !selected && setActive(index)}
                        onClick={() => choose(item)}
                        className={cx(
                          "flex min-h-9 cursor-pointer items-center gap-2.5 rounded-md px-2.5 py-1.5",
                          selected ? "bg-accent-tint text-fg" : "text-fg",
                        )}
                      >
                        <Icon aria-hidden="true" className={cx("size-4 shrink-0", selected ? "text-accent" : "text-muted")} />
                        <span className="min-w-0 truncate">{item.label}</span>
                        {item.hint && <span className="ml-auto min-w-0 truncate pl-3 text-xs text-muted">{item.hint}</span>}
                        {selected && <CornerDownLeft aria-hidden="true" className={cx("size-3.5 shrink-0 text-muted", !item.hint && "ml-auto")} />}
                      </div>
                    );
                  })}
                </div>
              ))}
            </div>
          ) : (
            <p role="status" className="px-3 py-8 text-center text-sm text-muted">
              Nothing matches “{query}”.
            </p>
          )}
          <div className="hidden items-center gap-3 border-t border-line px-3 py-2 text-xs text-muted sm:flex pointer-coarse:hidden">
            <span className="flex items-center gap-1">
              <Kbd>↑</Kbd>
              <Kbd>↓</Kbd> to move
            </span>
            <span className="flex items-center gap-1">
              <Kbd>↵</Kbd> to open
            </span>
            <span className="flex items-center gap-1">
              <Kbd>Esc</Kbd> to close
            </span>
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
