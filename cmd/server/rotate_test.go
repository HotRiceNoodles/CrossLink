package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/secret"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/logger"
)

func keyOfByte(b byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = b
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// seedRotationDB seeds a scratch PostgreSQL database with one provider key under keyA,
// next to the settings given, and returns it.
func seedRotationDB(t *testing.T, keyA string, settings ...model.SystemSetting) *dialecttest.PGDB {
	t.Helper()
	pg := dialecttest.PG(t, dialecttest.NoMigrate())
	db := pg.DB
	db.Logger = logger.Default.LogMode(logger.Silent)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.SystemSetting{}, &guardrail.ReviewService{}, &model.SSOProvider{}))
	require.NoError(t, db.Exec(`CREATE TABLE mcp_servers (id BIGSERIAL PRIMARY KEY, auth_config JSONB)`).Error)
	cp := stdCrypto(t)
	store, err := secret.NewEncryptedDBStore(keyA, cp)
	require.NoError(t, err)
	apiKey, err := store.Encrypt("sk-provider")
	require.NoError(t, err)
	require.NoError(t, db.Create(&model.Provider{
		Name: "p1", DisplayName: "P1", AdapterType: "openai", BaseURL: "https://1.2.4.8", APIKey: apiKey,
	}).Error)
	for _, row := range settings {
		require.NoError(t, db.Create(&row).Error)
	}
	return pg
}

func stdCrypto(t *testing.T) crypto.CryptoProvider {
	t.Helper()
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	return cp
}

// rotateConfig is a deployment on the scratch database pg whose configuration names cfgKey.
func rotateConfig(pg *dialecttest.PGDB, cfgKey string) *config.Config {
	cfg := &config.Config{}
	cfg.Crypto.Mode = "standard"
	cfg.Database.Driver = "postgres"
	cfg.Database.Host = pg.Cfg.Host
	cfg.Database.Port = pg.Cfg.Port
	cfg.Database.User = pg.Cfg.User
	cfg.Database.Password = pg.Cfg.Password
	cfg.Database.DBName = pg.Cfg.DBName
	cfg.Database.SSLMode = pg.Cfg.SSLMode
	cfg.SecretManager.EncryptionKey = cfgKey
	return cfg
}

// rotateState is what the database and the key files hold.
type rotateState struct {
	apiKey       string
	settings     map[string]string
	keyFile      string // "" when the file does not exist
	previousFile string // "" when the file does not exist
}

func readRotateState(t *testing.T, pg *dialecttest.PGDB, keyFile string) rotateState {
	t.Helper()
	db := pg.DB

	st := rotateState{settings: map[string]string{}}
	var provider model.Provider
	require.NoError(t, db.Where("name = ?", "p1").First(&provider).Error)
	st.apiKey = provider.APIKey
	var rows []model.SystemSetting
	require.NoError(t, db.Find(&rows).Error)
	for _, row := range rows {
		st.settings[row.Key] = row.Value
	}
	for _, f := range []struct {
		path   string
		target *string
	}{{keyFile, &st.keyFile}, {keyFile + ".previous", &st.previousFile}} {
		if raw, err := os.ReadFile(f.path); err == nil {
			*f.target = strings.TrimSpace(string(raw))
		}
	}
	return st
}

// opensWith decrypts a stored value with the given key, failing the test when it cannot.
func opensWith(t *testing.T, key, value string) string {
	t.Helper()
	store, err := secret.NewEncryptedDBStore(key, stdCrypto(t))
	require.NoError(t, err)
	plain, err := store.Decrypt(value)
	require.NoError(t, err)
	return plain
}

func writeKey(t *testing.T, key string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "new.key")
	require.NoError(t, os.WriteFile(path, []byte(key+"\n"), 0o600))
	return path
}

// After a rotation the new key is the only thing that opens the stored secrets: a rotation that
// leaves it nowhere but the terminal loses it with the terminal.
func TestRotate_RefusesToRunWithoutAKeyFile(t *testing.T) {
	keyA := keyOfByte(0xAA)
	pg := seedRotationDB(t, keyA)

	require.Error(t, rotate(rotateConfig(pg, keyA), rotateOptions{}, &strings.Builder{}), "no key file at all")
	require.Error(t, rotate(rotateConfig(pg, keyA), rotateOptions{keyFile: "a", keyOut: "b"}, &strings.Builder{}), "two key files")

	// A check needs no file, and writes nothing.
	var out strings.Builder
	require.NoError(t, rotate(rotateConfig(pg, keyA), rotateOptions{dryRun: true}, &out))
	assert.Contains(t, out.String(), "nothing was written")
	st := readRotateState(t, pg, "")
	assert.Equal(t, "sk-provider", opensWith(t, keyA, st.apiKey), "the provider key must still open under the active key")
	assert.NotContains(t, st.settings, secret.KeyEncryptionRotatedAt)
}

