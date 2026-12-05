package repository

import (
	"context"
	"errors"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

var ErrKeyNotFound = errors.New("api key not found")

type APIKeyRepo struct {
	db *gorm.DB
}

func NewAPIKeyRepo(db *gorm.DB) *APIKeyRepo {
	return &APIKeyRepo{db: db}
}

func (r *APIKeyRepo) GetByHash(ctx context.Context, hash string) (*model.APIKey, error) {
	var key model.APIKey
	if err := r.db.WithContext(ctx).Where("key_hash = ? AND status = 1", hash).First(&key).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrKeyNotFound
		}
		return nil, err
	}
	return &key, nil
}

func (r *APIKeyRepo) Create(ctx context.Context, key *model.APIKey) error {
	return r.db.WithContext(ctx).Create(key).Error
}

func (r *APIKeyRepo) baseQuery(orgID int64) *gorm.DB {
	q := r.db.Model(&model.APIKey{})
	if orgID != 0 {
		q = q.Where("org_id = ?", orgID)
	}
	return q
}

func (r *APIKeyRepo) List(ctx context.Context, orgID int64) ([]model.APIKey, error) {
	var keys []model.APIKey
	err := r.baseQuery(orgID).WithContext(ctx).Order("created_at DESC").Find(&keys).Error
	return keys, err
}

func (r *APIKeyRepo) ListByTeam(ctx context.Context, teamID int64) ([]model.APIKey, error) {
	var keys []model.APIKey
	err := r.db.WithContext(ctx).Where("team_id = ?", teamID).Order("created_at DESC").Find(&keys).Error
	return keys, err
}

func (r *APIKeyRepo) ListByCreatorID(ctx context.Context, userID int64) ([]model.APIKey, error) {
	var keys []model.APIKey
	err := r.db.WithContext(ctx).Where("created_by_id = ?", userID).Order("created_at DESC").Find(&keys).Error
	return keys, err
}

func (r *APIKeyRepo) ListByCreatorIDScoped(ctx context.Context, orgID, userID int64) ([]model.APIKey, error) {
	var keys []model.APIKey
	err := r.baseQuery(orgID).WithContext(ctx).Where("created_by_id = ?", userID).Order("created_at DESC").Find(&keys).Error
	return keys, err
}

// DisableByCreatorID disables all active (status = 1) API keys created by
// creatorID within orgID (0 = all orgs) and returns the disabled rows so
// callers can invalidate auth caches and record audit details.
func (r *APIKeyRepo) DisableByCreatorID(ctx context.Context, orgID, creatorID int64) ([]model.APIKey, error) {
	var keys []model.APIKey
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		q := tx.Model(&model.APIKey{}).Where("created_by_id = ? AND status = 1", creatorID)
		if orgID != 0 {
			q = q.Where("org_id = ?", orgID)
		}
		if err := q.Find(&keys).Error; err != nil {
			return err
		}
		if len(keys) == 0 {
			return nil
		}
		ids := make([]int64, len(keys))
		for i := range keys {
			ids[i] = keys[i].ID
			keys[i].Status = 2
		}
		return tx.Model(&model.APIKey{}).Where("id IN ? AND status = 1", ids).Update("status", 2).Error
	})
	return keys, err
}

// OrphanedCreatorKeySummary names a user who can no longer exercise the keys
// they created — disabled, or deleted — with a count of those keys that are
// still active.
type OrphanedCreatorKeySummary struct {
	UserID      int64  `json:"user_id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Deleted     bool   `json:"deleted"`
	ActiveKeys  int64  `json:"active_keys"`
}

// ListActiveKeysOfInactiveCreators reports active API keys whose creator is
// disabled or soft-deleted. orgID 0 covers every org; otherwise only keys of
// that org are counted — the same scope DisableByCreatorID acts on, so a
// report never lists keys the caller could not then disable.
func (r *APIKeyRepo) ListActiveKeysOfInactiveCreators(ctx context.Context, orgID int64) ([]OrphanedCreatorKeySummary, error) {
	var rows []struct {
		ID          int64
		Username    string
		DisplayName string
		IsDeleted   int
		ActiveKeys  int64
	}
	q := r.db.WithContext(ctx).Table("api_keys AS k").
		Select("u.id, u.username, u.display_name, COUNT(*) AS active_keys, " +
			"CASE WHEN u.deleted_at IS NOT NULL THEN 1 ELSE 0 END AS is_deleted").
		Joins("JOIN users AS u ON u.id = k.created_by_id").
		Where("k.status = 1 AND k.deleted_at IS NULL").
		Where("u.status <> 1 OR u.deleted_at IS NOT NULL").
		Group("u.id").
		Order("u.id")
	if orgID != 0 {
		q = q.Where("k.org_id = ?", orgID)
	}
	if err := q.Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]OrphanedCreatorKeySummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, OrphanedCreatorKeySummary{
			UserID:      row.ID,
			Username:    row.Username,
			DisplayName: row.DisplayName,
			Deleted:     row.IsDeleted == 1,
			ActiveKeys:  row.ActiveKeys,
		})
	}
	return out, nil
}

// TransferOwnership reassigns the specified API keys within orgID (0 = all orgs)
// to newCreatorID/newCreatorName and optionally updates team_id (nil = keep
// existing team, *newTeamID == 0 = clear team, *newTeamID > 0 = assign team).
func (r *APIKeyRepo) TransferOwnership(ctx context.Context, orgID int64, keyIDs []int64, newCreatorID int64, newCreatorName string, newTeamID *int64) ([]model.APIKey, error) {
	if len(keyIDs) == 0 {
		return nil, nil
	}
	var keys []model.APIKey
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		q := tx.Model(&model.APIKey{}).Where("id IN ?", keyIDs)
		if orgID != 0 {
			q = q.Where("org_id = ?", orgID)
		}
		if err := q.Find(&keys).Error; err != nil {
			return err
		}
		if len(keys) == 0 {
			return nil
		}
		ids := make([]int64, len(keys))
		for i := range keys {
			ids[i] = keys[i].ID
		}
		updates := map[string]any{
			"created_by_id": newCreatorID,
			"created_by":    newCreatorName,
		}
		if newTeamID != nil {
			if *newTeamID == 0 {
				updates["team_id"] = nil
			} else {
				updates["team_id"] = *newTeamID
			}
		}
		if err := tx.Model(&model.APIKey{}).Where("id IN ?", ids).Updates(updates).Error; err != nil {
			return err
		}
		for i := range keys {
			uid := newCreatorID
			keys[i].CreatedByID = &uid
			keys[i].CreatedBy = newCreatorName
			if newTeamID != nil {
				if *newTeamID == 0 {
					keys[i].TeamID = nil
				} else {
					tid := *newTeamID
					keys[i].TeamID = &tid
				}
			}
		}
		return nil
	})
	return keys, err
}

func (r *APIKeyRepo) Update(ctx context.Context, key *model.APIKey) error {
	return r.db.WithContext(ctx).Save(key).Error
}

func (r *APIKeyRepo) Delete(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Delete(&model.APIKey{}, id).Error
}

func (r *APIKeyRepo) GetByID(ctx context.Context, orgID, id int64) (*model.APIKey, error) {
	var key model.APIKey
	if err := r.baseQuery(orgID).WithContext(ctx).First(&key, id).Error; err != nil {
		return nil, err
	}
	return &key, nil
}
