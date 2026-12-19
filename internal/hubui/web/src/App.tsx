import { useCallback, useEffect, useState } from "react";
import { api, UnauthorizedError } from "./api";
import { AuthGate } from "./components/AuthGate";
import { HubContext, activeQuestions, repoLabel, useHub, useHubStream } from "./hub";
import { Link, match, usePath } from "./router";
import { Empty } from "./ui";
import { Overview } from "./screens/Overview";
import { Tokens } from "./screens/Tokens";
import { REPO_TABS, RepoPage, type RepoTab } from "./screens/RepoPage";
import { SupervisorScreen, Supervisors } from "./screens/Supervisors";
import { AttachScreen, Terminals } from "./screens/Terminals";

function Routes() {
  const path = usePath();
  let m: Record<string, string> | null;
  if (path === "/" || path === "") return <Overview />;
  if (path === "/supervisors") return <Supervisors />;
  if ((m = match("/supervisors/:id", path))) return <SupervisorScreen supervisorId={m.id} />;
  if (path === "/terminals") return <Terminals />;
  if (path === "/tokens") return <Tokens />;
  if ((m = match("/terminals/:client/:machine/:terminal", path))) {
    return <AttachScreen clientId={m.client} machine={m.machine} terminal={m.terminal} />;
  }
  if ((m = match("/repos/:client", path))) return <RepoPage clientId={m.client} tab="" />;
  if ((m = match("/repos/:client/:tab", path))) {
    const tab = REPO_TABS.find(([k]) => k === m!.tab)?.[0];
    if (tab !== undefined) return <RepoPage clientId={m.client} tab={tab as RepoTab} />;
  }
  return <Empty>Page not found.</Empty>;
}

function Nav() {
  const path = usePath();
  const hubState = useHub();
  const { connected, hub, clients } = hubState;
  const pendingQuestions = activeQuestions(hubState).length;
  return (
    <nav className="top">
      <Link to="/" className="brand">
        lotan hub
      </Link>
      <Link to="/" className={path === "/" ? "active" : ""}>
        Overview
      </Link>
      {clients.map((c) => (
        <Link
          key={c.clientId}
          to={`/repos/${encodeURIComponent(c.clientId)}`}
          className={path.startsWith(`/repos/${encodeURIComponent(c.clientId)}`) ? "active" : ""}
          title={c.repoKey || c.clientId}
        >
          {repoLabel(c, clients)}
        </Link>
      ))}
      <Link to="/supervisors" className={path.startsWith("/supervisors") ? "active" : ""}>
        Supervisors
        {pendingQuestions > 0 && (
          <span className="badge warn" title="Pending worker questions">
            {pendingQuestions}
          </span>
        )}
      </Link>
      <Link to="/terminals" className={path.startsWith("/terminals") ? "active" : ""}>
        Terminals
      </Link>
      <Link to="/tokens" className={path === "/tokens" ? "active" : ""}>
        Tokens
      </Link>
      <span className="spacer" />
      <span className={`conn ${connected ? "on" : "off"}`} title={hub ? `hub ${hub.serverVersion}` : ""}>
        {connected ? "connected" : "reconnecting…"}
      </span>
    </nav>
  );
}

function Dashboard() {
  const state = useHubStream();
  return (
    <HubContext.Provider value={state}>
      <Nav />
      <main>
        <Routes />
      </main>
    </HubContext.Provider>
  );
}

type Access = "checking" | "signed-out" | "ok";

/**
 * Probes /api/v1/hub first: a 401 shows the sign-in screen, anything else
 * (including a hub that is down, which the event stream keeps retrying)
 * shows the dashboard.
 */
export function App() {
  const [access, setAccess] = useState<Access>("checking");
  const probe = useCallback(() => {
    api.hub().then(
      () => setAccess("ok"),
      (err: unknown) => setAccess(err instanceof UnauthorizedError ? "signed-out" : "ok"),
    );
  }, []);
  useEffect(probe, [probe]);
  if (access === "checking") return null;
  if (access === "signed-out") return <AuthGate onAuthenticated={probe} />;
  return <Dashboard />;
}
