# Tasks: hub-oidc-login

## 1. Foundations (parallel)

- [ ] 1.1 **Origin check and allowed origins** (`mid-engineer`; depends: none)
  - Files: `internal/hubserver/{origin,auth,http,attach}.go`, `internal/hubcmd/hubcmd.go`.
  - Acceptance: a foreign-origin change with a valid cookie is `403` and changes nothing; an allowed origin succeeds; bearer calls without an
    origin are unaffected; preflight is answered without credentials; `http` does not match an `https` allowed origin.
- [ ] 1.2 **Session store** (`mid-engineer`; depends: none)
  - Files: `internal/hubstore/{migrations,sessions,store,supervisor_state}.go`.
  - Acceptance: idle and absolute expiry; revocation by id and subject; no usable session id is stored; an existing store upgrades intact.
- [ ] 1.3 **OIDC client and configuration** (`senior-engineer`; depends: none)
  - Files: `internal/oidcrp/**`, `internal/hubcmd/{oidc_config,flags}.go`, `go.mod`.
  - Acceptance: tokens with a wrong issuer, audience, nonce or signature are refused; combining it with `--insecure-no-auth` is
    refused; an unknown key stops startup and is named; no secret
    is logged.

## 2. Sign-in and roles

- [ ] 2.1 **Human roles and sign-in** (`senior-engineer`; depends: 1.1, 1.2, 1.3)
  - Files: `internal/hubserver/{oidc,tiers,auth,http,tokens,api,audit,supervisor_actions}.go`, `internal/hubcmd/{hubcmd,session_cmd}.go`,
    `proto/lotan/hub/v1/http.proto`, `internal/itest/`, `docs/scheduler-web.md`, `openspec/specs/lotan/README.md`.
  - Includes unauthenticated `GET /api/v1/auth/methods`: server version, sign-in methods and capabilities.
  - Acceptance: the scenarios in `specs/lotan/web/spec.md`.
- [ ] 2.2 **SSO button in the embedded dashboard** (`junior-engineer`; depends: 2.1)
  - Files: `internal/hubui/web/src/components/AuthGate.tsx`, `internal/hubui/web/src/api.ts`.
  - Acceptance: shown only when the hub offers OIDC; token sign-in is unchanged; the UI verification suite passes.

## 3. Spec sync and archive

- [x] 3.1 **Sync delta specs and archive** (`mid-engineer`; lotan-tkyh; depends: 2.1, 2.2)
  - Files: `openspec/specs/lotan/{web,supervisor-server-actions}/spec.md`, `openspec/specs/lotan/README.md`.
  - Acceptance: canonical specs carry the 8 ADDED and 3 MODIFIED requirements; `lotan spec check` passes.
