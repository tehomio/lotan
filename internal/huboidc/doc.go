// Package huboidc verifies GitHub Actions OIDC tokens presented to the hub
// and holds the one-time nonce engine that binds a CI job to the step the
// hub dispatched it for.
//
// GitHubVerifier checks a token's RS256 signature against a KeySource (a
// JWKSKeySet on GitHubJWKSURL in production, which refetches the set on an
// unknown key id so a key rotation needs no restart), then its iss, aud, exp
// and nbf. WorkflowRun.Mismatch checks the verified Claims name one
// repository's workflow file, ref and event. NewNonce, NonceHash and
// VerifyNonce mint a nonce, store only its "sha256:<hex>" hash and compare a
// presented nonce in constant time; the caller enforces single use by voiding
// the stored hash, or moving its record on, in the update that accepts it.
package huboidc
