package db

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// NormalizeID converts a UUID (with or without hyphens) into Jellyfin's 32-char lowercase hex format.
func NormalizeID(id string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(id), "-", ""))
}

// NewID generates a random 32-hex-character Jellyfin GUID (UUID v4 without hyphens).
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[:])
}

// DeterministicID derives a stable 32-hex-character GUID from a namespace and key.
// Using deterministic IDs preserves watch progress and favorites across library rescans.
func DeterministicID(namespace, key string) string {
	sum := sha256.Sum256([]byte(namespace + "\x00" + key))
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return hex.EncodeToString(sum[:16])
}

// HashTokenSeed returns a SHA-256 hex digest of an initial bootstrap token.
func HashTokenSeed(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