// The key lives in the configuration and the database never held it: the rotation re-encrypts
// and gives the database no copy.
func TestRotate_LeavesNoKeyInTheDatabaseWhenTheConfigurationHoldsIt(t *testing.T) {
	keyA, keyB := keyOfByte(0xAA), keyOfByte(0xBB)
	pg := seedRotationDB(t, keyA)
	keyFile := writeKey(t, keyB)

	var out strings.Builder
	require.NoError(t, rotate(rotateConfig(pg, keyA), rotateOptions{keyFile: keyFile}, &out))

	st := readRotateState(t, pg, keyFile)
	assert.NotContains(t, st.settings, secret.KeyEncryption)
	assert.NotContains(t, st.settings, secret.KeyEncryptionPrevious)
	assert.Regexp(t, `^\d{4}-\d{2}-\d{2}T`, st.settings[secret.KeyEncryptionRotatedAt], "the rotation is recorded by its time only")
	assert.Equal(t, "sk-provider", opensWith(t, keyB, st.apiKey))
	assert.Equal(t, keyA, st.previousFile, "the key retired is kept in a file for CL_PREVIOUS_ENCRYPTION_KEY")
	assert.Contains(t, out.String(), "the database holds no key")
	assert.Contains(t, out.String(), "Set CL_ENCRYPTION_KEY to the new key")
}

// The database recorded the key before — a deployment that has not moved it into its
// configuration. It still does afterwards, so the next process started finds it.
func TestRotate_RefreshesTheKeyTheDatabaseAlreadyRecords(t *testing.T) {
	keyA, keyB := keyOfByte(0xAA), keyOfByte(0xBB)
	pg := seedRotationDB(t, keyA, model.SystemSetting{Key: secret.KeyEncryption, Value: keyA})
	keyFile := writeKey(t, keyB)

	var out strings.Builder
	require.NoError(t, rotate(rotateConfig(pg, ""), rotateOptions{keyFile: keyFile}, &out))

	st := readRotateState(t, pg, keyFile)
	assert.Equal(t, keyB, st.settings[secret.KeyEncryption])
	assert.Equal(t, keyA, st.settings[secret.KeyEncryptionPrevious])
	assert.Equal(t, "sk-provider", opensWith(t, keyB, st.apiKey))
	assert.Contains(t, out.String(), "the database still records the key")
}

func TestRotate_GeneratesTheKeyIntoTheFile(t *testing.T) {
	keyA := keyOfByte(0xAA)
	pg := seedRotationDB(t, keyA)
	keyOut := filepath.Join(t.TempDir(), "generated.key")

	var out strings.Builder
	require.NoError(t, rotate(rotateConfig(pg, keyA), rotateOptions{keyOut: keyOut}, &out))

	st := readRotateState(t, pg, keyOut)
	assert.NotEmpty(t, st.keyFile, "the generated key was not written to the file")
	assert.Equal(t, "sk-provider", opensWith(t, st.keyFile, st.apiKey), "the stored secrets must open under the generated key")
	assert.Equal(t, keyA, st.previousFile)
	assert.NotContains(t, st.settings, secret.KeyEncryption)
	assert.NotContains(t, out.String(), st.keyFile, "the key itself stays out of the terminal output")

	// A key file is never replaced with another key; the same key is fine.
	require.NoError(t, writeKeyFile(keyOut, st.keyFile))
	require.Error(t, writeKeyFile(keyOut, keyA))
}

func TestRotate_DryRunWritesNothing(t *testing.T) {
	keyA := keyOfByte(0xAA)
	pg := seedRotationDB(t, keyA)
	keyOut := filepath.Join(t.TempDir(), "generated.key")

	var out strings.Builder
	require.NoError(t, rotate(rotateConfig(pg, keyA), rotateOptions{dryRun: true, keyOut: keyOut}, &out))

	_, err := os.Stat(keyOut)
	assert.True(t, os.IsNotExist(err), "a check must not write the key file")
	st := readRotateState(t, pg, keyOut)
	assert.Equal(t, "sk-provider", opensWith(t, keyA, st.apiKey))
	assert.NotContains(t, st.settings, secret.KeyEncryptionRotatedAt)
	assert.Contains(t, out.String(), "nothing was written")
}
