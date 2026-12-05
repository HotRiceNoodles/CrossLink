package secret_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/secret"
	sqlite "github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func keyOf(b byte) string {
	return base64.StdEncoding.EncodeToString(bytesOf(32, b))
}

func bytesOf(n int, b byte) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

func storeOf(t *testing.T, b byte) *secret.EncryptedDBStore {
	t.Helper()
	cp, err := crypto.NewProvider("standard")
	if err != nil {
		t.Fatalf("crypto provider: %v", err)
	}
	store, err := secret.NewEncryptedDBStore(keyOf(b), cp)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	return store
}

// rotationDB is a database holding one of every kind of encrypted value, all under key A, next to
// values that are plaintext or references and must not be touched.
func rotationDB(t *testing.T) (*gorm.DB, *secret.EncryptedDBStore) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&model.Provider{}, &model.ProviderAccount{}, &model.SystemSetting{}, &guardrail.ReviewService{}, &model.SSOProvider{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// mcp.MCPServer declares defaults sqlite cannot parse (now()); the rotation reads two columns.
	if err := db.Exec(`CREATE TABLE mcp_servers (id integer primary key, auth_config json)`).Error; err != nil {
		t.Fatalf("mcp_servers: %v", err)
	}
	a := storeOf(t, 0xAA)
	enc := func(plain string) string {
		v, err := a.Encrypt(plain)
		if err != nil {
			t.Fatalf("encrypt: %v", err)
		}
		return v
	}
	now := time.Now()
	rows := []any{
		&model.Provider{ID: 1, Name: "encrypted", DisplayName: "encrypted", AdapterType: "openai_compatible", BaseURL: "http://example.invalid/v1", APIKey: enc("sk-provider-1"),
			ExtraConfig: datatypes.JSON(`{"region":"us-1","secret_access_key":"` + enc("aws-secret") + `","nested":{"password":"` + enc("nested-pw") + `","limit":9007199254740993},"token":"plaintext-token"}`), Status: 1, CreatedAt: now, UpdatedAt: now},
		&model.Provider{ID: 2, Name: "plain", DisplayName: "plain", AdapterType: "openai_compatible", BaseURL: "http://example.invalid/v1", APIKey: "sk-plaintext",
			ExtraConfig: datatypes.JSON(`{"api_key":"env://PROVIDER_KEY","secret_access_key":"enc-not-a-reference"}`), Status: 1, CreatedAt: now, UpdatedAt: now},
		&guardrail.ReviewService{ID: 1, Name: "review", Kind: "openai", Endpoint: "http://example.invalid", Credential: enc("review-token")},
		&guardrail.ReviewService{ID: 2, Name: "review-plain", Kind: "openai", Endpoint: "http://example.invalid", Credential: "plain-token"},
		&model.SSOProvider{ID: 1, Name: "sso", Type: "oidc", Issuer: "http://example.invalid", ClientID: "cid", ClientSecret: enc("sso-secret")},
		&model.SystemSetting{Key: "smtp_password", Value: enc("smtp-pw")},
		&model.SystemSetting{Key: secret.KeyEncryption, Value: keyOf(0xAA)},
		// the keys of a provider's plan pool: encrypted, a reference, and plaintext as a deployment
		// without a key leaves them
		&model.ProviderAccount{ID: 1, ProviderID: 1, Name: "main", APIKey: enc("pool-token"), QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`), CreatedAt: now, UpdatedAt: now},
		&model.ProviderAccount{ID: 2, ProviderID: 1, Name: "ref", APIKey: "env://POOL_KEY", QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`), CreatedAt: now, UpdatedAt: now},
		&model.ProviderAccount{ID: 3, ProviderID: 2, Name: "plain", APIKey: "sk-pool-plaintext", QuotaConfig: datatypes.JSON(`{}`), ExtraHeaders: datatypes.JSON(`{}`), CreatedAt: now, UpdatedAt: now},
	}
	for _, r := range rows {
		if err := db.Create(r).Error; err != nil {
			t.Fatalf("seed %T: %v", r, err)
		}
	}
	for id, auth := range map[int64]string{
		1: `{"type":"bearer","token":"` + enc("mcp-token") + `","headers":{"X-Api-Key":["` + enc("h1") + `","` + enc("h2") + `"]}}`,
		2: `{}`,
	} {
		if err := db.Exec(`INSERT INTO mcp_servers (id, auth_config) VALUES (?, ?)`, id, auth).Error; err != nil {
			t.Fatalf("seed mcp server %d: %v", id, err)
		}
	}
	return db, a
}

