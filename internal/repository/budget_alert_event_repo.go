package repository

import (
	"context"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

// BudgetAlertEventRepo reads and writes budget_alert_events: one row per
// firing of a budget alert, with the numbers at that moment and how each
// channel fared. Rows are kept after the rule is deleted (alert_id is not a
// foreign key on purpose), so this repo never joins budget_alerts.
type BudgetAlertEventRepo struct {
	db *gorm.DB
}

func NewBudgetAlertEventRepo(db *gorm.DB) *BudgetAlertEventRepo {
	return &BudgetAlertEventRepo{db: db}
}

func (r *BudgetAlertEventRepo) CreateEvent(ctx context.Context, ev *model.BudgetAlertEvent) error {
	return r.db.WithContext(ctx).Create(ev).Error
}

// BudgetAlertEventFilter narrows ListEvents. OrgAll reads every
// organization; with OrgAll false, OrgID > 0 pins one organization and
// OrgID == 0 reads only the rows without one (alerts a platform session
// created outside any organization).
type BudgetAlertEventFilter struct {
	Scope    string
	TargetID int64
	AlertID  int64
	Status   string
	Level    string
	OrgAll   bool
	OrgID    int64
	From     *time.Time
	To       *time.Time
	Page     int
	PageSize int
}

func (f *BudgetAlertEventFilter) apply(q *gorm.DB) *gorm.DB {
	if f.Scope != "" {
		q = q.Where("scope = ?", f.Scope)
	}
	if f.TargetID > 0 {
		q = q.Where("target_id = ?", f.TargetID)
	}
	if f.AlertID > 0 {
		q = q.Where("alert_id = ?", f.AlertID)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.Level != "" {
		q = q.Where("level = ?", f.Level)
	}
	if !f.OrgAll {
		if f.OrgID > 0 {
			q = q.Where("org_id = ?", f.OrgID)
		} else {
			q = q.Where("org_id IS NULL")
		}
	}
	if f.From != nil {
		q = q.Where("created_at >= ?", *f.From)
	}
	if f.To != nil {
		q = q.Where("created_at <= ?", *f.To)
	}
	return q
}

// ListEvents pages the events, newest first (id as the tie-break for rows
// written in the same instant). Page defaults to 1, PageSize to 20 (max 100).
func (r *BudgetAlertEventRepo) ListEvents(ctx context.Context, f BudgetAlertEventFilter) ([]model.BudgetAlertEvent, int64, error) {
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize < 1 || f.PageSize > 100 {
		f.PageSize = 20
	}
	var total int64
	if err := f.apply(r.db.WithContext(ctx).Model(&model.BudgetAlertEvent{})).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var events []model.BudgetAlertEvent
	err := f.apply(r.db.WithContext(ctx).Model(&model.BudgetAlertEvent{})).
		Order("created_at DESC").Order("id DESC").
		Offset((f.Page - 1) * f.PageSize).Limit(f.PageSize).
		Find(&events).Error
	return events, total, err
}

// LastEventsByAlert returns the most recent event per alert id. A window
// function keeps it one query for the whole page (used to decorate the alert
// list); ids with no events are simply absent from the map.
func (r *BudgetAlertEventRepo) LastEventsByAlert(ctx context.Context, ids []int64) (map[int64]model.BudgetAlertEvent, error) {
	out := map[int64]model.BudgetAlertEvent{}
	if len(ids) == 0 {
		return out, nil
	}
	var events []model.BudgetAlertEvent
	q := `SELECT * FROM (
	SELECT budget_alert_events.*, ROW_NUMBER() OVER (
		PARTITION BY alert_id ORDER BY created_at DESC, id DESC
	) AS rn
	FROM budget_alert_events
	WHERE alert_id IN ?
) ranked WHERE rn = 1`
	if err := r.db.WithContext(ctx).Raw(q, ids).Scan(&events).Error; err != nil {
		return nil, err
	}
	for _, ev := range events {
		out[ev.AlertID] = ev
	}
	return out, nil
}
