package secret

import (
	"fmt"
	"time"

	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

// system_settings rows holding the master key and the key the last rotation retired — both
// plaintext, which is why the configuration is where a key should live — and the time of that
// rotation (a timestamp only).
const (
	KeyEncryption          = "encryption_key"
	KeyEncryptionPrevious  = "encryption_key_previous"
	KeyEncryptionRotatedAt = "encryption_key_rotated_at"
)

// Where the active key comes from.
const (
	KeySourceEnvironment = "environment" // the configuration (CL_ENCRYPTION_KEY)
	KeySourceDatabase    = "database"    // a system_settings row: a deployment that has not moved its key out yet
	KeySourceNone        = "none"
)

// KeyInfo describes the active key without revealing it.
type KeyInfo struct {
	Source         string     // KeySourceEnvironment, KeySourceDatabase or KeySourceNone
	DatabaseCopy   bool       // system_settings holds the active key in plaintext
	PreviousSource string     // KeySourceEnvironment, KeySourceDatabase or "" when no fallback is armed
	LastRotatedAt  *time.Time // when the key last changed; nil when no rotation recorded it
}

// InitActiveEncryption resolves the active encryption key and constructs an
// EncryptedDBStore. Key precedence: a DB system_setting "encryption_key" left by an
// earlier rotation or setup wizard takes priority over the config key; if the DB key is
// invalid, it falls back to the config key.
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

// DescribeKey names where the active key and its fallback come from. cfgKey and cfgPrevious are
// the configured keys, activeKey the one InitActiveEncryptionWithPrevious resolved.
func DescribeKey(db *gorm.DB, cfgKey, cfgPrevious, activeKey string) KeyInfo {
	info := KeyInfo{Source: KeySourceNone}
	if activeKey == "" {
		return info
	}
	info.Source = KeySourceEnvironment
	if recorded, ok := readSetting(db, KeyEncryption); ok && recorded != "" {
		info.DatabaseCopy = true
		info.Source = KeySourceDatabase
	}
	// Same precedence as PreviousKey: the row first, the configuration second.
	if retired, ok := readSetting(db, KeyEncryptionPrevious); ok && isOtherKey(retired, activeKey) {
		info.PreviousSource = KeySourceDatabase
	} else if isOtherKey(cfgPrevious, activeKey) {
		info.PreviousSource = KeySourceEnvironment
	}
	if at, ok := readSetting(db, KeyEncryptionRotatedAt); ok {
		if parsed, err := time.Parse(time.RFC3339, at); err == nil {
			info.LastRotatedAt = &parsed
		}
	}
	return info
}

// ReleaseDBKeyCopy removes the plaintext copies of the master key from system_settings — only the
// ones the configuration demonstrably holds: the active row while it equals cfgKey, the row of the
// retired key while it equals cfgPrevious. Any other row stays; removing it would cost a key the
// configuration does not have. It reports what it removed.
func ReleaseDBKeyCopy(db *gorm.DB, cfgKey, cfgPrevious string) (active, previous bool, err error) {
	if cfgKey != "" {
		res := db.Where("system_settings.key = ? AND value = ?", KeyEncryption, cfgKey).Delete(&model.SystemSetting{})
		if res.Error != nil {
			return false, false, fmt.Errorf("release %s: %w", KeyEncryption, res.Error)
		}
		active = res.RowsAffected > 0
	}
	if cfgPrevious != "" {
		res := db.Where("system_settings.key = ? AND value = ?", KeyEncryptionPrevious, cfgPrevious).Delete(&model.SystemSetting{})
		if res.Error != nil {
			return active, false, fmt.Errorf("release %s: %w", KeyEncryptionPrevious, res.Error)
		}
		previous = res.RowsAffected > 0
	}
	return active, previous, nil
}

// readSetting returns a system_settings row's value and whether the row exists.
func readSetting(db *gorm.DB, key string) (string, bool) {
	var row model.SystemSetting
	if err := db.Where("system_settings.key = ?", key).First(&row).Error; err != nil {
		return "", false
	}
	return row.Value, true
}
