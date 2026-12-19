package repository

import (
	"context"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// newOrgMemberDB is an in-memory database carrying the constraint the migrations put
// on organization_members (000047: UNIQUE(org_id, user_id)). AutoMigrate does not
// know about it, and without it a removed member could simply be inserted a second
// time — the case these tests are about.
func newOrgMemberDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Organization{}, &model.OrgMember{}))
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX organization_members_org_user ON organization_members (org_id, user_id)").Error)
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
	})
	return db
}

// Removing a member is a soft delete: the row stays and keeps the (org, user) slot.
// Adding that user again used to run into the unique index, so a member removed by
// mistake could not be put back (the handler answered 500). The row is restored, with
// the role this request gives.
func TestOrgRepo_AddMember_RestoresRemovedMember(t *testing.T) {
	db := newOrgMemberDB(t)
	repo := NewOrgRepo(db)
	ctx := context.Background()
	org := &model.Organization{Name: "org-a", DisplayName: "A", Status: 1}
	require.NoError(t, db.Create(org).Error)

	add := func(role string) error {
		return repo.AddMember(ctx, &model.OrgMember{OrgID: org.ID, UserID: 42, Role: role, JoinedAt: time.Now()})
	}
	require.NoError(t, add(model.RoleMember))
	require.NoError(t, repo.RemoveMember(ctx, org.ID, 42))
	_, err := repo.GetMember(ctx, org.ID, 42)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound, "removed: no active row left")

	require.NoError(t, add(model.RoleAdmin))
	m, err := repo.GetMember(ctx, org.ID, 42)
	require.NoError(t, err)
	assert.Equal(t, model.RoleAdmin, m.Role)
	/* one row — restored, not restored plus a second one */
	var rows int64
	require.NoError(t, db.Unscoped().Model(&model.OrgMember{}).Where("org_id = ? AND user_id = ?", org.ID, 42).Count(&rows).Error)
	assert.Equal(t, int64(1), rows)
}

func TestOrgRepo_AddMember_NewMemberIsCreated(t *testing.T) {
	db := newOrgMemberDB(t)
	repo := NewOrgRepo(db)
	ctx := context.Background()
	org := &model.Organization{Name: "org-a", DisplayName: "A", Status: 1}
	require.NoError(t, db.Create(org).Error)

	require.NoError(t, repo.AddMember(ctx, &model.OrgMember{OrgID: org.ID, UserID: 7, Role: model.RoleMember, JoinedAt: time.Now()}))
	m, err := repo.GetMember(ctx, org.ID, 7)
	require.NoError(t, err)
	assert.Equal(t, model.RoleMember, m.Role)
	/* adding an active member a second time is the handler's to refuse; the index is what answers here */
	assert.Error(t, repo.AddMember(ctx, &model.OrgMember{OrgID: org.ID, UserID: 7, Role: model.RoleMember, JoinedAt: time.Now()}))
}

// Start-up used to make every account a member of the default organization at
// every start — those rows are in every database that has been restarted —
// and still makes one of an account that belongs to no other. The membership
// that says where an account belongs is any other one. The oldest row used to
// answer, so an account that joined an organization after a restart — its row
// of the default organization older — was taken for a member of the default
// one: it logged in there, and the organization's being disabled no longer
// kept it out.
func TestOrgRepo_GetMemberByUserID_AnswersTheOrganizationOfItsOwn(t *testing.T) {
	db := newOrgMemberDB(t)
	repo := NewOrgRepo(db)
	ctx := context.Background()
	def := &model.Organization{Name: DefaultOrgName, DisplayName: "Default Organization", Status: 1}
	orgA := &model.Organization{Name: "org-a", DisplayName: "A", Status: 1}
	for _, org := range []*model.Organization{def, orgA} {
		require.NoError(t, db.Create(org).Error)
	}
	member := func(org *model.Organization, user int64) {
		t.Helper()
		require.NoError(t, db.Create(&model.OrgMember{OrgID: org.ID, UserID: user, Role: model.RoleMember, JoinedAt: time.Now()}).Error)
	}
	member(def, 42) // the row every account is given at start-up
	member(orgA, 42)
	member(orgA, 43)
	member(def, 43)
	member(def, 44)
	member(orgA, 45)
	member(def, 45)
	require.NoError(t, repo.RemoveMember(ctx, orgA.ID, 45))

	for _, tc := range []struct {
		name string
		user int64
		want *model.Organization
	}{
		{"its row of the default organization came first", 42, orgA},
		{"its row of the default organization came last", 43, orgA},
		{"the default organization is all it holds", 44, def},
		{"removed from the organization it joined", 45, def},
	} {
		m, err := repo.GetMemberByUserID(ctx, tc.user)
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want.ID, m.OrgID, tc.name)
	}
	_, err := repo.GetMemberByUserID(ctx, 46)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound, "a member of nothing")

	/* a database with no default organization, as before the first start */
	bare := newOrgMemberDB(t)
	require.NoError(t, bare.Create(&model.Organization{Name: "org-b", DisplayName: "B", Status: 1}).Error)
	require.NoError(t, bare.Create(&model.OrgMember{OrgID: 1, UserID: 7, Role: model.RoleAdmin, JoinedAt: time.Now()}).Error)
	m, err := NewOrgRepo(bare).GetMemberByUserID(ctx, 7)
	require.NoError(t, err)
	assert.Equal(t, int64(1), m.OrgID)
	assert.Equal(t, model.RoleAdmin, m.Role)
}