func readRows(t *testing.T, db *gorm.DB, table string, ids []int64) map[int64]map[string]any {
	t.Helper()
	out := map[int64]map[string]any{}
	for _, id := range ids {
		var row map[string]any
		if err := db.Table(table).Where("id = ?", id).Take(&row).Error; err != nil {
			t.Fatalf("read %s %d: %v", table, id, err)
		}
		out[id] = row
	}
	return out
}

func open(t *testing.T, store *secret.EncryptedDBStore, v any) string {
	t.Helper()
	plain, err := store.Decrypt(rawOf(v))
	if err != nil {
		t.Fatalf("decrypt %q: %v", rawOf(v)[:12], err)
	}
	return plain
}

func setting(t *testing.T, db *gorm.DB, key string) string {
	t.Helper()
	var row model.SystemSetting
	if err := db.Where("system_settings.key = ?", key).First(&row).Error; err != nil {
		return ""
	}
	return row.Value
}

// The fixture records the key in the database, as a deployment that has not moved it into its
// configuration does: the rotation refreshes that record so the next process started finds it.
func TestRotateRefreshesTheKeyRowsADatabaseAlreadyHolds(t *testing.T) {
	db, a := rotationDB(t)
	b := storeOf(t, 0xBB)

	report, err := secret.Rotate(context.Background(), db, nil, a, b, keyOf(0xBB))
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if !report.KeyRecordedInDB {
		t.Errorf("KeyRecordedInDB = false; the database held the key before the rotation")
	}
	if report.Providers != 1 || report.ProviderFields != 3 || report.ProviderAccounts != 1 || report.ReviewServices != 1 || report.MCPServers != 1 || report.SSOProviders != 1 || !report.SMTPPassword {
		t.Fatalf("unexpected report: %+v", report)
	}

	// every encrypted value now opens under the new key, with the plaintext it had
	providers := readRows(t, db, "providers", []int64{1, 2})
	if got := open(t, b, providers[1]["api_key"]); got != "sk-provider-1" {
		t.Fatalf("provider api_key = %q", got)
	}
	var extra map[string]any
	if err := jsonUnmarshal(providers[1]["extra_config"], &extra); err != nil {
		t.Fatalf("extra_config is not JSON: %v", err)
	}
	if got := open(t, b, extra["secret_access_key"]); got != "aws-secret" {
		t.Errorf("extra_config.secret_access_key = %q", got)
	}
	nested := extra["nested"].(map[string]any)
	if got := open(t, b, nested["password"]); got != "nested-pw" {
		t.Errorf("extra_config.nested.password = %q", got)
	}
	if !strings.Contains(rawOf(providers[1]["extra_config"]), `"limit":9007199254740993`) {
		t.Errorf("a large integer in extra_config was not kept as written: %s", rawOf(providers[1]["extra_config"]))
	}
	if extra["region"] != "us-1" || extra["token"] != "plaintext-token" {
		t.Errorf("plain members of extra_config changed: %v", extra)
	}
	reviews := readRows(t, db, "review_services", []int64{1, 2})
	if got := open(t, b, reviews[1]["credential"]); got != "review-token" {
		t.Errorf("review credential = %q", got)
	}
	servers := readRows(t, db, "mcp_servers", []int64{1})
	var auth map[string]any
	if err := jsonUnmarshal(servers[1]["auth_config"], &auth); err != nil {
		t.Fatalf("auth_config is not JSON: %v", err)
	}
	if got := open(t, b, auth["token"]); got != "mcp-token" {
		t.Errorf("mcp token = %q", got)
	}
	headers := auth["headers"].(map[string]any)["X-Api-Key"].([]any)
	if got := open(t, b, headers[0]); got != "h1" {
		t.Errorf("mcp header[0] = %q", got)
	}
	if got := open(t, b, headers[1]); got != "h2" {
		t.Errorf("mcp header[1] = %q", got)
	}
	sso := readRows(t, db, "sso_providers", []int64{1})
	if got := open(t, b, sso[1]["client_secret"]); got != "sso-secret" {
		t.Errorf("sso client_secret = %q", got)
	}
	accounts := readRows(t, db, "provider_accounts", []int64{1, 2, 3})
	if got := open(t, b, accounts[1]["api_key"]); got != "pool-token" {
		t.Errorf("plan pool account api_key = %q", got)
	}
	if accounts[2]["api_key"] != "env://POOL_KEY" {
		t.Errorf("referenced plan pool account api_key changed: %v", accounts[2]["api_key"])
	}
	if accounts[3]["api_key"] != "sk-pool-plaintext" {
		t.Errorf("plaintext plan pool account api_key changed: %v", accounts[3]["api_key"])
	}
	if got := open(t, b, setting(t, db, "smtp_password")); got != "smtp-pw" {
		t.Errorf("smtp_password = %q", got)
	}

	// plaintext and references are untouched
	if providers[2]["api_key"] != "sk-plaintext" {
		t.Errorf("plaintext api_key changed: %v", providers[2]["api_key"])
	}
	if reviews[2]["credential"] != "plain-token" {
		t.Errorf("plaintext review credential changed: %v", reviews[2]["credential"])
	}

	// the keys the next process started will use
	if got := setting(t, db, secret.KeyEncryption); got != keyOf(0xBB) {
		t.Errorf("encryption_key row = %q", got)
	}
	if got := setting(t, db, secret.KeyEncryptionPrevious); got != keyOf(0xAA) {
		t.Errorf("encryption_key_previous row = %q", got)
	}
	if a.Key() != keyOf(0xAA) {
		t.Errorf("Key() = %q", a.Key())
	}
	if got := setting(t, db, secret.KeyEncryptionRotatedAt); got == "" {
		t.Error("the rotation left no record of when it happened")
	} else if _, err := time.Parse(time.RFC3339, got); err != nil {
		t.Errorf("encryption_key_rotated_at = %q: %v", got, err)
	}

	// nothing left that the new key alone cannot open
	bad, err := secret.CountUndecryptable(db, b)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if len(bad) != 0 {
		t.Errorf("still undecryptable under the new key: %v", bad)
	}
}

