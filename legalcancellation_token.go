package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"time"
)

const (
	confirmationTokenBytes  = 32
	confirmationTokenLength = 43 // base64url without padding of 32 bytes
	confirmationTokenTTL    = 30 * 24 * time.Hour
)

// newConfirmationToken returns a random token for the confirmation link and
// the hash stored in its place; the token itself is never stored.
func newConfirmationToken() (token, hash string, err error) {
	raw := make([]byte, confirmationTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	token = base64.RawURLEncoding.EncodeToString(raw)
	return token, hashConfirmationToken(token), nil
}

// hashConfirmationToken is the lookup key of a token: hex SHA-256. The token
// has 256 random bits, so a plain hash is enough.
func hashConfirmationToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// wellFormedToken rejects anything that cannot be a token before it reaches
// the database.
func wellFormedToken(token string) bool {
	if len(token) != confirmationTokenLength {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	return err == nil && len(decoded) == confirmationTokenBytes
}
