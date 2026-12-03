package secret

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// IsReference returns true if s looks like a URI-style secret reference (contains "://").
func IsReference(s string) bool {
	if s == "" || !strings.Contains(s, "://") {
		return false
	}
	scheme := s[:strings.Index(s, "://")]
	if scheme == "" {
		return false
	}
	return scheme != "http" && scheme != "https"
}

// IsEncryptedRef reports whether s is an at-rest encrypted value ("enc://"
// or "enc2://" prefix). Package-level mirror of EncryptedDBStore.IsEncrypted
// for callers that only have a string (e.g. the settings snapshot builder).
func IsEncryptedRef(s string) bool {
	return strings.HasPrefix(s, "enc://") || strings.HasPrefix(s, "enc2://")
}

// ParseScheme splits a URI reference into scheme and key path.
// Returns ("", "", false) if the string is not a reference.
func ParseScheme(ref string) (scheme, keyPath string, ok bool) {
	idx := strings.Index(ref, "://")
	if idx <= 0 {
		return "", "", false
	}
	return ref[:idx], ref[idx+3:], true
}

// sensitiveFields lists extra_config JSONB keys that should be treated as secrets.
var sensitiveFields = map[string]bool{
	"access_key_id":       true,
	"secret_access_key":   true,
	"session_token":       true,
	"service_account_key": true,
	"access_token":        true,
	"api_key":             true,
	"client_secret":       true,
	"private_key":         true,
	"password":            true,
	"auth_token":          true,
	"bearer_token":        true,
}

// IsSensitiveField reports whether an extra_config key should be treated as a secret.
func IsSensitiveField(key string) bool {
	return sensitiveFields[key]
}

// SensitiveFields is kept for backward compatibility. Prefer IsSensitiveField.
var SensitiveFields = sensitiveFields

// MaskKey renders an API key for display: the first 6 and last 4 characters
// around an ellipsis. Keys too short to leave anything undisclosed show "****".
// env:// references pass through the same rule (they are not secrets
// themselves, but the admin view should look uniform).
func MaskKey(plain string) string {
	if len(plain) < 14 {
		return "****"
	}
	return plain[:6] + "…" + plain[len(plain)-4:]
}

// FingerprintKey is the hex sha256 of a key — a duplicate detector that never
// stores the key itself. Only for high-entropy inputs (API keys): a low-entropy
// value would be recoverable from the hash.
func FingerprintKey(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}
