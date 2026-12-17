package repository

import (
	"context"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

// PricingRuleRepo stores the pricing rules of provider-model mappings
// (migration 000135). Reads on the request path are the two keyed lookups
// EnabledRules / Mapping / FindMapping; the rest serve the admin API.
type PricingRuleRepo struct {
	db *gorm.DB
}

func NewPricingRuleRepo(db *gorm.DB) *PricingRuleRepo {
	return &PricingRuleRepo{db: db}
}

// ruleDates keeps the DATE columns as calendar days: every driver hands a
// date back as a timestamp when the target is a string.
func ruleDates(rules []model.ModelPricingRule) []model.ModelPricingRule {
	for i := range rules {
		rules[i].EffectiveFrom = model.DayOnly(rules[i].EffectiveFrom)
		rules[i].EffectiveTo = model.DayOnly(rules[i].EffectiveTo)
	}
	return rules
}

// EnabledRules returns the rules the engine evaluates. Order is only stable
// for display: the set is validated to be non-overlapping, so no rule comes
// before another.
func (r *PricingRuleRepo) EnabledRules(ctx context.Context, mappingID int64) ([]model.ModelPricingRule, error) {
	var rules []model.ModelPricingRule
	err := r.db.WithContext(ctx).
		Where("provider_model_id = ? AND status = 1", mappingID).
		Order("id ASC").Find(&rules).Error
	return ruleDates(rules), err
}

// Mapping returns the provider and upstream model name of a mapping, the
// identity a usage row carries. providerID 0 = no such mapping. Soft-deleted
// mappings count: their rules keep being priced until they are hard-deleted.
func (r *PricingRuleRepo) Mapping(ctx context.Context, mappingID int64) (int64, string, error) {
	var row struct {
		ProviderID    int64
		ProviderModel string
	}
	err := r.db.WithContext(ctx).Table("provider_models").
		Select("provider_id, provider_model").Where("id = ?", mappingID).
		Limit(1).Find(&row).Error
	return row.ProviderID, row.ProviderModel, err
}

// FindMapping is Mapping the other way round: the id behind a usage row's
// (provider, upstream model). 0 = none.
func (r *PricingRuleRepo) FindMapping(ctx context.Context, providerID int64, providerModel string) (int64, error) {
	var id int64
	err := r.db.WithContext(ctx).Table("provider_models").
		Select("id").Where("provider_id = ? AND provider_model = ?", providerID, providerModel).
		Limit(1).Find(&id).Error
	return id, err
}

// ListByMapping returns every rule of a mapping, disabled ones included.
func (r *PricingRuleRepo) ListByMapping(ctx context.Context, mappingID int64) ([]model.ModelPricingRule, error) {
	var rules []model.ModelPricingRule
	err := r.db.WithContext(ctx).Where("provider_model_id = ?", mappingID).Order("id ASC").Find(&rules).Error
	return ruleDates(rules), err
}

func (r *PricingRuleRepo) Get(ctx context.Context, id int64) (*model.ModelPricingRule, error) {
	var rule model.ModelPricingRule
	if err := r.db.WithContext(ctx).First(&rule, id).Error; err != nil {
		return nil, err
	}
	one := ruleDates([]model.ModelPricingRule{rule})
	return &one[0], nil
}

func (r *PricingRuleRepo) Create(ctx context.Context, rule *model.ModelPricingRule) error {
	return r.db.WithContext(ctx).Create(rule).Error
}

// Save writes every editable column of an existing rule.
func (r *PricingRuleRepo) Save(ctx context.Context, rule *model.ModelPricingRule) error {
	return r.db.WithContext(ctx).Model(&model.ModelPricingRule{}).Where("id = ?", rule.ID).
		Select("kind", "name", "days_of_week", "start_minute", "end_minute", "timezone",
			"effective_from", "effective_to", "period", "min_tokens", "max_tokens",
			"input_price", "output_price", "input_multiplier", "output_multiplier", "status", "updated_at").
		Updates(rule).Error
}

func (r *PricingRuleRepo) Delete(ctx context.Context, id int64) (int64, error) {
	res := r.db.WithContext(ctx).Delete(&model.ModelPricingRule{}, id)
	return res.RowsAffected, res.Error
}

// SumMappingTokens is the ledger a lost volume-tier counter is rebuilt from:
// the tokens usage_logs holds for one "provider × upstream model" since a
// point in time (index idx_usage_logs_provider_model_created).
func (r *PricingRuleRepo) SumMappingTokens(ctx context.Context, providerID int64, providerModel string, since time.Time) (int64, error) {
	var tokens int64
	err := r.db.WithContext(ctx).Model(&model.UsageLog{}).
		Select("COALESCE(SUM(input_tokens + output_tokens), 0)").
		Where("provider_id = ? AND model_used = ? AND created_at >= ?", providerID, providerModel, since).
		Scan(&tokens).Error
	return tokens, err
}