// A deployment that keeps its key in its configuration has no key row. A rotation must not give
// it one: the database would then hold, next to the ciphertexts, the key that opens them.
func TestRotateLeavesTheDatabaseFreeOfAKeyItNeverHeld(t *testing.T) {
	db, a := rotationDB(t)
	if err := db.Where("system_settings.key = ?", secret.KeyEncryption).Delete(&model.SystemSetting{}).Error; err != nil {
		t.Fatalf("remove the key row: %v", err)
	}
	b := storeOf(t, 0xBB)

	report, err := secret.Rotate(context.Background(), db, nil, a, b, keyOf(0xBB))
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if report.KeyRecordedInDB {
		t.Errorf("KeyRecordedInDB = true; the database held no key")
	}
	if got := setting(t, db, secret.KeyEncryption); got != "" {
		t.Errorf("the rotation put the key into the database: %q", got)
	}
	if got := setting(t, db, secret.KeyEncryptionPrevious); got != "" {
		t.Errorf("the rotation put the retired key into the database: %q", got)
	}
	if got := setting(t, db, secret.KeyEncryptionRotatedAt); got == "" {
		t.Error("the rotation left no record of when it happened")
	}
	providers := readRows(t, db, "providers", []int64{1})
	if got := open(t, b, providers[1]["api_key"]); got != "sk-provider-1" {
		t.Errorf("provider api_key = %q", got)
	}
}

