package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// F-9 (supervisor source-lead, verified live): the boot-time backfill used to
// stamp EVERY usage_logs row with org_id IS NULL to the default org on EVERY
// start. In the ladder campaign two boots flipped 381k storm rows and 193k
// replayed rows to org 1, mis-attributing unauthenticated/config-key traffic
// (whose org observation is legitimately NULL) and corrupting per-tenant
// reporting. Event logs must NEVER be auto-backfilled; org-scoped entities
// keep their small-table backfill.
func setupBackfillDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, m := range []any{&model.Organization{}, &model.Team{}, &model.User{}, &model.Role{},
		&model.APIKey{}, &model.Provider{}, &model.OrgMember{}, &model.BudgetAlert{},
		&model.UsageLog{}} {
		if err := db.AutoMigrate(m); err != nil {
			t.Fatalf("migrate %T: %v", m, err)
		}
	}
	return db
}

func TestBootBackfill_NeverStampsEventLogNulls(t *testing.T) {
	db := setupBackfillDB(t)

	// Legitimate NULL-org events: unauthenticated/config-key traffic observed
	// with no tenant, exactly what the WAL spool replay writes.
	rows := []model.UsageLog{
		{RouteType: "openai", ModelRequested: "mock", StatusCode: 503, ErrorType: "resolve_error"},
		{RouteType: "openai", ModelRequested: "mock", StatusCode: 200},
	}
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("seed usage_log: %v", err)
		}
	}
	if err := db.Exec("UPDATE usage_logs SET org_id = NULL WHERE id IS NOT NULL").Error; err != nil {
		t.Logf("usage seed: %v", err)
	}

	// Two boots (restart semantics).
	ensureDefaultOrganization(db)
	ensureDefaultOrganization(db)

	var stamped int64
	db.Model(&model.UsageLog{}).Where("org_id IS NOT NULL").Count(&stamped)
	if stamped != 0 {
		t.Fatalf("usage_logs NULL-org events were force-stamped (org set on %d rows) — event logs must never be auto-backfilled", stamped)
	}

	// Org-scoped ENTITIES still get the legacy-schema backfill: a NULL-org
	// team becomes a member of the default org.
	team := model.Team{Name: "legacy-team"}
	if err := db.Create(&team).Error; err != nil {
		t.Fatalf("seed team: %v", err)
	}
	db.Exec("UPDATE teams SET org_id = NULL WHERE id = ?", team.ID)
	ensureDefaultOrganization(db)
	var got model.Team
	if err := db.First(&got, team.ID).Error; err != nil {
		t.Fatalf("reload team: %v", err)
	}
	var def model.Organization
	db.Where("name = ?", "default").First(&def)
	if def.ID == 0 || got.OrgID == nil || *got.OrgID != def.ID {
		t.Fatalf("NULL-org entity should be backfilled to the default org: team.org=%v default=%d", got.OrgID, def.ID)
	}
}

// A provider without an organization is a platform-level one: every
// organization routes to it. The boot backfill used to claim it for the
// default organization on every start, so one restart took every
// platform-level provider away from every other organization.
func TestBootBackfill_LeavesPlatformProvidersShared(t *testing.T) {
	t.Parallel()
	db := setupBackfillDB(t)
	if err := db.AutoMigrate(&model.ProviderModel{}); err != nil {
		t.Fatalf("migrate provider model: %v", err)
	}
	ensureDefaultOrganization(db) // boot 1

	var def model.Organization
	db.Where("name = ?", "default").First(&def)
	otherOrg := model.Organization{Name: "other", DisplayName: "Other Organization", Status: 1}
	if err := db.Create(&otherOrg).Error; err != nil {
		t.Fatalf("seed organization: %v", err)
	}
	defaultOrg := def.ID
	platform := model.Provider{Name: "platform", DisplayName: "Platform", AdapterType: "mock", APIKey: "mock", Status: 1}
	owned := model.Provider{Name: "owned", DisplayName: "Owned", AdapterType: "mock", APIKey: "mock", Status: 1, OrgID: &defaultOrg}
	for _, p := range []*model.Provider{&platform, &owned} {
		if err := db.Create(p).Error; err != nil {
			t.Fatalf("seed provider %s: %v", p.Name, err)
		}
		if err := db.Create(&model.ProviderModel{ProviderID: p.ID, ModelName: p.Name + "-model", ProviderModel: p.Name + "-model", Status: 1}).Error; err != nil {
			t.Fatalf("seed model for %s: %v", p.Name, err)
		}
	}

	ensureDefaultOrganization(db) // boot 2 (restart)

	describe := func(org *int64) string {
		if org == nil {
			return "no organization (platform level)"
		}
		return fmt.Sprintf("organization %d", *org)
	}
	for name, want := range map[string]*int64{"platform": nil, "owned": &defaultOrg} {
		var got model.Provider
		if err := db.Where("name = ?", name).First(&got).Error; err != nil {
			t.Fatalf("reload %s: %v", name, err)
		}
		if describe(got.OrgID) != describe(want) {
			t.Fatalf("%s: %s after a restart, want %s", name, describe(got.OrgID), describe(want))
		}
	}
	repo := repository.NewProviderModelRepo(db)
	models, err := repo.FindByModelName(context.Background(), "platform-model", otherOrg.ID)
	if err != nil || len(models) != 1 {
		t.Fatalf("another organization resolves a platform-level model after a restart: models = %d, err = %v", len(models), err)
	}
	models, err = repo.FindByModelName(context.Background(), "owned-model", otherOrg.ID)
	if err != nil || len(models) != 0 {
		t.Fatalf("another organization must not resolve the default organization's model: models = %d, err = %v", len(models), err)
	}
}

