import { useCallback, useEffect, useState } from "react";
import { api, UnauthorizedError } from "./api";
import { AppShell, ShellSkeleton } from "./components/AppShell";
import { AuthGate } from "./components/AuthGate";
import { HubContext, useHubStream } from "./hub";
import { match, usePath } from "./router";
import { useTheme } from "./theme";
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
  if ((m = match("/supervisors/:id/chat", path))) return <SupervisorScreen supervisorId={m.id} tab="chat" />;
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

function Dashboard({
  onSignOut,
  notice,
  onDismissNotice,
}: {
  onSignOut: () => Promise<void>;
  notice: string;
  onDismissNotice: () => void;
}) {
  const state = useHubStream();
  return (
    <HubContext.Provider value={state}>
      <AppShell onSignOut={onSignOut} notice={notice} onDismissNotice={onDismissNotice}>
        <Routes />
      </AppShell>
    </HubContext.Provider>
  );
}

type Access = "checking" | "signed-out" | "ok";

const AUTH_DISABLED_NOTICE =
  "Signed out, but this hub does not require sign-in, so the dashboard stays available.";

/**
 * Probes /api/v1/hub first: a 401 shows the sign-in screen, anything else
 * (including a hub that is down, which the event stream keeps retrying)
 * shows the dashboard.
 */
export function App() {
  // Subscribing keeps <html data-theme> in sync for every screen, AuthGate included.
  useTheme();
  const [access, setAccess] = useState<Access>("checking");
  const [notice, setNotice] = useState("");
  const probe = useCallback(
    () =>
      api.hub().then(
        (): Access => "ok",
        (err: unknown): Access => (err instanceof UnauthorizedError ? "signed-out" : "ok"),
      ),
    [],
  );
  const recheck = useCallback(() => {
    void probe().then(setAccess);
  }, [probe]);
  useEffect(recheck, [recheck]);

  const signOut = useCallback(async () => {
    await api.deleteSession();
    const next = await probe();
    setNotice(next === "ok" ? AUTH_DISABLED_NOTICE : "");
    setAccess(next);
  }, [probe]);

  if (access === "checking") return <ShellSkeleton />;
  if (access === "signed-out") return <AuthGate onAuthenticated={recheck} />;
  return <Dashboard onSignOut={signOut} notice={notice} onDismissNotice={() => setNotice("")} />;
}