func TestActiveStoreFallsBackToThePreviousKey(t *testing.T) {
	db, a := rotationDB(t)
	b := storeOf(t, 0xBB)
	if _, err := secret.Rotate(context.Background(), db, nil, a, b, keyOf(0xBB)); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	// an instance that had not reloaded yet writes one more value under the old key
	if err := db.Create(&model.SystemSetting{Key: "late", Value: mustEncrypt(t, a, "written-during-rotation")}).Error; err != nil {
		t.Fatalf("seed late value: %v", err)
	}

	cp, _ := crypto.NewProvider("standard")
	store, active, err := secret.InitActiveEncryptionWithPrevious(db, "wrong-key-in-config", "", cp)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	if active != keyOf(0xBB) {
		t.Fatalf("active key = %q", active)
	}
	if got, err := store.Decrypt(mustEncrypt(t, b, "new")); err != nil || got != "new" {
		t.Errorf("value under the new key: %q %v", got, err)
	}
	if got := open(t, store, setting(t, db, "late")); got != "written-during-rotation" {
		t.Errorf("value left under the previous key: %q", got)
	}

	// the configured previous key serves when the DB names none
	if err := db.Where("system_settings.key = ?", secret.KeyEncryptionPrevious).Delete(&model.SystemSetting{}).Error; err != nil {
		t.Fatalf("delete previous row: %v", err)
	}
	withCfg, _, err := secret.InitActiveEncryptionWithPrevious(db, "", keyOf(0xAA), cp)
	if err != nil {
		t.Fatalf("init with configured previous key: %v", err)
	}
	if got := open(t, withCfg, setting(t, db, "late")); got != "written-during-rotation" {
		t.Errorf("value under the configured previous key: %q", got)
	}
	without, _, err := secret.InitActiveEncryption(db, "", cp)
	if err != nil {
		t.Fatalf("init without previous key: %v", err)
	}
	if _, err := without.Decrypt(setting(t, db, "late")); err == nil {
		t.Error("a value under the retired key opened without the fallback")
	}
}

func TestRotateChangesNothingWhenAValueCannotBeOpened(t *testing.T) {
	db, a := rotationDB(t)
	stranger := storeOf(t, 0xCC)
	// a row written under a key nobody holds any more — the case the abort exists for
	if err := db.Model(&model.Provider{}).Where("id = ?", 2).Update("api_key", mustEncrypt(t, stranger, "lost")).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}

	report, err := secret.Rotate(context.Background(), db, nil, a, storeOf(t, 0xBB), keyOf(0xBB))
	var undecryptable *secret.UndecryptableError
	if !errors.As(err, &undecryptable) {
		t.Fatalf("expected an UndecryptableError, got %v (report %+v)", err, report)
	}
	if undecryptable.Where != "providers:2.api_key" {
		t.Errorf("Where = %q", undecryptable.Where)
	}

	providers := readRows(t, db, "providers", []int64{1})
	if got := open(t, a, providers[1]["api_key"]); got != "sk-provider-1" {
		t.Errorf("a row was re-encrypted although the rotation aborted: %q", got)
	}
	if got := setting(t, db, secret.KeyEncryption); got != keyOf(0xAA) {
		t.Errorf("encryption_key row = %q", got)
	}
	if got := setting(t, db, secret.KeyEncryptionPrevious); got != "" {
		t.Errorf("encryption_key_previous row = %q", got)
	}
	if got := setting(t, db, secret.KeyEncryptionRotatedAt); got != "" {
		t.Errorf("an aborted rotation recorded itself: %q", got)
	}
	bad, err := secret.CountUndecryptable(db, a)
	if err != nil || len(bad) != 1 || bad["providers.api_key"] != 1 {
		t.Errorf("CountUndecryptable = %v, %v", bad, err)
	}
	// the row is named: that is what an operator needs in order to enter the secret again
	rows, err := secret.UndecryptableRows(db, a)
	if want := map[string][]string{"providers.api_key": {"2"}}; err != nil || !reflect.DeepEqual(rows, want) {
		t.Errorf("UndecryptableRows = %v, %v; want %v", rows, err, want)
	}
}

