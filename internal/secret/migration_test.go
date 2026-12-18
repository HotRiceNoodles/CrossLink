package secret

import (
	"encoding/base64"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func migrationDB(t *testing.T) (*gorm.DB, *EncryptedDBStore) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&model.Provider{}, &model.ProviderAccount{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cp, err := crypto.NewProvider("standard")
	if err != nil {
		t.Fatalf("crypto provider: %v", err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = 0x5A
	}
	store, err := NewEncryptedDBStore(base64.StdEncoding.EncodeToString(key), cp)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	return db, store
}

func insertProvider(t *testing.T, db *gorm.DB, id int64, name, apiKey, extraConfig string, orgID *int64) {
	t.Helper()
	p := &model.Provider{ID: id, Name: name, DisplayName: name, AdapterType: "openai_compatible", BaseURL: "http://example.invalid/v1",
		APIKey: apiKey, Status: 1, OrgID: orgID, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if extraConfig != "" {
		p.ExtraConfig = datatypes.JSON(extraConfig)
	}
	if err := db.Create(p).Error; err != nil {
		t.Fatalf("create provider %s: %v", name, err)
	}
}

func insertAccount(t *testing.T, db *gorm.DB, id, providerID int64, name, apiKey string) {
	t.Helper()
	now := time.Now()
	a := &model.ProviderAccount{ID: id, ProviderID: providerID, Name: name, APIKey: apiKey, QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`), CreatedAt: now, UpdatedAt: now}
	if err := db.Create(a).Error; err != nil {
		t.Fatalf("create account %s: %v", name, err)
	}
}

// Every value the startup pass has to leave alone — encrypted under either format, or a reference
// to a key kept elsewhere — is one the cheap pre-count must not report as pending. A v2 value or
// an external reference that counted as plaintext would put the full table scan back on every
// watcher tick. (The extra_config half is still an approximation: a URL in any field counts as
// pending, and the row pass then finds nothing to do.)
func TestProvidersWithPlaintextSecretsLeavesReferencesOut(t *testing.T) {
	db, store := migrationDB(t)
	enc := func(plain string) string {
		v, err := store.Encrypt(plain)
		if err != nil {
			t.Fatalf("encrypt: %v", err)
		}
		return v
	}
	insertProvider(t, db, 1, "enc2", enc("sk-1"), `{"secret_access_key":"`+enc("aws")+`"}`, nil)
	insertProvider(t, db, 2, "env", "env://PROVIDER_KEY", "", nil)
	insertProvider(t, db, 3, "vault", "vault://secret/crosslink/openai#api_key", "", nil)
	insertProvider(t, db, 4, "plain-key", "sk-plaintext", "", nil)
	insertProvider(t, db, 5, "plain-extra", enc("sk-5"), `{"api_key":"plaintext-in-extra"}`, nil)

	var ids []int64
	if err := providersWithPlaintextSecrets(db).Pluck("id", &ids).Error; err != nil {
		t.Fatalf("select: %v", err)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if len(ids) != 2 || ids[0] != 4 || ids[1] != 5 {
		t.Errorf("providers with plaintext secrets = %v, want [4 5]", ids)
	}

	result, err := MigratePlaintextSecrets(db, store)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if result.Migrated != 2 || len(result.Failed) != 0 {
		t.Errorf("migrated %d, failed %v; want 2, none", result.Migrated, result.Failed)
	}
	var providers []model.Provider
	if err := db.Order("id").Find(&providers).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if plain, err := store.Decrypt(providers[3].APIKey); err != nil || plain != "sk-plaintext" {
		t.Errorf("plaintext key was not encrypted: %q, %v", plain, err)
	}
	var extra map[string]any
	if err := json.Unmarshal(providers[4].ExtraConfig, &extra); err != nil {
		t.Fatalf("extra_config: %v", err)
	}
	if plain, err := store.Decrypt(extra["api_key"].(string)); err != nil || plain != "plaintext-in-extra" {
		t.Errorf("plaintext extra_config api_key was not encrypted: %q, %v", plain, err)
	}
	for i, want := range []string{providers[0].APIKey, "env://PROVIDER_KEY", "vault://secret/crosslink/openai#api_key"} {
		if providers[i].APIKey != want {
			t.Errorf("provider %d key changed: %q", i+1, providers[i].APIKey)
		}
	}
}

func TestMigratePlaintextAccountSecrets(t *testing.T) {
	db, store := migrationDB(t)
	org7, org9 := int64(7), int64(9)
	insertProvider(t, db, 1, "p7", "x", "", &org7)
	insertProvider(t, db, 2, "p9", "x", "", &org9)
	insertProvider(t, db, 3, "platform", "x", "", nil)
	encrypted, err := store.Encrypt("pool-token")
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	insertAccount(t, db, 1, 1, "plain7", "sk-plain-7")
	insertAccount(t, db, 2, 1, "enc", encrypted)
	insertAccount(t, db, 3, 2, "ref", "vault://secret/pool#key")
	insertAccount(t, db, 4, 2, "plain9", "sk-plain-9")
	insertAccount(t, db, 5, 3, "plain0", "sk-plain-0")

	keyOf := func(id int64) string {
		var a model.ProviderAccount
		if err := db.First(&a, id).Error; err != nil {
			t.Fatalf("load account %d: %v", id, err)
		}
		return a.APIKey
	}
	plainOf := func(id int64) string {
		plain, err := store.Decrypt(keyOf(id))
		if err != nil {
			t.Fatalf("decrypt account %d: %v", id, err)
		}
		return plain
	}

	// An organisation's pass keeps to that organisation's accounts.
	result, err := MigratePlaintextAccountSecrets(db, store, 7)
	if err != nil {
		t.Fatalf("org pass: %v", err)
	}
	if result.Migrated != 1 || len(result.Failed) != 0 {
		t.Errorf("org pass migrated %d, failed %v; want 1, none", result.Migrated, result.Failed)
	}
	if plain := plainOf(1); plain != "sk-plain-7" {
		t.Errorf("account 1 decrypts to %q", plain)
	}
	if keyOf(4) != "sk-plain-9" || keyOf(5) != "sk-plain-0" {
		t.Errorf("another organisation's accounts were touched: %q, %q", keyOf(4), keyOf(5))
	}

	// The platform pass covers the rest; a second run finds nothing left.
	for i, want := range []int{2, 0} {
		result, err := MigratePlaintextAccountSecrets(db, store, 0)
		if err != nil {
			t.Fatalf("platform pass %d: %v", i+1, err)
		}
		if result.Migrated != want || len(result.Failed) != 0 {
			t.Errorf("platform pass %d migrated %d, failed %v; want %d, none", i+1, result.Migrated, result.Failed, want)
		}
	}
	if plainOf(4) != "sk-plain-9" || plainOf(5) != "sk-plain-0" {
		t.Errorf("platform accounts do not decrypt to their keys: %q, %q", plainOf(4), plainOf(5))
	}
	if keyOf(2) != encrypted || keyOf(3) != "vault://secret/pool#key" {
		t.Errorf("an encrypted value or a reference was rewritten: %q, %q", keyOf(2), keyOf(3))
	}

	// Nothing to encrypt with, or no table to read: nothing happens, nothing is reported.
	if result, err := MigratePlaintextAccountSecrets(db, nil, 0); err != nil || result.Migrated != 0 {
		t.Errorf("without a store: %+v, %v", result, err)
	}
	if err := db.Migrator().DropTable(&model.ProviderAccount{}); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if result, err := MigratePlaintextAccountSecrets(db, store, 0); err != nil || result.Migrated != 0 {
		t.Errorf("without the table: %+v, %v", result, err)
	}
}