// Restart + WAL-replay attribution consistency: rows written NULL by the
// replay path keep NULL across subsequent boots (the exact scenario that
// flipped 193k rows live: replay writes NULL at 11:03, next boot at 11:27
// stamped them org 1).
func TestBootBackfill_ReplayedRowsKeepNullOrgAcrossRestarts(t *testing.T) {
	db := setupBackfillDB(t)
	ensureDefaultOrganization(db) // boot 1: default org exists

	// Replay-path row: canonical NULL for OrgID=0 (usage_service.go:213).
	evt := "replay-event-1"
	row := model.UsageLog{RouteType: "openai", ModelRequested: "mock", StatusCode: 503, EventID: &evt}
	if err := db.Create(&row).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}

	ensureDefaultOrganization(db) // boot 2 (restart)
	ensureDefaultOrganization(db) // boot 3

	var after model.UsageLog
	if err := db.First(&after, row.ID).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if after.OrgID != nil {
		t.Fatalf("replayed NULL-org event flipped to org %d by restart backfill — attribution must be stable across restarts", *after.OrgID)
	}
}

// One account, one organization. The boot backfill used to register every
// non-admin account as a member of the default organization, on every start.
// A restart then made the members of every other organization members of the
// default one as well, and an account that belonged to none could not be put
// into one any more: it "already belonged to another organization".
func TestBootBackfill_DefaultTakesOnlyTheAccountsOfNoOrganization(t *testing.T) {
	db := setupBackfillDB(t)
	adminRole := model.Role{Name: model.RoleAdmin, DisplayName: "Admin"}
	memberRole := model.Role{Name: model.RoleMember, DisplayName: "Member"}
	for _, role := range []*model.Role{&adminRole, &memberRole} {
		if err := db.Create(role).Error; err != nil {
			t.Fatalf("seed role %s: %v", role.Name, err)
		}
	}
	admin := model.User{Username: "admin", PasswordHash: "x", DisplayName: "admin", RoleID: adminRole.ID, Status: 1}
	loose := model.User{Username: "loose", PasswordHash: "x", DisplayName: "loose", RoleID: memberRole.ID, Status: 1}
	placed := model.User{Username: "placed", PasswordHash: "x", DisplayName: "placed", RoleID: memberRole.ID, Status: 1}
	for _, u := range []*model.User{&admin, &loose, &placed} {
		if err := db.Create(u).Error; err != nil {
			t.Fatalf("seed user %s: %v", u.Username, err)
		}
	}
	/* an account put into an organization while the server was up */
	other := model.Organization{Name: "other", DisplayName: "Other", Status: 1}
	if err := db.Create(&other).Error; err != nil {
		t.Fatalf("seed organization: %v", err)
	}
	if err := db.Create(&model.OrgMember{OrgID: other.ID, UserID: placed.ID, Role: model.RoleMember, JoinedAt: time.Now()}).Error; err != nil {
		t.Fatalf("seed membership: %v", err)
	}

	ensureDefaultOrganization(db) // a restart
	ensureDefaultOrganization(db) // and another one

	var def model.Organization
	db.Where("name = ?", "default").First(&def)
	for _, tc := range []struct {
		user model.User
		want int64
	}{{loose, 1}, {placed, 0}, {admin, 0}} {
		var rows int64
		db.Model(&model.OrgMember{}).Where("org_id = ? AND user_id = ?", def.ID, tc.user.ID).Count(&rows)
		if rows != tc.want {
			t.Fatalf("%s: %d rows of membership in the default organization after a restart, want %d", tc.user.Username, rows, tc.want)
		}
	}
	/* and each is answered with the organization it belongs to */
	orgs := repository.NewOrgRepo(db)
	m, err := orgs.GetMemberByUserID(context.Background(), placed.ID)
	if err != nil || m == nil || m.OrgID != other.ID {
		t.Fatalf("an account of another organization is answered with a membership of org %v after a restart, err %v", m, err)
	}
	if m, err = orgs.GetMemberByUserID(context.Background(), loose.ID); err != nil || m == nil || m.OrgID != def.ID {
		t.Fatalf("an account of no organization is not a member of the default one after a restart: err %v", err)
	}
	/* and the membership it was given says when: the backfill used to write year 1 */
	if m.JoinedAt.Before(time.Now().Add(-time.Minute)) {
		t.Fatalf("the membership the backfill wrote is joined at %s, not now", m.JoinedAt.Format(time.RFC3339))
	}
}
