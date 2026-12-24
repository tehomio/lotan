// Package oidcrp is the hub's OpenID Connect relying party: the validated
// --oidc-config (issuer, client, public URLs, scopes, group-to-role map,
// admin subjects, second-factor rules and session lifetimes) and a Client
// that runs the authorization code flow with PKCE, a single-use state and
// nonce bound to the browser, and full ID-token verification (signature,
// issuer, audience, expiry, nonce). Provider discovery is lazy and retried,
// so the hub starts while the provider is unreachable. The package is
// provider-neutral and never holds or reports the client secret beyond the
// code exchange.
package oidcrp
