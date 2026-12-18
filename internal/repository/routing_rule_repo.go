package repository

import (
	"context"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

// RoutingRuleRepo stores the routing rules of an organization plus the
// platform-level ones (migration 000141). ListActive is the request-path
// read the rule engine caches per org; the rest serve the admin API.
type RoutingRuleRepo struct {
	db *gorm.DB
}

func NewRoutingRuleRepo(db *gorm.DB) *RoutingRuleRepo {
	return &RoutingRuleRepo{db: db}
}

// ListActive returns the rules in force for orgID — the platform-level rules
// (org_id = 0) plus the org's own — enabled only, in evaluation order
// (priority ascending, ties by id). orgID 0 asks for the global set alone,
// which is what a request with no organization evaluates.
func (r *RoutingRuleRepo) ListActive(ctx context.Context, orgID int64) ([]model.RoutingRule, error) {
	var rules []model.RoutingRule
	err := r.db.WithContext(ctx).
		Where("status = 1 AND (org_id = 0 OR org_id = ?)", orgID).
		Order("priority ASC, id ASC").Find(&rules).Error
	return rules, err
}

// ListByScope returns the rules an admin view lists: the org's own rules and,
// when includeGlobal is set, the platform-level ones interleaved in
// evaluation order. orgID 0 is the platform view and only ever sees the
// global rules.
func (r *RoutingRuleRepo) ListByScope(ctx context.Context, orgID int64, includeGlobal bool) ([]model.RoutingRule, error) {
	q := r.db.WithContext(ctx)
	switch {
	case orgID > 0 && includeGlobal:
		q = q.Where("org_id IN ?", []int64{0, orgID})
	case orgID > 0:
		q = q.Where("org_id = ?", orgID)
	default:
		q = q.Where("org_id = 0")
	}
	var rules []model.RoutingRule
	err := q.Order("priority ASC, id ASC").Find(&rules).Error
	return rules, err
}

func (r *RoutingRuleRepo) Get(ctx context.Context, id int64) (*model.RoutingRule, error) {
	var rule model.RoutingRule
	if err := r.db.WithContext(ctx).First(&rule, id).Error; err != nil {
		return nil, err
	}
	return &rule, nil
}

func (r *RoutingRuleRepo) Create(ctx context.Context, rule *model.RoutingRule) error {
	return r.db.WithContext(ctx).Create(rule).Error
}

// Save writes every editable column of an existing rule. The JSON columns go
// through the whole-row update like the rest, so a rule edited down to no
// conditions stays empty instead of keeping its old rows.
func (r *RoutingRuleRepo) Save(ctx context.Context, rule *model.RoutingRule) error {
	return r.db.WithContext(ctx).Model(&model.RoutingRule{}).Where("id = ?", rule.ID).
		Select("org_id", "name", "description", "status", "priority", "model_patterns",
			"conditions", "action_type", "action_value", "created_by", "updated_at").
		Updates(rule).Error
}

func (r *RoutingRuleRepo) Delete(ctx context.Context, id int64) (int64, error) {
	res := r.db.WithContext(ctx).Delete(&model.RoutingRule{}, id)
	return res.RowsAffected, res.Error
}

// SetOrder renumbers the given rules to priority 10, 20, 30… in the order
// given, in one transaction. Only rows belonging to orgID move — a platform
// rule an org view listed for reading cannot be reordered by an org admin —
// and ids left out of the list keep their priority.
func (r *RoutingRuleRepo) SetOrder(ctx context.Context, orgID int64, ids []int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for i, id := range ids {
			res := tx.Model(&model.RoutingRule{}).
				Where("id = ? AND org_id = ?", id, orgID).
				Update("priority", (i+1)*10)
			if res.Error != nil {
				return res.Error
			}
		}
		return nil
	})
}
