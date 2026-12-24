## REMOVED Requirements

### Requirement: One view of the shared state dir

**Reason:** Specified the deleted standalone `lotan web` HTTP server (`GET /`, `GET /api/board`, `[web] refresh_seconds`). The shared pure board model (`internal/webview`) is now projected via `lotan-server` (`internal/hubclient/`, `internal/hubserver/`) and rendered by the embedded React Hub Web UI (`internal/hubui/web/`), covered by the standing `lotan-server` and Hub UI requirements in this specification.
**Migration:** Operators view fleet state via `lotan-server` and its Hub Web UI.

### Requirement: The console acts only through the journal

**Reason:** Specified that the standalone `lotan web` server required no authentication and wrote only two journal records; superseded by `lotan-server`'s mandatory bearer/cookie authentication, RBAC, and hub action APIs.
**Migration:** All Hub console actions go through authenticated `lotan-server` `/api/v1/*` routes.

### Requirement: Host allowlist on actions

**Reason:** Specified `POST /actions/*` HTTP `421` enforcement against `[web] hosts` for the deleted standalone `lotan web` server.
**Migration:** `lotan-server` binds `127.0.0.1:7420` by default and enforces bearer/cookie authentication and WebSocket `Origin` checks.

### Requirement: Same-origin mutations

**Reason:** Specified `POST /actions/*` `Origin` and framing headers for the deleted standalone `lotan web` server; superseded by `lotan-server`'s `HttpOnly; SameSite=Strict` session cookie, bearer authentication, and WebSocket `Origin` guard.
**Migration:** Use `lotan-server` session cookie / bearer authentication.
