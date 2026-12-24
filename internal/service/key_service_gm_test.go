package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	sqlite "github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tjfoc/gmsm/sm3"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// API keys across the GM boundary, over the real repositories and the real
// Redis cache, with only the crypto provider switched — the checks
// docs/gm-deployment-guide.md §4.2/§4.3/§5.3 ask an operator to make by hand
// after a mode switch.

// keyStack is one deployment's key service. The same DB handed to two stacks
// is one deployment before and after a mode switch.
type keyStack struct {
	svc *KeyService
	db  *gorm.DB
	rdb *redis.Client
}

func newKeyStack(t *testing.T, mode string, db *gorm.DB) *keyStack {
	t.Helper()
	if db == nil {
		var err error
		db, err = gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		require.NoError(t, err)
		require.NoError(t, db.AutoMigrate(&model.APIKey{}, &model.APIKeyHash{}, &model.Provider{}, &model.ProviderModel{}))
	}
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	cp, err := crypto.NewProvider(mode)
	require.NoError(t, err)
	return &keyStack{
		svc: NewKeyService(repository.NewAPIKeyRepo(db), repository.NewAPIKeyHashRepo(db), db, cp, rdb),
		db:  db,
		rdb: rdb,
	}
}

// sm3Hex and sha256Hex are computed here without going through the crypto
// provider, so the assertions do not just compare the provider with itself.
func sm3Hex(data string) string {
	h := sm3.New()
	h.Write([]byte(data))
	return hex.EncodeToString(h.Sum(nil))
}

func sha256Hex(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func TestKeyServiceGM_KeyIsStoredAndServedUnderSM3(t *testing.T) {
	t.Parallel()
	gm := newKeyStack(t, "gm", nil)
	ctx := context.Background()

	created, err := gm.svc.Create(ctx, &CreateKeyInput{Name: "gm-era", OrgID: 1})
	require.NoError(t, err)
	raw := created.APIKey

	// What §5.3 of the guide tells the operator to look at in the database.
	var hashRow model.APIKeyHash
	require.NoError(t, gm.db.Where("api_key_id = ?", created.ID).First(&hashRow).Error)
	assert.Equal(t, "sm3", hashRow.HashAlgo)
	assert.Equal(t, sm3Hex(raw), hashRow.KeyHash, "the stored hash is SM3 of the raw key")

	got, err := gm.svc.Validate(ctx, raw)
	require.NoError(t, err)
	assert.Equal(t, created.ID, got.ID)

	// The auth cache is keyed by the SM3 hash too.
	cached, err := gm.rdb.Get(ctx, authCachePrefix+sm3Hex(raw)).Result()
	require.NoError(t, err, "a validated key is cached under its SM3 hash")
	var fromCache model.APIKey
	require.NoError(t, json.Unmarshal([]byte(cached), &fromCache))
	assert.Equal(t, created.ID, fromCache.ID)

	_, err = gm.svc.Validate(ctx, raw+"x")
	assert.ErrorIs(t, err, repository.ErrKeyNotFound)
}

// Keys are hashed with the algorithm of the mode that issued them, and the
// hashes are never rewritten. A lookup that misses under the active hash
// falls back to the other mode's, so keys keep authenticating after a switch
// in either direction (§4.2, §4.3) — a rollback does not take the keys that
// were issued under GM with it.
func TestKeyServiceGM_ModeSwitchesKeepKeysWorkingBothWays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	before := newKeyStack(t, "standard", nil)
	standardEra, err := before.svc.Create(ctx, &CreateKeyInput{Name: "before-the-switch", OrgID: 1})
	require.NoError(t, err)

	// Switch to GM: same database, GM provider.
	gm := newKeyStack(t, "gm", before.db)
	gmEra, err := gm.svc.Create(ctx, &CreateKeyInput{Name: "under-gm", OrgID: 1})
	require.NoError(t, err)

	got, err := gm.svc.Validate(ctx, standardEra.APIKey)
	require.NoError(t, err, "a key issued under standard mode keeps authenticating in GM mode")
	assert.Equal(t, standardEra.ID, got.ID)
	// It is then cached under the hash GM computes for it, like any other key.
	_, err = gm.rdb.Get(ctx, authCachePrefix+sm3Hex(standardEra.APIKey)).Result()
	require.NoError(t, err)

	got, err = gm.svc.Validate(ctx, gmEra.APIKey)
	require.NoError(t, err)
	assert.Equal(t, gmEra.ID, got.ID)

	// Roll back to standard: same database again.
	rolledBack := newKeyStack(t, "standard", before.db)
	got, err = rolledBack.svc.Validate(ctx, standardEra.APIKey)
	require.NoError(t, err, "a standard-era key is unaffected by the round trip")
	assert.Equal(t, standardEra.ID, got.ID)

	got, err = rolledBack.svc.Validate(ctx, gmEra.APIKey)
	require.NoError(t, err, "a key issued under GM keeps authenticating after the rollback")
	assert.Equal(t, gmEra.ID, got.ID)
	_, err = rolledBack.rdb.Get(ctx, authCachePrefix+sha256Hex(gmEra.APIKey)).Result()
	require.NoError(t, err, "found through the fallback, then cached under the active hash")

	// The stored hashes were not rewritten along the way: each row still
	// carries the algorithm of the mode that issued it.
	var gmRow, standardRow model.APIKeyHash
	require.NoError(t, rolledBack.db.Where("api_key_id = ?", gmEra.ID).First(&gmRow).Error)
	require.NoError(t, rolledBack.db.Where("api_key_id = ?", standardEra.ID).First(&standardRow).Error)
	assert.Equal(t, "sm3", gmRow.HashAlgo)
	assert.Equal(t, "sha256", standardRow.HashAlgo)

	// The fallback widens where a key is looked for, not what passes: a
	// wrong string is still refused.
	_, err = rolledBack.svc.Validate(ctx, gmEra.APIKey+"x")
	assert.ErrorIs(t, err, repository.ErrKeyNotFound)
}

// The migration wizard's duplicate check reads the same two hashes. After a
// mode switch, importing a string that is already registered under the other
// mode's hash is a re-run of the wizard, not a second key.
func TestKeyServiceGM_ImportAfterAModeSwitchSeesTheKeyRegisteredUnderTheOtherHash(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const raw = "sk-vendor-key-registered-under-gm-001"

	gm := newKeyStack(t, "gm", nil)
	first := gm.svc.Import(ctx, &ImportKeysInput{Items: []ImportKeyItem{{Key: raw, Name: "vendor", Vendor: "openai"}}})
	require.Equal(t, ImportStatusCreated, first[0].Status, first[0].Reason)

	rolledBack := newKeyStack(t, "standard", gm.db)
	again := rolledBack.svc.Import(ctx, &ImportKeysInput{Items: []ImportKeyItem{{Key: raw, Name: "vendor", Vendor: "openai"}}})
	require.Equal(t, ImportStatusDuplicate, again[0].Status, "the same string is the same key whichever hash it is filed under")
	assert.Equal(t, first[0].KeyID, again[0].ExistingKeyID)

	var count int64
	require.NoError(t, rolledBack.db.Model(&model.APIKey{}).Count(&count).Error)
	assert.Equal(t, int64(1), count, "no second key for the same credential")
}
