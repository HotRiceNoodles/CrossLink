package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func newCredentialDB(t *testing.T, tables ...any) (*gorm.DB, *model.Provider, []model.ProviderAccount) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(tables...))
	p := &model.Provider{Name: "pool", DisplayName: "pool", AdapterType: "openai_compatible", BaseURL: "https://upstream/v1", Status: 1, APIKey: "enc://current"}
	require.NoError(t, db.Create(p).Error)
	var accounts []model.ProviderAccount
	// Created through the repository, as in production: it fills the JSON
	// columns the table requires.
	accountRepo := NewProviderAccountRepo(db)
	for _, name := range []string{"alice", "bob"} {
		a := &model.ProviderAccount{ProviderID: p.ID, Name: name, APIKey: "enc://" + name, Weight: 100, Status: model.ProviderAccountActive}
		require.NoError(t, accountRepo.Create(context.Background(), a))
		accounts = append(accounts, *a)
	}
	return db, p, accounts
}

func TestProviderAccountAllocationRepo_Lifecycle(t *testing.T) {
	t.Parallel()
	db, _, accounts := newCredentialDB(t, &model.Provider{}, &model.ProviderAccount{}, &model.ProviderAccountAllocation{})
	repo := NewProviderAccountAllocationRepo(db)
	ctx := context.Background()

	created, err := repo.Upsert(ctx, &model.ProviderAccountAllocation{AccountID: accounts[0].ID, Scope: model.AllocationScopeTeam, TargetID: 5, LimitMonthlyRequests: 100, CreatedBy: "alice"})
	require.NoError(t, err)
	require.NotNil(t, created)
	assert.NotZero(t, created.ID)
	assert.Equal(t, int64(100), created.LimitMonthlyRequests)
	assert.Equal(t, int64(0), created.LimitMonthlyTokens, "column default")
	assert.Equal(t, "alice", created.CreatedBy)
	assert.False(t, created.CreatedAt.IsZero())

	// The same subject on the same account: one row, the limits replaced.
	older := created.UpdatedAt.Add(-time.Hour)
	require.NoError(t, db.Model(&model.ProviderAccountAllocation{}).Where("id = ?", created.ID).Update("updated_at", older).Error)
	replaced, err := repo.Upsert(ctx, &model.ProviderAccountAllocation{AccountID: accounts[0].ID, Scope: model.AllocationScopeTeam, TargetID: 5, LimitMonthlyTokens: 5000, CreatedBy: "bob"})
	require.NoError(t, err)
	assert.Equal(t, created.ID, replaced.ID)
	assert.Equal(t, int64(0), replaced.LimitMonthlyRequests, "a limit the write leaves out is not kept")
	assert.Equal(t, int64(5000), replaced.LimitMonthlyTokens)
	assert.Equal(t, "bob", replaced.CreatedBy)
	assert.True(t, replaced.CreatedAt.Equal(created.CreatedAt), "the allocation keeps its first moment")
	assert.True(t, replaced.UpdatedAt.After(older))

	// Another subject, and the same subject on another account, are their own rows.
	for _, a := range []*model.ProviderAccountAllocation{
		{AccountID: accounts[0].ID, Scope: model.AllocationScopeOrg, TargetID: 5},
		{AccountID: accounts[0].ID, Scope: model.AllocationScopeTeam, TargetID: 6},
		{AccountID: accounts[1].ID, Scope: model.AllocationScopeTeam, TargetID: 5},
	} {
		_, err := repo.Upsert(ctx, a)
		require.NoError(t, err)
	}

	all, err := repo.ListByAccounts(ctx, []int64{accounts[0].ID, accounts[1].ID, 999})
	require.NoError(t, err)
	require.Len(t, all, 4)
	subjects := make([]string, 0, len(all))
	for _, al := range all {
		subjects = append(subjects, fmt.Sprintf("%d/%s/%d", al.AccountID, al.Scope, al.TargetID))
	}
	assert.Equal(t, []string{
		fmt.Sprintf("%d/team/5", accounts[0].ID), fmt.Sprintf("%d/org/5", accounts[0].ID), fmt.Sprintf("%d/team/6", accounts[0].ID),
		fmt.Sprintf("%d/team/5", accounts[1].ID),
	}, subjects, "by account, then by age")

	mine, err := repo.ListByAccount(ctx, accounts[1].ID)
	require.NoError(t, err)
	require.Len(t, mine, 1)
	assert.Equal(t, int64(5), mine[0].TargetID)

	none, err := repo.ListByAccounts(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, none, "nothing asked, nothing read")

	got, err := repo.GetByID(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, replaced.ID, got.ID)
	_, err = repo.GetByID(ctx, 999)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)

	// Delete is scoped to the account it is addressed through.
	ok, err := repo.Delete(ctx, accounts[1].ID, created.ID)
	require.NoError(t, err)
	assert.False(t, ok, "another account's allocation is not this account's to delete")
	ok, err = repo.Delete(ctx, accounts[0].ID, created.ID)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = repo.Delete(ctx, accounts[0].ID, created.ID)
	require.NoError(t, err)
	assert.False(t, ok)
	require.NoError(t, repo.DeleteByAccount(ctx, accounts[0].ID))
	all, err = repo.ListByAccounts(ctx, []int64{accounts[0].ID, accounts[1].ID})
	require.NoError(t, err)
	assert.Len(t, all, 1)
}

