package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"path/filepath"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/secret"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupSecretsTestDB(t *testing.T, watchInterval time.Duration) *gorm.DB {
	t.Helper()
	if watchInterval <= 0 {
		// No background watcher touching this DB concurrently — plain
		// :memory: is fine (and avoids Windows file-handle cleanup issues).
		db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		require.NoError(t, err)
		migrateForSecrets(t, db)
		return db
	}
	// File-based (not :memory:) — the watcher goroutine and the test poll on
	// separate pooled connections, and an in-memory SQLite DB is
	// per-connection, so a second pooled conn would see no tables.
	// The caller must let the watcher drain and close the pool before
	// TempDir cleanup (Windows refuses to delete open files).
	path := filepath.Join(t.TempDir(), "secrets_test.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	migrateForSecrets(t, db)
	t.Cleanup(func() {
		time.Sleep(2 * watchInterval) // let a tick-in-flight observe ctx.Done
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return db
}

// migrateForSecrets creates every table the startup audit and the plaintext migration read.
func migrateForSecrets(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.AutoMigrate(&model.SystemSetting{}, &model.Provider{}, &guardrail.ReviewService{}, &model.SSOProvider{}))
	// mcp.MCPServer declares defaults sqlite cannot parse; the audit reads two columns.
	require.NoError(t, db.Exec(`CREATE TABLE mcp_servers (id integer primary key, auth_config json)`).Error)
}

func randomKeyBase64(t *testing.T, size int) string {
	t.Helper()
	raw := make([]byte, size)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(raw)
}

func stdCrypto(t *testing.T) crypto.CryptoProvider {
	t.Helper()
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	return cp
}

// seedProvider stores one provider whose key is encrypted with store.
func seedProvider(t *testing.T, db *gorm.DB, store *secret.EncryptedDBStore) {
	t.Helper()
	apiKey, err := store.Encrypt("sk-provider")
	require.NoError(t, err)
	require.NoError(t, db.Create(&model.Provider{
		Name: "p1", DisplayName: "P1", AdapterType: "openai",
		BaseURL: "https://1.2.4.8", APIKey: apiKey,
	}).Error)
}

func providerKey(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var p model.Provider
	require.NoError(t, db.Where("name = ?", "p1").First(&p).Error)
	return p.APIKey
}

func recordedSettings(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []model.SystemSetting
	require.NoError(t, db.Find(&rows).Error)
	out := map[string]string{}
	for _, row := range rows {
		out[row.Key] = row.Value
	}
	return out
}

// TestEncryptionWatcher_HotReload covers the deployments that still record their key in the
// database: the store is active at startup, another instance changes the row.
func TestEncryptionWatcher_HotReload(t *testing.T) {
	db := setupSecretsTestDB(t, 50*time.Millisecond)
	cp := stdCrypto(t)

	key1 := randomKeyBase64(t, cp.CipherKeySize())
	key2 := randomKeyBase64(t, cp.CipherKeySize())

	resolver := secret.NewSecretResolver(0)
	store, err := secret.NewEncryptedDBStore(key1, cp)
	require.NoError(t, err)
	resolver.Register(store)
	resolver.Register(store.AsV2())

	require.NoError(t, db.Create(&model.SystemSetting{Key: secret.KeyEncryption, Value: key1}).Error)

	activeKey := key1
	activeKeyPtr := &activeKey

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runEncryptionWatcher(ctx, db, resolver, store, activeKeyPtr, 50*time.Millisecond)

	// Rotate the row.
	require.NoError(t, db.Model(&model.SystemSetting{}).Where("key = ?", secret.KeyEncryption).Update("value", key2).Error)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if *activeKeyPtr == key2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	assert.Equal(t, key2, *activeKeyPtr, "active key must hot-reload to the rotated value")

	// The key held until now stays as the fallback: a value another instance
	// wrote under it before it reloaded still opens.
	retired, err := secret.NewEncryptedDBStore(key1, cp)
	require.NoError(t, err)
	leftBehind, err := retired.Encrypt("written-before-the-reload")
	require.NoError(t, err)
	plain, err := store.Decrypt(leftBehind)
	require.NoError(t, err, "a value under the retired key must still decrypt after the reload")
	assert.Equal(t, "written-before-the-reload", plain)
}

// A deployment that moved its key into its configuration — CL_ENCRYPTION_KEY now holds what the
// database recorded — loses the database copies at startup: they would hand every stored secret
// to anyone who gets a dump.
func TestBuildSecrets_ReleasesTheDatabaseCopiesTheConfigurationHolds(t *testing.T) {
	db := setupSecretsTestDB(t, 0)
	cp := stdCrypto(t)
	active, retired := randomKeyBase64(t, cp.CipherKeySize()), randomKeyBase64(t, cp.CipherKeySize())
	store, err := secret.NewEncryptedDBStore(active, cp)
	require.NoError(t, err)
	seedProvider(t, db, store)
	require.NoError(t, db.Create(&model.SystemSetting{Key: secret.KeyEncryption, Value: active}).Error)
	require.NoError(t, db.Create(&model.SystemSetting{Key: secret.KeyEncryptionPrevious, Value: retired}).Error)

	cfg := &config.Config{}
	cfg.SecretManager.EncryptionKey = active
	cfg.SecretManager.PreviousEncryptionKey = retired
	bundle := buildSecrets(db, cfg, &Extensions{}, cp, nil)
	defer bundle.CleanupCancel()

	left := recordedSettings(t, db)
	assert.NotContains(t, left, secret.KeyEncryption, "the active key is still in the database")
	assert.NotContains(t, left, secret.KeyEncryptionPrevious, "the retired key is still in the database")
	assert.Equal(t, active, *bundle.ActiveKeyPtr)
	plain, err := bundle.EncStore.Decrypt(providerKey(t, db))
	require.NoError(t, err, "the provider key must open under the configured key")
	assert.Equal(t, "sk-provider", plain)
}

// A configuration key that is not the one the database recorded changes nothing: the row is what
// the secrets are written with, and it stays in use until the operator rotates.
func TestBuildSecrets_KeepsADatabaseKeyTheConfigurationDoesNotHold(t *testing.T) {
	db := setupSecretsTestDB(t, 0)
	cp := stdCrypto(t)
	recorded, other := randomKeyBase64(t, cp.CipherKeySize()), randomKeyBase64(t, cp.CipherKeySize())
	store, err := secret.NewEncryptedDBStore(recorded, cp)
	require.NoError(t, err)
	seedProvider(t, db, store)
	require.NoError(t, db.Create(&model.SystemSetting{Key: secret.KeyEncryption, Value: recorded}).Error)

	cfg := &config.Config{}
	cfg.SecretManager.EncryptionKey = other
	bundle := buildSecrets(db, cfg, &Extensions{}, cp, nil)
	defer bundle.CleanupCancel()

	assert.Equal(t, recorded, recordedSettings(t, db)[secret.KeyEncryption], "the key row was removed")
	assert.Equal(t, recorded, *bundle.ActiveKeyPtr, "the database key must win over the configuration")
	plain, err := bundle.EncStore.Decrypt(providerKey(t, db))
	require.NoError(t, err)
	assert.Equal(t, "sk-provider", plain)
}

// TestBuildSecrets_KeylessFreshInstall ensures the bundle shape when no key exists anywhere (a
// deployment that has not set CL_ENCRYPTION_KEY yet): plaintext mode, no crash.
func TestBuildSecrets_KeylessFreshInstall(t *testing.T) {
	db := setupSecretsTestDB(t, 0)
	cfg := &config.Config{}

	bundle := buildSecrets(db, cfg, &Extensions{}, stdCrypto(t), nil)
	defer bundle.CleanupCancel()
	assert.Nil(t, bundle.EncStore)
	assert.Equal(t, "", *bundle.ActiveKeyPtr)
}
