// The sign-in screen shown while the hub answers 401: it exchanges the hub's
// bearer token (~/.shachar/server.token) for an HttpOnly session cookie. The
// token is never stored by the page and never put in a query string; a
// #token=... fragment (which browsers do not send to the server) is consumed
// once and cleared from the address bar.
import { useEffect, useRef, useState, type FormEvent } from "react";
import { api, UnauthorizedError } from "../api";
import { ErrorText, useAction } from "../ui";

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
  const { busy, error, run } = useAction();
  const [rejected, setRejected] = useState(false);
  const tried = useRef(false);

  const signIn = async (value: string) => {
    setRejected(false);
    const ok = await run(async () => {
      try {
        await api.createSession(value);
      } catch (err) {
        if (err instanceof UnauthorizedError) setRejected(true);
        throw err;
      }
    });
    if (ok) onAuthenticated();
  };

  useEffect(() => {
    if (tried.current) return;
    tried.current = true;
    const fromFragment = takeFragmentToken();
    if (fromFragment) void signIn(fromFragment);
  }, []);

  const submit = (e: FormEvent) => {
    e.preventDefault();
    const value = token.trim();
    setToken("");
    if (value) void signIn(value);
  };

  return (
    <main>
      <div className="card">
        <h1>Sign in to the shachar hub</h1>
        <p className="muted">
          Paste the hub token from <code>~/.shachar/server.token</code> on the machine running{" "}
          <code>shachar-server</code>.
        </p>
        <form onSubmit={submit}>
          <label>
            Hub token{" "}
            <input
              type="password"
              autoComplete="off"
              value={token}
              onChange={(e) => setToken(e.target.value)}
              disabled={busy}
            />
          </label>{" "}
          <button type="submit" disabled={busy || token.trim() === ""}>
            Sign in
          </button>
        </form>
        {rejected ? <p className="error">The hub did not accept that token.</p> : <ErrorText error={error} />}
      </div>
    </main>
  );
}