// The keys of a provider's plan pool are stored under the master key too. One the active key cannot
// open stops the rotation like any other value and is named by row.
func TestRotateStopsOnAPoolAccountKeyItCannotOpen(t *testing.T) {
	db, a := rotationDB(t)
	stranger := storeOf(t, 0xCC)
	if err := db.Exec(`UPDATE provider_accounts SET api_key = ? WHERE id = 1`, mustEncrypt(t, stranger, "lost")).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}

	report, err := secret.Rotate(context.Background(), db, nil, a, storeOf(t, 0xBB), keyOf(0xBB))
	var undecryptable *secret.UndecryptableError
	if !errors.As(err, &undecryptable) {
		t.Fatalf("expected an UndecryptableError, got %v (report %+v)", err, report)
	}
	if undecryptable.Where != "provider_accounts:1.api_key" {
		t.Errorf("Where = %q", undecryptable.Where)
	}
	rows, err := secret.UndecryptableRows(db, a)
	if want := map[string][]string{"provider_accounts.api_key": {"1"}}; err != nil || !reflect.DeepEqual(rows, want) {
		t.Errorf("UndecryptableRows = %v, %v; want %v", rows, err, want)
	}
	providers := readRows(t, db, "providers", []int64{1})
	if got := open(t, a, providers[1]["api_key"]); got != "sk-provider-1" {
		t.Errorf("a row was re-encrypted although the rotation aborted: %q", got)
	}
}

func TestReencryptRedisRewritesHashesInPlaceAndLeavesTheRest(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()
	a, b := storeOf(t, 0xAA), storeOf(t, 0xBB)
	ctx := context.Background()
	video := "cl:video:task:1"
	for _, key := range []string{video, "batchbilling:7"} {
		if err := rdb.HSet(ctx, key, map[string]interface{}{"api_key_enc": mustEncrypt(t, a, "sk-"+key), "model": "m"}).Err(); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
		if err := rdb.Expire(ctx, key, time.Hour).Err(); err != nil {
			t.Fatalf("ttl %s: %v", key, err)
		}
	}
	for _, key := range []string{"batchowner:3", "cl:video:task:stranger"} {
		if err := rdb.HSet(ctx, key, "api_key_enc", mustEncrypt(t, storeOf(t, 0xCC), "not-ours")).Err(); err != nil {
			t.Fatalf("seed %s: %v", key, err)
		}
	}
	if err := rdb.Set(ctx, "cl:video:task:not-a-hash", "x", 0).Err(); err != nil {
		t.Fatalf("seed string: %v", err)
	}

	rewritten, skipped, err := secret.ReencryptRedis(ctx, rdb, a, b)
	if err != nil {
		t.Fatalf("reencrypt: %v", err)
	}
	if rewritten != 2 || len(skipped) != 2 {
		t.Fatalf("rewritten %d, skipped %v", rewritten, skipped)
	}
	fields, err := rdb.HGetAll(ctx, video).Result()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := open(t, b, fields["api_key_enc"]); got != "sk-"+video {
		t.Errorf("video task key = %q", got)
	}
	if fields["model"] != "m" {
		t.Errorf("a plain field changed: %v", fields)
	}
	if ttl := rdb.TTL(ctx, video).Val(); ttl <= 0 || ttl > time.Hour {
		t.Errorf("TTL of a rewritten hash = %v", ttl)
	}
	// a hash that cannot be read is reported, and left exactly as it was
	left, err := rdb.HGet(ctx, "cl:video:task:stranger", "api_key_enc").Result()
	if err != nil {
		t.Fatalf("read stranger: %v", err)
	}
	if _, err := a.Decrypt(left); err == nil {
		t.Error("the hash under the unknown key was rewritten")
	}
}

// jsonUnmarshal reads a JSON column as sqlite hands it back (text or bytes).
func jsonUnmarshal(v any, out any) error {
	return json.Unmarshal([]byte(rawOf(v)), out)
}

func rawOf(v any) string {
	switch x := v.(type) {
	case []byte:
		return string(x)
	case string:
		return x
	}
	return ""
}

func mustEncrypt(t *testing.T, store *secret.EncryptedDBStore, plain string) string {
	t.Helper()
	v, err := store.Encrypt(plain)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	return v
}
