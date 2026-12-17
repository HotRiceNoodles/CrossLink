package repository

import (
	"context"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

// ProviderCredentialRepo writes the side of a rotation the gateway itself
// observes (migration 000140): that the previous key had to serve because the
// upstream refused the new one. The rotation — putting the new key in and
// parking the old one — is an admin operation and lives with the admin
// handlers.
type ProviderCredentialRepo struct {
	db *gorm.DB
}

func NewProviderCredentialRepo(db *gorm.DB) *ProviderCredentialRepo {
	return &ProviderCredentialRepo{db: db}
}

// StampPrevKeyUsed records at on the credential: the account's when
// accountID > 0, the provider's own key otherwise. A row that no longer has a
// previous key is left alone — the stamp would outlive the rotation it
// described.
func (r *ProviderCredentialRepo) StampPrevKeyUsed(ctx context.Context, providerID, accountID int64, at time.Time) error {
	db := r.db.WithContext(ctx)
	if accountID > 0 {
		return db.Model(&model.ProviderAccount{}).
			Where("id = ? AND provider_id = ? AND prev_api_key <> ''", accountID, providerID).
			Update("prev_key_used_at", at).Error
	}
	return db.Model(&model.Provider{}).
		Where("id = ? AND prev_api_key <> ''", providerID).
		Update("prev_key_used_at", at).Error
}

// ReminderStamp is one credential plus the reasons to mark as reminded at
// At: the account's when AccountID > 0, the provider's own key otherwise.
type ReminderStamp struct {
	ProviderID int64
	AccountID  int64
	Expiry     bool
	Rotation   bool
	Rejected   bool
	At         time.Time
}

// MarkReminded records that the given reasons were reminded for each stamp's
// credential. One UPDATE per credential, only the named columns.
func (r *ProviderCredentialRepo) MarkReminded(ctx context.Context, stamps []ReminderStamp) error {
	for _, s := range stamps {
		updates := map[string]any{}
		if s.Expiry {
			updates["expiry_reminded_at"] = s.At
		}
		if s.Rotation {
			updates["rotation_reminded_at"] = s.At
		}
		if s.Rejected {
			updates["rejected_reminded_at"] = s.At
		}
		if len(updates) == 0 {
			continue
		}
		db := r.db.WithContext(ctx)
		var err error
		if s.AccountID > 0 {
			err = db.Model(&model.ProviderAccount{}).
				Where("id = ? AND provider_id = ?", s.AccountID, s.ProviderID).
				Updates(updates).Error
		} else {
			err = db.Model(&model.Provider{}).
				Where("id = ?", s.ProviderID).
				Updates(updates).Error
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// PurgeExpiredPrevKeys drops the parked previous key of every credential whose
// grace window has closed, and reports how many providers and accounts it
// touched. prev_key_used_at stays: it is the evidence that the new key was
// refused, kept until the next rotation.
func (r *ProviderCredentialRepo) PurgeExpiredPrevKeys(ctx context.Context, now time.Time) (providers, accounts int64, err error) {
	db := r.db.WithContext(ctx)
	clear := map[string]any{"prev_api_key": "", "prev_key_until": nil}
	providersRes := db.Model(&model.Provider{}).
		Where("prev_api_key <> '' AND prev_key_until IS NOT NULL AND prev_key_until < ?", now).
		Updates(clear)
	if providersRes.Error != nil {
		return 0, 0, providersRes.Error
	}
	accountsRes := db.Model(&model.ProviderAccount{}).
		Where("prev_api_key <> '' AND prev_key_until IS NOT NULL AND prev_key_until < ?", now).
		Updates(clear)
	if accountsRes.Error != nil {
		return providersRes.RowsAffected, 0, accountsRes.Error
	}
	return providersRes.RowsAffected, accountsRes.RowsAffected, nil
}
