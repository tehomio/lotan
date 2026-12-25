package huboidc

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"
)

const nonceHashPrefix = "sha256:"

// NewNonce returns a fresh one-time nonce (64 hex characters from 32 random
// bytes) and its NonceHash; the caller stores only the hash.
func NewNonce() (nonce, hash string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	nonce = hex.EncodeToString(b[:])
	return nonce, NonceHash(nonce), nil
}

// NonceHash is "sha256:<hex>" of nonce.
func NonceHash(nonce string) string {
	sum := sha256.Sum256([]byte(nonce))
	return nonceHashPrefix + hex.EncodeToString(sum[:])
}

// VerifyNonce reports whether nonce hashes to storedHash, comparing in
// constant time after trimming both. An empty nonce or an empty (voided)
// storedHash never verifies, so a caller makes a nonce single-use by voiding
// its stored hash, or moving its record past the state that accepts it, in
// the same update that accepts the claim.
func VerifyNonce(nonce, storedHash string) bool {
	nonce = strings.TrimSpace(nonce)
	storedHash = strings.TrimSpace(storedHash)
	if nonce == "" || storedHash == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(NonceHash(nonce)), []byte(storedHash)) == 1
}
