package repository

import (
	"context"
	"fmt"
	"testing"

	"github.com/crosslink/internal/model"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type apiKeySeed struct {
	db  *gorm.DB
	seq int
}

func newAPIKeySeed(t *testing.T) *apiKeySeed {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Role{}, &model.User{}, &model.APIKey{}))
	return &apiKeySeed{db: db}
}

func (s *apiKeySeed) user(t *testing.T, status int16, softDelete bool) *model.User {
	t.Helper()
	s.seq++
	u := &model.User{Username: fmt.Sprintf("u%d", s.seq), DisplayName: "u", PasswordHash: "x", RoleID: 1, Status: status}
	require.NoError(t, s.db.Create(u).Error)
	if status != 1 {
		// Create reads 0 as "unset" on a default:1 column, so write it directly.
		require.NoError(t, s.db.Model(&model.User{}).Where("id = ?", u.ID).Update("status", status).Error)
	}
	if softDelete {
		require.NoError(t, s.db.Delete(&model.User{}, u.ID).Error)
	}
	return u
}

func (s *apiKeySeed) key(t *testing.T, creator int64, orgID *int64, status int16) *model.APIKey {
	t.Helper()
	s.seq++
	k := &model.APIKey{Name: "k", KeyHash: fmt.Sprintf("hash-%d", s.seq), KeyPrefix: "sk-test", Status: status, CreatedByID: &creator, OrgID: orgID}
	require.NoError(t, s.db.Create(k).Error)
	return k
}

func (s *apiKeySeed) loadKey(t *testing.T, id int64) *model.APIKey {
	t.Helper()
	var k model.APIKey
	require.NoError(t, s.db.Unscoped().First(&k, id).Error)
	return &k
}

func int64Ptr(v int64) *int64 { return &v }

func TestAPIKeyRepo_ListActiveKeysOfInactiveCreators(t *testing.T) {
	s := newAPIKeySeed(t)
	repo := NewAPIKeyRepo(s.db)
	ctx := context.Background()

	active := s.user(t, 1, false)
	disabled := s.user(t, 0, false)
	gone := s.user(t, 1, true)

	s.key(t, active.ID, int64Ptr(7), 1) // its creator can still use it
	s.key(t, disabled.ID, int64Ptr(7), 1)
	s.key(t, disabled.ID, int64Ptr(9), 1)
	s.key(t, disabled.ID, int64Ptr(7), 2) // already disabled
	deletedKey := s.key(t, disabled.ID, int64Ptr(7), 1)
	require.NoError(t, s.db.Delete(&model.APIKey{}, deletedKey.ID).Error)
	s.key(t, gone.ID, int64Ptr(7), 1)

	report, err := repo.ListActiveKeysOfInactiveCreators(ctx, 0)
	require.NoError(t, err)
	assert.Equal(t, []OrphanedCreatorKeySummary{
		{UserID: disabled.ID, Username: disabled.Username, DisplayName: "u", ActiveKeys: 2},
		{UserID: gone.ID, Username: gone.Username, DisplayName: "u", Deleted: true, ActiveKeys: 1},
	}, report)

	scoped, err := repo.ListActiveKeysOfInactiveCreators(ctx, 9)
	require.NoError(t, err)
	require.Len(t, scoped, 1)
	assert.Equal(t, disabled.ID, scoped[0].UserID)
}

func TestAPIKeyRepo_CascadePrimitivesRespectOrgScope(t *testing.T) {
	s := newAPIKeySeed(t)
	repo := NewAPIKeyRepo(s.db)
	ctx := context.Background()

	disabled := s.user(t, 0, false)
	mine := s.key(t, disabled.ID, int64Ptr(7), 1)
	theirs := s.key(t, disabled.ID, int64Ptr(9), 1)
	unscoped := s.key(t, disabled.ID, nil, 1)

	// Scoped to org 7, neither primitive reaches a key outside that org.
	keys, err := repo.DisableByCreatorID(ctx, 7, disabled.ID)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	assert.Equal(t, mine.ID, keys[0].ID)
	assert.Equal(t, int16(2), s.loadKey(t, mine.ID).Status)
	assert.Equal(t, int16(1), s.loadKey(t, theirs.ID).Status)
	assert.Equal(t, int16(1), s.loadKey(t, unscoped.ID).Status)

	moved, err := repo.TransferOwnership(ctx, 7, []int64{theirs.ID}, 99, "new-owner", nil)
	require.NoError(t, err)
	assert.Empty(t, moved)
	require.NotNil(t, s.loadKey(t, theirs.ID).CreatedByID)
	assert.Equal(t, disabled.ID, *s.loadKey(t, theirs.ID).CreatedByID)

	// Re-running is idempotent; without an org the rest is drained.
	again, err := repo.DisableByCreatorID(ctx, 7, disabled.ID)
	require.NoError(t, err)
	assert.Empty(t, again)
	rest, err := repo.DisableByCreatorID(ctx, 0, disabled.ID)
	require.NoError(t, err)
	assert.Len(t, rest, 2)
	report, err := repo.ListActiveKeysOfInactiveCreators(ctx, 0)
	require.NoError(t, err)
	assert.Empty(t, report)
}

func TestAPIKeyRepo_TransferOwnershipTeamModes(t *testing.T) {
	s := newAPIKeySeed(t)
	repo := NewAPIKeyRepo(s.db)
	ctx := context.Background()

	owner := s.user(t, 1, false)
	keep := s.key(t, owner.ID, int64Ptr(7), 1)
	clear := s.key(t, owner.ID, int64Ptr(7), 1)
	assign := s.key(t, owner.ID, int64Ptr(7), 1)
	require.NoError(t, s.db.Model(&model.APIKey{}).Where("id IN ?", []int64{keep.ID, clear.ID}).Update("team_id", 100).Error)

	for _, tc := range []struct {
		name string
		key  *model.APIKey
		team *int64
		want *int64
	}{
		{"nil keeps the team", keep, nil, int64Ptr(100)},
		{"zero clears the team", clear, int64Ptr(0), nil},
		{"positive assigns the team", assign, int64Ptr(200), int64Ptr(200)},
	} {
		moved, err := repo.TransferOwnership(ctx, 7, []int64{tc.key.ID}, 30, "bob", tc.team)
		require.NoError(t, err)
		require.Len(t, moved, 1)
		assert.Equal(t, tc.want, moved[0].TeamID, tc.name)
		assert.Equal(t, tc.want, s.loadKey(t, tc.key.ID).TeamID, tc.name)
	}
}
