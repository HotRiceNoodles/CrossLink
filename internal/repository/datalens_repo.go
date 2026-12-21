package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

var (
	ErrReportNotFound   = errors.New("report not found")
	ErrScheduleNotFound = errors.New("schedule not found")
	ErrVersionConflict  = errors.New("report version conflict")
)

type DataLensRepository struct {
	db *gorm.DB
}

func NewDataLensRepository(db *gorm.DB) *DataLensRepository {
	return &DataLensRepository{db: db}
}

// --- Report methods ---

// ListReports returns paginated reports for an org/user.
func (r *DataLensRepository) ListReports(ctx context.Context, orgID int64, userID int64, scope string, page, pageSize int) ([]model.DataLensReport, int64, error) {
	q := r.db.WithContext(ctx).Model(&model.DataLensReport{}).Where("org_id = ?", orgID)
	if scope == "private" {
		q = q.Where("user_id = ?", userID)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var reports []model.DataLensReport
	err := q.Order("created_at DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&reports).Error
	return reports, total, err
}

func (r *DataLensRepository) GetReport(ctx context.Context, id int64) (*model.DataLensReport, error) {
	var report model.DataLensReport
	if err := r.db.WithContext(ctx).First(&report, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrReportNotFound
		}
		return nil, err
	}
	return &report, nil
}

func (r *DataLensRepository) CreateReport(ctx context.Context, report *model.DataLensReport) error {
	return r.db.WithContext(ctx).Create(report).Error
}

func (r *DataLensRepository) UpdateReport(ctx context.Context, report *model.DataLensReport, expectedVersion int) error {
	result := r.db.WithContext(ctx).
		Model(&model.DataLensReport{}).
		Where("id = ? AND version = ?", report.ID, expectedVersion).
		Updates(map[string]interface{}{
			"name":        report.Name,
			"description": report.Description,
			"type":        report.Type,
			"template_id": report.TemplateID,
			"scope":       report.Scope,
			"config":      report.Config,
			"is_pinned":   report.IsPinned,
			"version":     expectedVersion + 1,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrVersionConflict
	}
	return nil
}

func (r *DataLensRepository) DeleteReport(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Delete(&model.DataLensReport{}, id).Error
}

func (r *DataLensRepository) DuplicateReport(ctx context.Context, id int64, newName string, userID int64) (*model.DataLensReport, error) {
	src, err := r.GetReport(ctx, id)
	if err != nil {
		return nil, err
	}
	dup := &model.DataLensReport{
		OrgID:       src.OrgID,
		UserID:      userID,
		Name:        newName,
		Description: src.Description,
		Type:        src.Type,
		TemplateID:  src.TemplateID,
		Scope:       src.Scope,
		Config:      src.Config,
	}
	if err := r.CreateReport(ctx, dup); err != nil {
		return nil, fmt.Errorf("duplicate report: %w", err)
	}
	return dup, nil
}

func (r *DataLensRepository) CountReportsByUser(ctx context.Context, orgID, userID int64) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.DataLensReport{}).
		Where("org_id = ? AND user_id = ?", orgID, userID).
		Count(&count).Error
	return count, err
}

// --- Schedule methods ---

func (r *DataLensRepository) ListSchedules(ctx context.Context, orgID int64, page, pageSize int) ([]model.DataLensSchedule, int64, error) {
	q := r.db.WithContext(ctx).Model(&model.DataLensSchedule{}).Where("org_id = ?", orgID)

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var schedules []model.DataLensSchedule
	err := q.Order("created_at DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&schedules).Error
	return schedules, total, err
}

func (r *DataLensRepository) GetSchedule(ctx context.Context, id int64) (*model.DataLensSchedule, error) {
	var sched model.DataLensSchedule
	if err := r.db.WithContext(ctx).First(&sched, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrScheduleNotFound
		}
		return nil, err
	}
	return &sched, nil
}

func (r *DataLensRepository) CreateSchedule(ctx context.Context, sched *model.DataLensSchedule) error {
	return CreateKeepingFalse(r.db.WithContext(ctx), sched, "enabled")
}

func (r *DataLensRepository) UpdateSchedule(ctx context.Context, sched *model.DataLensSchedule) error {
	return r.db.WithContext(ctx).Save(sched).Error
}

