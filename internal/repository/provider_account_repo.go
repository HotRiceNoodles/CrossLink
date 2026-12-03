package repository

import (
	"context"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// ProviderAccountRepo persists the plan-pool accounts of a provider
// (docs/design/coding-token-plan-pool.md §4). Org scoping is inherited from
// the parent provider: callers resolve the provider through ProviderRepo
// (org-scoped) and address accounts by (providerID, id).
type ProviderAccountRepo struct {
	db *gorm.DB
}

func NewProviderAccountRepo(db *gorm.DB) *ProviderAccountRepo {
	return &ProviderAccountRepo{db: db}
}

func (r *ProviderAccountRepo) scoped() *gorm.DB {
	return r.db.Model(&model.ProviderAccount{})
}

// normalizeJSONColumns gives the two NOT NULL JSON columns an empty object
// when a writer left them unset. SQLite and Postgres have a column default,
// MySQL has none, and GORM sends the zero value explicitly either way.
func normalizeJSONColumns(a *model.ProviderAccount) {
	if len(a.QuotaConfig) == 0 {
		a.QuotaConfig = datatypes.JSON(`{}`)
	}
	if len(a.ExtraHeaders) == 0 {
		a.ExtraHeaders = datatypes.JSON(`{}`)
	}
}

// ListByProvider returns every non-deleted account of one provider in
// selection order: priority ASC, then insertion order.
func (r *ProviderAccountRepo) ListByProvider(ctx context.Context, providerID int64) ([]model.ProviderAccount, error) {
	var accounts []model.ProviderAccount
	err := r.scoped().WithContext(ctx).
		Where("provider_id = ?", providerID).
		Order("priority ASC").Order("id ASC").
		Find(&accounts).Error
	return accounts, err
}

// ListActive returns the enabled (status = 1) accounts of one provider.
func (r *ProviderAccountRepo) ListActive(ctx context.Context, providerID int64) ([]model.ProviderAccount, error) {
	var accounts []model.ProviderAccount
	err := r.scoped().WithContext(ctx).
		Where("provider_id = ? AND status = ?", providerID, model.ProviderAccountActive).
		Order("priority ASC").Order("id ASC").
		Find(&accounts).Error
	return accounts, err
}

// ListAllActive returns every enabled account across live providers (cache
// warm-up). Accounts of a soft-deleted provider are not part of any pool.
func (r *ProviderAccountRepo) ListAllActive(ctx context.Context) ([]model.ProviderAccount, error) {
	var accounts []model.ProviderAccount
	err := r.scoped().WithContext(ctx).
		Where("provider_accounts.status = ?", model.ProviderAccountActive).
		Joins("JOIN providers ON providers.id = provider_accounts.provider_id AND providers.deleted_at IS NULL").
		Order("provider_accounts.provider_id ASC").Order("provider_accounts.priority ASC").Order("provider_accounts.id ASC").
		Find(&accounts).Error
	return accounts, err
}

// ListCoolingDownWithProvider returns the accounts whose persisted cooldown is
// still in the future, each with its provider's name — the boot-time source
// for re-arming the in-process circuits (router.RearmAccountCooldowns).
func (r *ProviderAccountRepo) ListCoolingDownWithProvider(ctx context.Context, now time.Time) ([]model.AccountCooldownRecord, error) {
	var rows []model.AccountCooldownRecord
	err := r.db.WithContext(ctx).
		Table("provider_accounts").
		Select("providers.name AS provider_name, provider_accounts.id AS account_id, "+
			"provider_accounts.cooldown_until AS until, provider_accounts.cooldown_reason AS class, "+
			"provider_accounts.cooldown_detail AS detail").
		Joins("JOIN providers ON providers.id = provider_accounts.provider_id AND providers.deleted_at IS NULL").
		Where("provider_accounts.deleted_at IS NULL AND provider_accounts.cooldown_until IS NOT NULL AND provider_accounts.cooldown_until > ?", now).
		Scan(&rows).Error
	return rows, err
}

func (r *ProviderAccountRepo) GetByID(ctx context.Context, providerID, id int64) (*model.ProviderAccount, error) {
	var a model.ProviderAccount
	if err := r.scoped().WithContext(ctx).
		Where("provider_id = ? AND id = ?", providerID, id).
		First(&a).Error; err != nil {
		return nil, err
	}
	return &a, nil
}

// FindByFingerprint locates a live account by sha256(plaintext key) inside one
// pool — the duplicate check for single and batch imports. gorm.ErrRecordNotFound
// means the key is not in the pool.
func (r *ProviderAccountRepo) FindByFingerprint(ctx context.Context, providerID int64, fingerprint string) (*model.ProviderAccount, error) {
	if fingerprint == "" {
		return nil, gorm.ErrRecordNotFound
	}
	var a model.ProviderAccount
	if err := r.scoped().WithContext(ctx).
		Where("provider_id = ? AND key_fingerprint = ?", providerID, fingerprint).
		First(&a).Error; err != nil {
		return nil, err
	}
	return &a, nil
}

// FindByName returns the LIVE account named name in a pool — the admin write
// path's duplicate check. (provider_id, name) is unique across soft-deleted
// rows, and a deleted account is renamed, so a hit here is a live clash.
func (r *ProviderAccountRepo) FindByName(ctx context.Context, providerID int64, name string) (*model.ProviderAccount, error) {
	if name == "" {
		return nil, gorm.ErrRecordNotFound
	}
	var a model.ProviderAccount
	if err := r.scoped().WithContext(ctx).
		Where("provider_id = ? AND name = ?", providerID, name).
		First(&a).Error; err != nil {
		return nil, err
	}
	return &a, nil
}

// NamesByIDs resolves account ids to names for display (usage rows).
// Unknown ids are simply absent from the map.
func (r *ProviderAccountRepo) NamesByIDs(ctx context.Context, ids []int64) (map[int64]string, error) {
	out := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []struct {
		ID   int64
		Name string
	}
	if err := r.db.WithContext(ctx).Model(&model.ProviderAccount{}).
		Select("id, name").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.ID] = row.Name
	}
	return out, nil
}

