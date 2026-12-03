package repository

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/secret"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newAccountRepo(t *testing.T) (*ProviderAccountRepo, *gorm.DB, *model.Provider) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Provider{}, &model.ProviderAccount{}))
	p := &model.Provider{Name: "pool", DisplayName: "pool", AdapterType: "openai_compatible", BaseURL: "https://upstream/v1", Status: 1}
	require.NoError(t, db.Create(p).Error)
	return NewProviderAccountRepo(db), db, p
}

func TestProviderAccountRepo_Lifecycle(t *testing.T) {
	t.Parallel()
	repo, db, p := newAccountRepo(t)
	ctx := context.Background()
	load := func(id int64) model.ProviderAccount {
		t.Helper()
		var row model.ProviderAccount
		require.NoError(t, db.First(&row, id).Error)
		return row
	}

	a := &model.ProviderAccount{ProviderID: p.ID, Name: "alice", APIKey: "enc://k1", KeyFingerprint: secret.FingerprintKey("k1"), Weight: 100, Status: model.ProviderAccountActive}
	b := &model.ProviderAccount{ProviderID: p.ID, Name: "bob", APIKey: "enc://k2", KeyFingerprint: secret.FingerprintKey("k2")}
	require.NoError(t, repo.Create(ctx, a))
	require.NoError(t, repo.Create(ctx, b))

	// Column defaults apply on create; the JSON columns never end up NULL.
	row := load(b.ID)
	assert.Equal(t, model.ProviderAccountActive, row.Status)
	assert.Equal(t, 100, row.Weight)
	assert.Equal(t, 1, row.Priority)
	assert.Equal(t, `{}`, string(row.QuotaConfig))
	assert.Equal(t, `{}`, string(row.ExtraHeaders))

	all, err := repo.ListByProvider(ctx, p.ID)
	require.NoError(t, err)
	assert.Len(t, all, 2)

	// (provider, name) is unique, soft-deleted rows included.
	dup := &model.ProviderAccount{ProviderID: p.ID, Name: "alice", APIKey: "enc://k3"}
	require.Error(t, repo.Create(ctx, dup), "a duplicate name is refused by the unique key")

	// The duplicate-key check for imports.
	byPrint, err := repo.FindByFingerprint(ctx, p.ID, secret.FingerprintKey("k2"))
	require.NoError(t, err)
	assert.Equal(t, b.ID, byPrint.ID)
	_, err = repo.FindByFingerprint(ctx, p.ID, secret.FingerprintKey("nope"))
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	_, err = repo.FindByFingerprint(ctx, p.ID, "")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)

	// Disabling bob: the active list and the all-replica list agree.
	b.Status = model.ProviderAccountDisabled
	require.NoError(t, repo.Update(ctx, b))
	active, err := repo.ListActive(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, active, 1)
	assert.Equal(t, a.ID, active[0].ID)
	active, err = repo.ListAllActive(ctx)
	require.NoError(t, err)
	assert.Len(t, active, 1)

	// A cooldown on the row, read back with the provider's name.
	until := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	require.NoError(t, repo.SetCooldown(ctx, a.ID, &until, "quota_weekly", "weekly quota exhausted"))
	cooling, err := repo.ListCoolingDownWithProvider(ctx, time.Now())
	require.NoError(t, err)
	require.Len(t, cooling, 1)
	assert.Equal(t, "pool", cooling[0].ProviderName)
	assert.Equal(t, a.ID, cooling[0].AccountID)
	assert.True(t, cooling[0].Until.Equal(until), "until %s, want %s", cooling[0].Until, until)
	assert.Equal(t, "quota_weekly", cooling[0].Class)
	assert.Equal(t, "weekly quota exhausted", cooling[0].Detail)
	none, err := repo.ListCoolingDownWithProvider(ctx, until.Add(time.Minute))
	require.NoError(t, err)
	assert.Empty(t, none, "past the deadline nothing is cooling")

	// Clearing the cooldown empties the row.
	require.NoError(t, repo.SetCooldown(ctx, a.ID, nil, "", ""))
	cooling, err = repo.ListCoolingDownWithProvider(ctx, time.Now())
	require.NoError(t, err)
	assert.Empty(t, cooling)
	assert.Nil(t, load(a.ID).CooldownUntil)

	// Scoped reads: an account is addressed by (provider, id).
	got, err := repo.GetByID(ctx, p.ID, a.ID)
	require.NoError(t, err)
	assert.Equal(t, a.ID, got.ID)
	_, err = repo.GetByID(ctx, p.ID+1, a.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)

	// Soft delete keeps the name taken: the tombstone rename the admin
	// handler performs is what frees it.
	require.NoError(t, repo.Delete(ctx, p.ID, b.ID))
	_, err = repo.GetByID(ctx, p.ID, b.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	all, err = repo.ListByProvider(ctx, p.ID)
	require.NoError(t, err)
	assert.Len(t, all, 1)
	err = repo.Create(ctx, &model.ProviderAccount{ProviderID: p.ID, Name: "bob", APIKey: "enc://k4"})
	require.Error(t, err, "the name is still taken by the soft-deleted row")

	lastUsed := time.Now().UTC()
	require.NoError(t, repo.TouchLastUsed(ctx, a.ID, lastUsed))
	assert.WithinDuration(t, lastUsed, *load(a.ID).LastUsedAt, time.Second)

	// The all-replica list follows the provider: an account whose provider
	// is soft-deleted belongs to no pool any more.
	gone := &model.Provider{Name: "gone", DisplayName: "gone", AdapterType: "openai_compatible", BaseURL: "https://upstream/v1", Status: 1}
	require.NoError(t, db.Create(gone).Error)
	c := &model.ProviderAccount{ProviderID: gone.ID, Name: "carol", APIKey: "enc://k5"}
	require.NoError(t, repo.Create(ctx, c))
	active, err = repo.ListAllActive(ctx)
	require.NoError(t, err)
	require.Len(t, active, 2)
	require.NoError(t, db.Delete(&model.Provider{}, gone.ID).Error)
	active, err = repo.ListAllActive(ctx)
	require.NoError(t, err)
	require.Len(t, active, 1)
	assert.Equal(t, a.ID, active[0].ID)
}