// A database that has not run migration 000140 reads as "nothing is
// allocated" rather than failing every plan-pool load.
func TestProviderAccountAllocationRepo_MissingTableReadsEmpty(t *testing.T) {
	t.Parallel()
	db, _, accounts := newCredentialDB(t, &model.Provider{}, &model.ProviderAccount{})
	repo := NewProviderAccountAllocationRepo(db)

	rows, err := repo.ListByAccounts(context.Background(), []int64{accounts[0].ID})
	require.NoError(t, err)
	assert.Empty(t, rows)
}

func TestProviderCredentialRepo_PrevKeyBookkeeping(t *testing.T) {
	t.Parallel()
	db, p, accounts := newCredentialDB(t, &model.Provider{}, &model.ProviderAccount{})
	repo := NewProviderCredentialRepo(db)
	ctx := context.Background()
	until := time.Now().Add(time.Hour).UTC()
	loadAccount := func(i int) model.ProviderAccount {
		t.Helper()
		var row model.ProviderAccount
		require.NoError(t, db.First(&row, accounts[i].ID).Error)
		return row
	}

	// Without a previous key there is nothing to stamp: the mark would outlive
	// the rotation it described.
	at := time.Now().UTC()
	require.NoError(t, repo.StampPrevKeyUsed(ctx, p.ID, accounts[0].ID, at))
	assert.Nil(t, loadAccount(0).PrevKeyUsedAt)
	require.NoError(t, repo.StampPrevKeyUsed(ctx, p.ID, 0, at))
	var provider model.Provider
	require.NoError(t, db.First(&provider, p.ID).Error)
	assert.Nil(t, provider.PrevKeyUsedAt)

	require.NoError(t, db.Model(&model.ProviderAccount{}).Where("id = ?", accounts[0].ID).Updates(map[string]any{"prev_api_key": "enc://old", "prev_key_until": until}).Error)
	require.NoError(t, db.Model(&model.Provider{}).Where("id = ?", p.ID).Updates(map[string]any{"prev_api_key": "enc://old", "prev_key_until": until}).Error)

	// The account stamp is addressed by (provider, account): a mismatched
	// provider leaves the row alone.
	require.NoError(t, repo.StampPrevKeyUsed(ctx, p.ID+1, accounts[0].ID, at))
	assert.Nil(t, loadAccount(0).PrevKeyUsedAt)
	require.NoError(t, repo.StampPrevKeyUsed(ctx, p.ID, accounts[0].ID, at))
	stamped := loadAccount(0)
	require.NotNil(t, stamped.PrevKeyUsedAt)
	assert.True(t, stamped.PrevKeyUsedAt.Equal(at))
	assert.Nil(t, loadAccount(1).PrevKeyUsedAt, "the sibling account is not touched")
	require.NoError(t, repo.StampPrevKeyUsed(ctx, p.ID, 0, at))
	require.NoError(t, db.First(&provider, p.ID).Error)
	require.NotNil(t, provider.PrevKeyUsedAt)

	// MarkReminded writes only the named marks, on the named credential.
	require.NoError(t, repo.MarkReminded(ctx, []ReminderStamp{
		{ProviderID: p.ID, AccountID: accounts[0].ID, Expiry: true, Rejected: true, At: at},
		{ProviderID: p.ID, Rotation: true, At: at},
		{ProviderID: p.ID, AccountID: accounts[1].ID, At: at},
	}))
	stamped = loadAccount(0)
	require.NotNil(t, stamped.ExpiryRemindedAt, stamped.RejectedRemindedAt)
	assert.Nil(t, stamped.RotationRemindedAt, "an unnamed mark is left alone")
	assert.Nil(t, loadAccount(1).ExpiryRemindedAt, "no flags: no write")
	require.NoError(t, db.First(&provider, p.ID).Error)
	require.NotNil(t, provider.RotationRemindedAt)
	assert.Nil(t, provider.ExpiryRemindedAt)
}

