package secret

import (
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

// system_settings rows holding the master key and the key the last rotation retired.
const (
	KeyEncryption         = "encryption_key"
	KeyEncryptionPrevious = "encryption_key_previous"
)

// InitActiveEncryption resolves the active encryption key and constructs an
// EncryptedDBStore. Key precedence: DB system_setting "encryption_key"
// (post-rotation) takes priority over the config key; if the DB key is invalid,
// it falls back to the config key.
//
// Returns:
//   - (nil, "", nil) when no encryption key is configured (plaintext deployment)
//   - (store, activeKey, nil) on success
//   - (nil, "", err) when a key is present but all candidates are invalid
//
// The resolved activeKey is returned so callers (e.g. the server's key-rotation
// watcher) can track the in-use key. Shared by app.buildSecrets and the
// config-export/config-import CLI tools to keep key resolution in one place.
func InitActiveEncryption(db *gorm.DB, cfgKey string, cp crypto.CryptoProvider) (*EncryptedDBStore, string, error) {
	return InitActiveEncryptionWithPrevious(db, cfgKey, "", cp)
}

// InitActiveEncryptionWithPrevious is InitActiveEncryption that also arms the store's fallback
// key, so values a rotation left under the previous key still decrypt (see PreviousKey).
func InitActiveEncryptionWithPrevious(db *gorm.DB, cfgKey, cfgPrevious string, cp crypto.CryptoProvider) (*EncryptedDBStore, string, error) {
	activeKey := cfgKey
	var dbKey model.SystemSetting
	if result := db.Where("system_settings.key = ?", KeyEncryption).First(&dbKey); result.Error == nil && dbKey.Value != "" {
		activeKey = dbKey.Value
	}
	if activeKey == "" {
		return nil, "", nil
	}

	store, err := NewEncryptedDBStore(activeKey, cp)
	if err != nil {
		// DB key invalid: fall back to config key if different.
		if cfgKey != "" && cfgKey != activeKey {
			activeKey = cfgKey
			store, err = NewEncryptedDBStore(activeKey, cp)
		}
		if err != nil {
			return nil, "", err
		}
	}
	if prev := PreviousKey(db, cfgPrevious, activeKey); prev != "" {
		// A malformed row only costs the fallback; the active key is what matters here.
		_ = store.SetPreviousKeys([]string{prev})
	}
	return store, activeKey, nil
}

// PreviousKey returns the key the last rotation retired, used for decryption only: the
// system_settings row when there is one, else the configured one (secret_manager.previous_encryption_key,
// for deployments that name it in the environment). "" when there is none, or when it is the
// active key itself.
func PreviousKey(db *gorm.DB, cfgPrevious, activeKey string) string {
	var row model.SystemSetting
	if result := db.Where("system_settings.key = ?", KeyEncryptionPrevious).First(&row); result.Error == nil && isOtherKey(row.Value, activeKey) {
		return row.Value
	}
	if isOtherKey(cfgPrevious, activeKey) {
		return cfgPrevious
	}
	return ""
}

func isOtherKey(k, active string) bool { return k != "" && k != active }
