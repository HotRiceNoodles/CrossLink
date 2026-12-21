package repository

import (
	"context"
	"errors"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

var ErrOrgNotFound = errors.New("organization not found")

// DefaultOrgName names the organization start-up makes an account a member of
// when it belongs to no other (app.ensureDefaultOrganization) — every account
// was made one, at every start, until that was narrowed. To a rule asking
// where an account belongs, it is never "another organization".
const DefaultOrgName = "default"

type OrgRepo struct {
	db *gorm.DB
}

func NewOrgRepo(db *gorm.DB) *OrgRepo {
	return &OrgRepo{db: db}
}

func (r *OrgRepo) Create(ctx context.Context, org *model.Organization) error {
	return r.db.WithContext(ctx).Create(org).Error
}

func (r *OrgRepo) GetByID(ctx context.Context, id int64) (*model.Organization, error) {
	var org model.Organization
	if err := r.db.WithContext(ctx).First(&org, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrOrgNotFound
		}
		return nil, err
	}
	return &org, nil
}

func (r *OrgRepo) GetByName(ctx context.Context, name string) (*model.Organization, error) {
	var org model.Organization
	if err := r.db.WithContext(ctx).Where("name = ?", name).First(&org).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrOrgNotFound
		}
		return nil, err
	}
	return &org, nil
}

func (r *OrgRepo) Update(ctx context.Context, org *model.Organization) error {
	return r.db.WithContext(ctx).Save(org).Error
}

func (r *OrgRepo) Delete(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Delete(&model.Organization{}, id).Error
}

func (r *OrgRepo) List(ctx context.Context) ([]model.Organization, error) {
	var orgs []model.Organization
	err := r.db.WithContext(ctx).Order("created_at DESC").Find(&orgs).Error
	return orgs, err
}

func (r *OrgRepo) Count(ctx context.Context) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.Organization{}).Count(&count).Error
	return count, err
}

// Member operations

// AddMember puts a user in an organization. Removing a member is a soft delete, so
// the row stays and keeps holding the (org, user) slot under the unique index
// (000047): that row is restored, with the role this request gives, instead of
// running into the index. The same thing TeamRepo.AddMember does for teams.
// A restored row is a join again: its join is stamped anew — a row from before
// any stamp was written would otherwise go on showing year 1.
func (r *OrgRepo) AddMember(ctx context.Context, m *model.OrgMember) error {
	restored := r.db.WithContext(ctx).Unscoped().
		Model(&model.OrgMember{}).
		Where("org_id = ? AND user_id = ? AND deleted_at IS NOT NULL", m.OrgID, m.UserID).
		Updates(map[string]interface{}{
			"deleted_at": nil,
			"role":       m.Role,
			"joined_at":  time.Now().UTC(),
		})
	if restored.Error != nil {
		return restored.Error
	}
	if restored.RowsAffected > 0 {
		return nil
	}
	return r.db.WithContext(ctx).Create(m).Error
}

func (r *OrgRepo) RemoveMember(ctx context.Context, orgID, userID int64) error {
	return r.db.WithContext(ctx).
		Where("org_id = ? AND user_id = ?", orgID, userID).
		Delete(&model.OrgMember{}).Error
}

func (r *OrgRepo) GetMember(ctx context.Context, orgID, userID int64) (*model.OrgMember, error) {
	var m model.OrgMember
	err := r.db.WithContext(ctx).
		Where("org_id = ? AND user_id = ?", orgID, userID).
		First(&m).Error
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// GetMemberByUserID answers the organization an account belongs to — the one
// its requests run in. A membership of any organization but the default one is
// that answer; the default one is answered only when the account holds no
// other, since that is where an account that belongs to none is put. Of
// several, the oldest.
func (r *OrgRepo) GetMemberByUserID(ctx context.Context, userID int64) (*model.OrgMember, error) {
	var m model.OrgMember
	err := r.db.WithContext(ctx).
		Where("user_id = ? AND org_id NOT IN (?)", userID,
			r.db.WithContext(ctx).Model(&model.Organization{}).Select("id").Where("name = ?", DefaultOrgName)).
		First(&m).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = r.db.WithContext(ctx).Where("user_id = ?", userID).First(&m).Error
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func (r *OrgRepo) ListMembers(ctx context.Context, orgID int64) ([]model.OrgMember, error) {
	var members []model.OrgMember
	err := r.db.WithContext(ctx).
		Where("org_id = ?", orgID).
		Order("joined_at ASC").
		Find(&members).Error
	return members, err
}

func (r *OrgRepo) UpdateMemberRole(ctx context.Context, orgID, userID int64, role string) error {
	return r.db.WithContext(ctx).Model(&model.OrgMember{}).
		Where("org_id = ? AND user_id = ?", orgID, userID).
		Update("role", role).Error
}
