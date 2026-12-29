package axo

import (
	"crypto/sha256"
	"encoding/hex"
)

// CredentialID identifies the exact upstream credential within a channel, never
// its position or display label. OAuth callers use objects.OAuthCredentialRef.
func CredentialID(ref string) string {
	sum := sha256.Sum256([]byte(ref))
	return hex.EncodeToString(sum[:])
}