// StartSchedule gives an enabled schedule that has no next_run_at its first one
// without delivering anything. The IS NULL guard lets only one replica win when
// several start together against an older database.
func (r *DataLensRepository) StartSchedule(ctx context.Context, id int64, next time.Time) (bool, error) {
	now := time.Now().UTC()
	res := r.db.WithContext(ctx).Model(&model.DataLensSchedule{}).
		Where("id = ? AND enabled = ? AND next_run_at IS NULL AND deleted_at IS NULL", id, true).
		Updates(map[string]any{"next_run_at": next, "updated_at": now})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// ClaimDueSchedule moves an enabled schedule's next_run_at from expected to next
// before delivery so two replicas ticking at the same minute cannot deliver the
// same run twice: only the conditional UPDATE that matches expected wins.
func (r *DataLensRepository) ClaimDueSchedule(ctx context.Context, id int64, expected, next time.Time) (bool, error) {
	now := time.Now().UTC()
	res := r.db.WithContext(ctx).Model(&model.DataLensSchedule{}).
		Where("id = ? AND enabled = ? AND next_run_at = ? AND deleted_at IS NULL", id, true, expected).
		Updates(map[string]any{"next_run_at": next, "updated_at": now})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// MarkScheduleRun records last_run_at without touching next_run_at or other
// fields: next_run_at was already advanced by ClaimDueSchedule, and an admin
// edit made while delivery was in flight must not be overwritten by a stale row.
func (r *DataLensRepository) MarkScheduleRun(ctx context.Context, id int64, ranAt time.Time) error {
	return r.db.WithContext(ctx).Model(&model.DataLensSchedule{}).
		Where("id = ? AND deleted_at IS NULL", id).
		Updates(map[string]any{"last_run_at": ranAt, "updated_at": time.Now().UTC()}).Error
}

func (r *DataLensRepository) DeleteSchedule(ctx context.Context, id int64) error {
	return r.db.WithContext(ctx).Delete(&model.DataLensSchedule{}, id).Error
}

// ListPendingSchedules returns the schedules the scheduler has to look at
// before the given time: those that are due, and those that have no run time
// yet — made without one, they are given their first when the scheduler
// takes them.
func (r *DataLensRepository) ListPendingSchedules(ctx context.Context, before time.Time) ([]model.DataLensSchedule, error) {
	var schedules []model.DataLensSchedule
	err := r.db.WithContext(ctx).
		Where("enabled = ? AND (next_run_at IS NULL OR next_run_at <= ?) AND deleted_at IS NULL", true, before).
		Find(&schedules).Error
	return schedules, err
}

// --- Schedule delivery history ---

// ScheduleDeliveryKeep is how many delivery attempts are kept per schedule.
const ScheduleDeliveryKeep = 50

// RecordScheduleDelivery stores one delivery attempt and drops the oldest
// ones of its schedule beyond ScheduleDeliveryKeep.
func (r *DataLensRepository) RecordScheduleDelivery(ctx context.Context, delivery *model.DataLensScheduleDelivery) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(delivery).Error; err != nil {
			return err
		}
		kept := tx.Model(&model.DataLensScheduleDelivery{}).
			Select("id").Where("schedule_id = ?", delivery.ScheduleID).
			Order("id DESC").Limit(ScheduleDeliveryKeep)
		return tx.Where("schedule_id = ? AND id NOT IN (?)", delivery.ScheduleID, kept).
			Delete(&model.DataLensScheduleDelivery{}).Error
	})
}

// ListScheduleDeliveries returns a schedule's kept delivery attempts, newest
// first.
func (r *DataLensRepository) ListScheduleDeliveries(ctx context.Context, scheduleID int64, limit int) ([]model.DataLensScheduleDelivery, error) {
	var deliveries []model.DataLensScheduleDelivery
	err := r.db.WithContext(ctx).
		Where("schedule_id = ?", scheduleID).
		Order("id DESC").Limit(limit).
		Find(&deliveries).Error
	return deliveries, err
}

// LatestScheduleDeliveries returns the newest delivery attempt of each of the
// schedules; a schedule that never attempted one is absent from the map.
func (r *DataLensRepository) LatestScheduleDeliveries(ctx context.Context, scheduleIDs []int64) (map[int64]model.DataLensScheduleDelivery, error) {
	latest := map[int64]model.DataLensScheduleDelivery{}
	if len(scheduleIDs) == 0 {
		return latest, nil
	}
	newest := r.db.Model(&model.DataLensScheduleDelivery{}).
		Select("MAX(id)").Where("schedule_id IN ?", scheduleIDs).Group("schedule_id")
	var deliveries []model.DataLensScheduleDelivery
	if err := r.db.WithContext(ctx).Where("id IN (?)", newest).Find(&deliveries).Error; err != nil {
		return nil, err
	}
	for _, d := range deliveries {
		latest[d.ScheduleID] = d
	}
	return latest, nil
}
