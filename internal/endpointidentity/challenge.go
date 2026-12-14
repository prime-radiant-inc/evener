// Package endpointidentity proves that an endpoint holds a shared token
// without sending the token to the peer. The caller offers a fresh nonce;
// the endpoint returns an HMAC of that nonce keyed by the token.
package endpointidentity

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
)

const (
	// HubHealthDomain separates hub health proofs from other token uses.
	HubHealthDomain = "evener-hub-health-v1\x00"
	// NonceParam is the health query parameter carrying the caller's nonce.
	NonceParam    = "nonce"
	nonceBytes    = 32
	maxNonceBytes = 256
)

// NewNonce returns a fresh random nonce.
func NewNonce() (string, error) {
	var buf [nonceBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// Proof returns the endpoint's proof for nonce, or "" when the token or nonce
// is empty or the nonce is unreasonably large.
func Proof(token, domain, nonce string) string {
	if token == "" || nonce == "" || len(nonce) > maxNonceBytes {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte(domain))
	_, _ = mac.Write([]byte(nonce))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Valid reports whether proof is the endpoint's proof for nonce.
func Valid(token, domain, nonce, proof string) bool {
	expected := Proof(token, domain, nonce)
	if expected == "" || proof == "" {
		return false
	}
	return hmac.Equal([]byte(expected), []byte(proof))
}
