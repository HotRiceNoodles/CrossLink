package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/crosslink/internal/model"
)

func routingRuleTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.RoutingRule{}))
	return db
}

// pinRule builds an enabled pin_zone rule with no conditions (matches every
// request), the shape the ordering and merge tests need.
func pinRule(orgID int64, name string, priority int) *model.RoutingRule {
	return &model.RoutingRule{
		OrgID: orgID, Name: name, Status: 1, Priority: priority,
		ActionType: model.RuleActionPinZone, ActionValue: model.ComputeZoneInternalOwned,
	}
}

func TestRoutingRuleRepo_ListActiveMergesGlobalAndOrg(t *testing.T) {
	t.Parallel()
	db := routingRuleTestDB(t)
	repo := NewRoutingRuleRepo(db)
	ctx := context.Background()

	// Priority order across the two scopes: 10 (org), 20 (global), 30 (org).
	require.NoError(t, repo.Create(ctx, pinRule(7, "org-first", 10)))
	require.NoError(t, repo.Create(ctx, pinRule(0, "global-second", 20)))
	require.NoError(t, repo.Create(ctx, pinRule(7, "org-third", 30)))
	require.NoError(t, repo.Create(ctx, pinRule(8, "other-org", 5)))
	// The disabled one must never come back.
	off := pinRule(7, "org-disabled", 1)
	off.Status = 0
	require.NoError(t, repo.Create(ctx, off))

	rules, err := repo.ListActive(ctx, 7)
	require.NoError(t, err)
	require.Len(t, rules, 3)
	names := []string{rules[0].Name, rules[1].Name, rules[2].Name}
	assert.Equal(t, []string{"org-first", "global-second", "org-third"}, names)

	// Same priority: the smaller id evaluates first.
	tieA, tieB := pinRule(7, "tie-a", 40), pinRule(7, "tie-b", 40)
	require.NoError(t, repo.Create(ctx, tieA))
	require.NoError(t, repo.Create(ctx, tieB))
	rules, err = repo.ListActive(ctx, 7)
	require.NoError(t, err)
	require.Len(t, rules, 5)
	assert.Less(t, rules[3].ID, rules[4].ID)
	assert.Equal(t, "tie-a", rules[3].Name)
	assert.Equal(t, "tie-b", rules[4].Name)

	// org 0 = the global set only.
	rules, err = repo.ListActive(ctx, 0)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, "global-second", rules[0].Name)
}

func TestRoutingRuleRepo_ListByScope(t *testing.T) {
	t.Parallel()
	db := routingRuleTestDB(t)
	repo := NewRoutingRuleRepo(db)
	ctx := context.Background()
	require.NoError(t, repo.Create(ctx, pinRule(0, "global", 10)))
	require.NoError(t, repo.Create(ctx, pinRule(7, "org", 20)))
	require.NoError(t, repo.Create(ctx, pinRule(8, "other", 30)))

	rules, err := repo.ListByScope(ctx, 7, true)
	require.NoError(t, err)
	require.Len(t, rules, 2)
	assert.Equal(t, "global", rules[0].Name)
	assert.Equal(t, "org", rules[1].Name)

	rules, err = repo.ListByScope(ctx, 7, false)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, "org", rules[0].Name)

	// The platform view only ever sees the global rules.
	rules, err = repo.ListByScope(ctx, 0, true)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, "global", rules[0].Name)
}

func TestRoutingRuleRepo_SaveGetDelete(t *testing.T) {
	t.Parallel()
	db := routingRuleTestDB(t)
	repo := NewRoutingRuleRepo(db)
	ctx := context.Background()

	rule := pinRule(7, "gate", 10)
	rule.Description = "before"
	rule.SetPatternList([]string{"glm-*"})
	rule.SetConditionList([]model.RuleCondition{{Type: model.RuleConditionTaskTag, Value: "etl"}})
	require.NoError(t, repo.Create(ctx, rule))
	require.NotZero(t, rule.ID)

	got, err := repo.Get(ctx, rule.ID)
	require.NoError(t, err)
	assert.Equal(t, "etl", got.ConditionList()[0].Value)

	// Whole-row save: an edit down to no patterns/conditions must clear them.
	got.Description = "after"
	got.Status = 0
	got.SetPatternList(nil)
	got.SetConditionList(nil)
	require.NoError(t, repo.Save(ctx, got))

	again, err := repo.Get(ctx, rule.ID)
	require.NoError(t, err)
	assert.Equal(t, "after", again.Description)
	assert.EqualValues(t, 0, again.Status)
	assert.Empty(t, again.PatternList())
	assert.Empty(t, again.ConditionList())

	n, err := repo.Delete(ctx, rule.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	_, err = repo.Get(ctx, rule.ID)
	require.Error(t, err, "gorm.ErrRecordNotFound")
	assert.True(t, errors.Is(err, gorm.ErrRecordNotFound))

	n, err = repo.Delete(ctx, rule.ID)
	require.NoError(t, err)
	assert.Zero(t, n, "deleting an already-deleted rule touches nothing")
}

func TestRoutingRuleRepo_SetOrder(t *testing.T) {
	t.Parallel()
	db := routingRuleTestDB(t)
	repo := NewRoutingRuleRepo(db)
	ctx := context.Background()

	var a, b, c, global, other *model.RoutingRule
	a, b, c = pinRule(7, "a", 100), pinRule(7, "b", 200), pinRule(7, "c", 300)
	global, other = pinRule(0, "global", 50), pinRule(8, "other", 60)
	for _, r := range []*model.RoutingRule{a, b, c, global, other} {
		require.NoError(t, repo.Create(ctx, r))
	}

	// Reorder c, a, b — and try to move the global rule (belongs to org 0).
	require.NoError(t, repo.SetOrder(ctx, 7, []int64{c.ID, a.ID, b.ID, global.ID}))

	// Read each row into a fresh struct: a reused one would turn its non-zero
	// fields into extra WHERE conditions (the GORM struct-query trap).
	priorityOf := func(t *testing.T, name string) int {
		t.Helper()
		var row model.RoutingRule
		require.NoError(t, db.Where("name = ?", name).First(&row).Error)
		return row.Priority
	}

	assert.Equal(t, 10, priorityOf(t, "c"))
	assert.Equal(t, 20, priorityOf(t, "a"))
	assert.Equal(t, 30, priorityOf(t, "b"))
	assert.Equal(t, 50, priorityOf(t, "global"), "a rule outside orgID keeps its priority")
	assert.Equal(t, 60, priorityOf(t, "other"))

	// Ids left out of the list keep their priority.
	require.NoError(t, repo.SetOrder(ctx, 7, []int64{b.ID}))
	assert.Equal(t, 10, priorityOf(t, "b"))
	assert.Equal(t, 20, priorityOf(t, "a"))
}

func TestRoutingRuleRepo_UniqueOrgName(t *testing.T) {
	t.Parallel()
	db := routingRuleTestDB(t)
	repo := NewRoutingRuleRepo(db)
	ctx := context.Background()

	require.NoError(t, repo.Create(ctx, pinRule(7, "gate", 10)))
	require.Error(t, repo.Create(ctx, pinRule(7, "gate", 20)), "(org_id, name) is unique")

	// The same name under another org and under the platform is fine.
	require.NoError(t, repo.Create(ctx, pinRule(8, "gate", 10)))
	require.NoError(t, repo.Create(ctx, pinRule(0, "gate", 10)))
}
