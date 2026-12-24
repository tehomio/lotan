// The sign-in screen shown while the hub answers 401: it exchanges the hub's
// bearer token (~/.lotan/server.token) for an HttpOnly session cookie. The
// token is never stored by the page and never put in a query string; a
// #token=... fragment (which browsers do not send to the server) is consumed
// once and cleared from the address bar. A rejected token is cleared; a
// network or server failure keeps what was typed so the operator can retry.
// When the hub offers OpenID Connect (GET /api/v1/auth/methods lists "oidc"),
// a "Sign in with SSO" link below the form starts the hub's OIDC sign-in and
// comes back to this page; until that answer arrives, or when it fails, only
// the token form shows, so admin-token sign-in never depends on it.
import { Eye, EyeOff, LoaderCircle, LogIn, Moon, Sun, Waypoints } from "lucide-react";
import { useEffect, useId, useRef, useState, type FormEvent } from "react";
import { api, errorText, oidcLoginURL, UnauthorizedError } from "../api";
import { useTheme } from "../theme";
import { Button, buttonClass } from "../ui";

/** Reads and clears a #token=... fragment; "" when there is none. */
function takeFragmentToken(): string {
  const hash = window.location.hash.replace(/^#/, "");
  const token = new URLSearchParams(hash).get("token") ?? "";
  if (token) {
    const { pathname, search } = window.location;
    window.history.replaceState(window.history.state, "", pathname + search);
  }
  return token.trim();
}

export function AuthGate({ onAuthenticated }: { onAuthenticated: () => void }) {
  const [token, setToken] = useState("");
  const [reveal, setReveal] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [sso, setSSO] = useState(false);
  const tried = useRef(false);
  const inputRef = useRef<HTMLInputElement>(null);
  const refocus = useRef(false);
  const inputId = useId();
  const hintId = useId();
  const errorId = useId();
  const { theme, setMode } = useTheme();

  const signIn = async (value: string) => {
    setBusy(true);
    setError("");
    try {
      await api.createSession(value);
      onAuthenticated();
    } catch (err) {
      if (err instanceof UnauthorizedError) {
        setToken("");
        setError("The hub did not accept that token.");
      } else {
        setError(`Could not reach the hub (${errorText(err)}). Your token is kept; try again.`);
      }
      setBusy(false);
      refocus.current = true;
    }
  };

  // Refocus only once the input is enabled again (a disabled input ignores focus()).
  useEffect(() => {
    if (busy || !refocus.current) return;
    refocus.current = false;
    inputRef.current?.focus();
  }, [busy]);

  useEffect(() => {
    if (tried.current) return;
    tried.current = true;
    const fromFragment = takeFragmentToken();
    if (fromFragment) void signIn(fromFragment);
  }, []);

  useEffect(() => {
    const ctl = new AbortController();
    // offersSSO rejects only once aborted, when this screen has gone.
    api.offersSSO(ctl.signal).then(setSSO, () => {});
    return () => ctl.abort();
  }, []);

  const submit = (e: FormEvent) => {
    e.preventDefault();
    const value = token.trim();
    if (value && !busy) void signIn(value);
  };

  return (
    <div className="relative flex min-h-dvh items-center justify-center bg-canvas px-4 py-10 text-fg">
      <Button
        variant="ghost"
        size="icon"
        className="absolute top-3 right-3"
        aria-label={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
        onClick={() => setMode(theme === "dark" ? "light" : "dark")}
      >
        {theme === "dark" ? <Sun aria-hidden="true" className="size-4" /> : <Moon aria-hidden="true" className="size-4" />}
      </Button>
      <main className="w-full max-w-sm">
        <div className="mb-6 flex items-center gap-2.5">
          <span className="flex size-9 items-center justify-center rounded-lg bg-accent-solid text-on-accent">
            <Waypoints aria-hidden="true" className="size-5" />
          </span>
          <span className="text-lg font-semibold tracking-tight">lotan hub</span>
        </div>
        <div className="rounded-xl border border-line bg-panel p-6">
          <h1 className="text-xl font-semibold tracking-tight">Sign in to the lotan hub</h1>
          <p id={hintId} className="mt-1.5 text-sm text-muted">
            Paste the hub token from <code className="rounded bg-inset px-1 py-0.5 text-[0.8125rem] text-fg">~/.lotan/server.token</code>{" "}
            on the machine running <code className="rounded bg-inset px-1 py-0.5 text-[0.8125rem] text-fg">lotan-server</code>.
          </p>
          <form onSubmit={submit} className="mt-5 flex flex-col gap-3" noValidate>
            <div>
              <label htmlFor={inputId} className="mb-1.5 block text-sm font-medium">
                Hub token
              </label>
              <div className="relative">
                <input
                  ref={inputRef}
                  id={inputId}
                  type={reveal ? "text" : "password"}
                  autoComplete="off"
                  spellCheck={false}
                  autoFocus
                  value={token}
                  onChange={(e) => setToken(e.target.value)}
                  disabled={busy}
                  aria-invalid={error ? true : undefined}
                  aria-describedby={error ? `${hintId} ${errorId}` : hintId}
                  className="h-10 w-full rounded-md border border-line-strong bg-inset pr-10 pl-3 font-mono text-sm text-fg placeholder:text-subtle disabled:opacity-60"
                />
                <Button
                  variant="ghost"
                  size="icon"
                  className="absolute top-1 right-1"
                  aria-label={reveal ? "Hide token" : "Show token"}
                  aria-pressed={reveal}
                  onClick={() => setReveal((r) => !r)}
                >
                  {reveal ? <EyeOff aria-hidden="true" className="size-4" /> : <Eye aria-hidden="true" className="size-4" />}
                </Button>
              </div>
            </div>
            {error && (
              <p id={errorId} role="alert" className="rounded-md border border-danger/40 bg-danger-tint px-3 py-2 text-sm text-danger">
                {error}
              </p>
            )}
            <Button type="submit" variant="primary" className="h-10 w-full" disabled={busy || token.trim() === ""} aria-busy={busy || undefined}>
              {busy && <LoaderCircle aria-hidden="true" className="size-4 motion-safe:animate-spin" />}
              Sign in
            </Button>
          </form>
          {sso && (
            <>
              <div className="my-5 flex items-center gap-3 text-xs text-muted">
                <span aria-hidden="true" className="h-px flex-1 bg-line" />
                or
                <span aria-hidden="true" className="h-px flex-1 bg-line" />
              </div>
              <a
                href={oidcLoginURL(window.location.pathname + window.location.search + window.location.hash)}
                className={buttonClass("secondary", "md", "h-10 w-full no-underline hover:bg-hover hover:no-underline")}
              >
                <LogIn aria-hidden="true" className="size-4" />
                Sign in with SSO
              </a>
            </>
          )}
        </div>
        <p className="mt-4 text-center text-xs text-muted">The token is exchanged for a browser session; it is never stored by this page.</p>
      </main>
    </div>
  );
}