func TestProviderCredentialRepo_PurgeExpiredPrevKeys(t *testing.T) {
	t.Parallel()
	db, p, accounts := newCredentialDB(t, &model.Provider{}, &model.ProviderAccount{})
	repo := NewProviderCredentialRepo(db)
	ctx := context.Background()
	now := time.Now().UTC()
	closed, live := now.Add(-time.Minute), now.Add(time.Hour)
	used := now.Add(-2 * time.Hour)
	seed := func(table any, id int64, until time.Time, withKey bool) {
		t.Helper()
		updates := map[string]any{"prev_key_until": until, "prev_key_used_at": used}
		if withKey {
			updates["prev_api_key"] = "enc://old"
		}
		require.NoError(t, db.Model(table).Where("id = ?", id).Updates(updates).Error)
	}
	seed(&model.Provider{}, p.ID, closed, true)
	seed(&model.ProviderAccount{}, accounts[0].ID, closed, true) // grace over: purged
	seed(&model.ProviderAccount{}, accounts[1].ID, live, true)   // still inside the window
	require.NoError(t, db.Model(&model.ProviderAccount{}).Where("id = ?", accounts[1].ID).Update("provider_id", p.ID+1).Error)
	// An empty previous key is not a purge, whatever its dates say.
	other := &model.ProviderAccount{ProviderID: p.ID, Name: "carol", APIKey: "enc://carol", Weight: 100, Status: model.ProviderAccountActive, CredentialLifecycle: model.CredentialLifecycle{PrevKeyUntil: &closed}}
	require.NoError(t, NewProviderAccountRepo(db).Create(ctx, other))

	providers, accountsPurged, err := repo.PurgeExpiredPrevKeys(ctx, now)
	require.NoError(t, err)
	assert.EqualValues(t, 1, providers)
	assert.EqualValues(t, 1, accountsPurged)

	var provider model.Provider
	require.NoError(t, db.First(&provider, p.ID).Error)
	assert.Empty(t, provider.PrevAPIKey)
	assert.Nil(t, provider.PrevKeyUntil)
	require.NotNil(t, provider.PrevKeyUsedAt, "the evidence that the new key was refused outlives the window")

	var purged, kept, empty model.ProviderAccount
	require.NoError(t, db.First(&purged, accounts[0].ID).Error)
	assert.Empty(t, purged.PrevAPIKey)
	assert.Nil(t, purged.PrevKeyUntil)
	require.NotNil(t, purged.PrevKeyUsedAt)
	require.NoError(t, db.First(&kept, accounts[1].ID).Error)
	assert.Equal(t, "enc://old", kept.PrevAPIKey, "inside the grace window: nothing changes")
	require.NotNil(t, kept.PrevKeyUntil)
	require.NoError(t, db.First(&empty, other.ID).Error)
	assert.Empty(t, empty.PrevAPIKey)
	require.NotNil(t, empty.PrevKeyUntil, "no previous key: there was nothing to purge")

	// Nothing left to purge.
	providers, accountsPurged, err = repo.PurgeExpiredPrevKeys(ctx, now)
	require.NoError(t, err)
	assert.Zero(t, providers)
	assert.Zero(t, accountsPurged)
}
