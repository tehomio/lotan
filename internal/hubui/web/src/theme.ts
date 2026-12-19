// Dark/light theme state. The inline script in index.html applies the same
// resolution before first paint (no flash); this module keeps it live: an
// explicit choice persists in localStorage, "system" follows
// prefers-color-scheme, and with no OS preference the hub stays dark.
import { useSyncExternalStore } from "react";

export type ThemeMode = "dark" | "light" | "system";
export type Theme = "dark" | "light";

/** The localStorage key the index.html boot script reads too. */
export const THEME_KEY = "lotan.hubui.theme";

const LIGHT_QUERY = "(prefers-color-scheme: light)";

function lightQuery(): MediaQueryList | null {
  return typeof window.matchMedia === "function" ? window.matchMedia(LIGHT_QUERY) : null;
}

/** The choice made while localStorage refused writes; it lasts for this page. */
let unsavedMode: ThemeMode | null = null;

function readMode(): ThemeMode {
  if (unsavedMode) return unsavedMode;
  try {
    const v = window.localStorage.getItem(THEME_KEY);
    return v === "dark" || v === "light" ? v : "system";
  } catch {
    return "system";
  }
}

/** Dark-first: "system" is light only when the OS asks for light. */
export function resolveTheme(mode: ThemeMode, prefersLight: boolean): Theme {
  if (mode === "system") return prefersLight ? "light" : "dark";
  return mode;
}

function applyTheme(theme: Theme) {
  const root = document.documentElement;
  root.dataset.theme = theme;
  root.style.colorScheme = theme;
}

interface ThemeSnapshot {
  mode: ThemeMode;
  theme: Theme;
}

const listeners = new Set<() => void>();
let snapshot: ThemeSnapshot | null = null;
/** The MediaQueryList subscribed to, so the same instance is unsubscribed. */
let watched: MediaQueryList | null = null;

function compute(): ThemeSnapshot {
  const mode = readMode();
  return { mode, theme: resolveTheme(mode, lightQuery()?.matches ?? false) };
}

function refresh() {
  const next = compute();
  if (!snapshot || next.mode !== snapshot.mode || next.theme !== snapshot.theme) {
    snapshot = next;
    applyTheme(next.theme);
    listeners.forEach((l) => l());
  }
}

function subscribe(cb: () => void) {
  listeners.add(cb);
  if (listeners.size === 1) {
    watched = lightQuery();
    watched?.addEventListener("change", refresh);
    window.addEventListener("storage", refresh);
  }
  return () => {
    listeners.delete(cb);
    if (listeners.size === 0) {
      watched?.removeEventListener("change", refresh);
      watched = null;
      window.removeEventListener("storage", refresh);
    }
  };
}

function getSnapshot(): ThemeSnapshot {
  if (!snapshot) {
    snapshot = compute();
    applyTheme(snapshot.theme);
  }
  return snapshot;
}

/** Persists mode ("system" forgets the explicit choice) and applies it now. */
export function setThemeMode(mode: ThemeMode) {
  try {
    if (mode === "system") window.localStorage.removeItem(THEME_KEY);
    else window.localStorage.setItem(THEME_KEY, mode);
    unsavedMode = null;
  } catch {
    // Storage unavailable (private mode): keep the choice for this page only.
    unsavedMode = mode;
  }
  snapshot = null;
  refresh();
}

/** The active mode and resolved theme; re-renders on any change. */
export function useTheme(): ThemeSnapshot & { setMode: (m: ThemeMode) => void } {
  const s = useSyncExternalStore(subscribe, getSnapshot);
  return { ...s, setMode: setThemeMode };
}