func (r *ProviderAccountRepo) Create(ctx context.Context, a *model.ProviderAccount) error {
	normalizeJSONColumns(a)
	return r.db.WithContext(ctx).Create(a).Error
}

// Update saves every column of the account (zero values included), so callers
// operate on a freshly loaded row.
func (r *ProviderAccountRepo) Update(ctx context.Context, a *model.ProviderAccount) error {
	normalizeJSONColumns(a)
	return r.db.WithContext(ctx).Save(a).Error
}

// Delete soft-deletes one account. The caller renames it first (the
// (provider_id, name) unique key spans soft-deleted rows — same convention as
// ProviderHandler.Delete).
func (r *ProviderAccountRepo) Delete(ctx context.Context, providerID, id int64) error {
	return r.scoped().WithContext(ctx).
		Where("provider_id = ? AND id = ?", providerID, id).
		Delete(&model.ProviderAccount{}).Error
}

// SetCooldown persists runtime cooldown state (best-effort, written off the
// request path). until == nil clears it.
func (r *ProviderAccountRepo) SetCooldown(ctx context.Context, id int64, until *time.Time, reason, detail string) error {
	return r.scoped().WithContext(ctx).
		Where("id = ?", id).
		Updates(map[string]any{
			"cooldown_until":  until,
			"cooldown_reason": reason,
			"cooldown_detail": detail,
			"updated_at":      time.Now(),
		}).Error
}

// TouchLastUsed records the last time the account served a request.
func (r *ProviderAccountRepo) TouchLastUsed(ctx context.Context, id int64, at time.Time) error {
	return r.scoped().WithContext(ctx).
		Where("id = ?", id).
		Updates(map[string]any{"last_used_at": at}).Error
}
