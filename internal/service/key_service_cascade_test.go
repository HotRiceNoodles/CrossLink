package service

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/glebarez/sqlite"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newCascadeKeySvcEnv(t *testing.T) (*KeyService, *gorm.DB, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { rdb.Close() })

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.APIKey{}, &model.APIKeyHash{}))
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	svc := NewKeyService(repository.NewAPIKeyRepo(db), repository.NewAPIKeyHashRepo(db), db, cp, rdb)
	return svc, db, mr
}

func TestKeyService_DisableByCreator_InvalidatesPrimaryAndGraceHashes(t *testing.T) {
	t.Parallel()
	svc, _, _ := newCascadeKeySvcEnv(t)
	ctx := context.Background()

	// Create two keys for user 10 in org 1 and one key for user 20 in org 1.
	k1, err := svc.Create(ctx, &CreateKeyInput{Name: "u10-k1", CreatedByID: 10, OrgID: 1})
	require.NoError(t, err)
	rot, err := svc.Rotate(ctx, k1.ID, time.Hour)
	require.NoError(t, err)

	k2, err := svc.Create(ctx, &CreateKeyInput{Name: "u10-k2", CreatedByID: 10, OrgID: 1})
	require.NoError(t, err)
	other, err := svc.Create(ctx, &CreateKeyInput{Name: "u20-k1", CreatedByID: 20, OrgID: 1})
	require.NoError(t, err)

	// Warm Redis auth cache for old grace key, new rotated key, k2, and other user's key.
	_, err = svc.Validate(ctx, k1.APIKey)
	require.NoError(t, err)
	_, err = svc.Validate(ctx, rot.NewKey)
	require.NoError(t, err)
	_, err = svc.Validate(ctx, k2.APIKey)
	require.NoError(t, err)
	_, err = svc.Validate(ctx, other.APIKey)
	require.NoError(t, err)

	disabled, err := svc.DisableByCreator(ctx, 1, 10)
	require.NoError(t, err)
	require.Len(t, disabled, 2)

	// Both primary and grace-period rotated keys must fail immediately (cache evicted).
	_, err = svc.Validate(ctx, k1.APIKey)
	assert.Error(t, err)
	_, err = svc.Validate(ctx, rot.NewKey)
	assert.Error(t, err)
	_, err = svc.Validate(ctx, k2.APIKey)
	assert.Error(t, err)

	// Another user's key stays valid.
	validOther, err := svc.Validate(ctx, other.APIKey)
	require.NoError(t, err)
	assert.Equal(t, other.ID, validOther.ID)
}

func TestKeyService_TransferKeys_UpdatesOwnerTeamAndEvictsCache(t *testing.T) {
	t.Parallel()
	svc, _, _ := newCascadeKeySvcEnv(t)
	ctx := context.Background()

	k1, err := svc.Create(ctx, &CreateKeyInput{Name: "transfer-me", CreatedByID: 10, TeamID: 100, OrgID: 1})
	require.NoError(t, err)
	cached, err := svc.Validate(ctx, k1.APIKey)
	require.NoError(t, err)
	require.NotNil(t, cached.TeamID)
	assert.Equal(t, int64(100), *cached.TeamID)

	newTeam := int64(200)
	transferred, err := svc.TransferKeys(ctx, 1, []int64{k1.ID}, 30, "bob", &newTeam)
	require.NoError(t, err)
	require.Len(t, transferred, 1)
	assert.Equal(t, int64(30), *transferred[0].CreatedByID)
	assert.Equal(t, "bob", transferred[0].CreatedBy)
	assert.Equal(t, int64(200), *transferred[0].TeamID)

	// Validate must reflect updated owner & team immediately (not stale Redis cache).
	reloaded, err := svc.Validate(ctx, k1.APIKey)
	require.NoError(t, err)
	require.NotNil(t, reloaded.CreatedByID)
	assert.Equal(t, int64(30), *reloaded.CreatedByID)
	require.NotNil(t, reloaded.TeamID)
	assert.Equal(t, int64(200), *reloaded.TeamID)
}
