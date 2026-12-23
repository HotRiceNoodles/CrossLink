package repository

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

var ErrAlertNotFound = errors.New("alert not found")

// budgetAlertCacheTTL is how long one target's alerts answer from this
// process's cache.
const budgetAlertCacheTTL = 30 * time.Second

// budgetAlertCacheCap bounds the cache: one entry per budget target that saw
// traffic in the last TTL. Past it everything is dropped and read again on
// demand.
const budgetAlertCacheCap = 10000

type budgetAlertTarget struct {
	scope    string
	targetID int64
}

type budgetAlertCacheEntry struct {
	alerts    []model.BudgetAlert
	expiresAt time.Time
}

type BudgetAlertRepo struct {
	db *gorm.DB

	// cached holds the last ListByTarget answers. The gateway asks for a
	// target's alerts after every settled request of a budgeted key, team,
	// project or org — one query per scope per request, for rows that change
	// only from the admin API and from a firing. A target with no alert is
	// cached as an empty answer. alertTTL is budgetAlertCacheTTL (a field so
	// a test can shorten it on its own repo).
	mu         sync.Mutex
	cached     map[budgetAlertTarget]budgetAlertCacheEntry
	generation uint64
	alertTTL   time.Duration
}

func NewBudgetAlertRepo(db *gorm.DB) *BudgetAlertRepo {
	return &BudgetAlertRepo{
		db:       db,
		cached:   make(map[budgetAlertTarget]budgetAlertCacheEntry),
		alertTTL: budgetAlertCacheTTL,
	}
}

func (r *BudgetAlertRepo) Create(ctx context.Context, alert *model.BudgetAlert) error {
	defer r.dropAlertCache()
	return r.db.WithContext(ctx).Create(alert).Error
}

// ListByTarget returns the alerts watching one budget target. org_id on a
// team, key or project alert is attribution, not a target, so the
// organization scope matches rows that carry only an org_id.
//
// The answer comes from this process's cache for up to alertTTL. A write
// made through this repo is seen at once (every write drops the cache); a
// write made anywhere else — the admin API on another instance, or through
// another repo object — is seen within alertTTL.
func (r *BudgetAlertRepo) ListByTarget(ctx context.Context, scope string, targetID int64) ([]model.BudgetAlert, error) {
	target := budgetAlertTarget{scope: scope, targetID: targetID}
	r.mu.Lock()
	generation := r.generation
	cached, ok := r.cached[target]
	r.mu.Unlock()
	if ok && time.Now().Before(cached.expiresAt) {
		return cached.alerts, nil
	}

	var alerts []model.BudgetAlert
	q := r.db.WithContext(ctx)
	switch scope {
	case "project":
		q = q.Where("project_id = ?", targetID)
	case "team":
		q = q.Where("team_id = ?", targetID)
	case "org":
		q = q.Where("org_id = ? AND team_id IS NULL AND key_id IS NULL AND project_id IS NULL", targetID)
	default:
		q = q.Where("key_id = ?", targetID)
	}
	if err := q.Find(&alerts).Error; err != nil {
		return alerts, err
	}

	// A write that landed while this query ran dropped the cache: what was
	// read may predate it, so keep it out of the cache.
	r.mu.Lock()
	if r.generation == generation {
		if len(r.cached) >= budgetAlertCacheCap {
			r.cached = make(map[budgetAlertTarget]budgetAlertCacheEntry)
		}
		r.cached[target] = budgetAlertCacheEntry{alerts: alerts, expiresAt: time.Now().Add(r.alertTTL)}
	}
	r.mu.Unlock()
	return alerts, nil
}

// dropAlertCache forgets every cached answer.
func (r *BudgetAlertRepo) dropAlertCache() {
	r.mu.Lock()
	r.cached = make(map[budgetAlertTarget]budgetAlertCacheEntry)
	r.generation++
	r.mu.Unlock()
}

func (r *BudgetAlertRepo) List(ctx context.Context) ([]model.BudgetAlert, error) {
	var alerts []model.BudgetAlert
	err := r.db.WithContext(ctx).Order("id DESC").Find(&alerts).Error
	return alerts, err
}

func (r *BudgetAlertRepo) Delete(ctx context.Context, id int64) error {
	defer r.dropAlertCache()
	return r.db.WithContext(ctx).Delete(&model.BudgetAlert{}, id).Error
}

// MarkTriggered records a firing. It drops the cache too: the next check
// must read the new last_triggered_at, or every request of the next few
// seconds would fire the same alert again.
func (r *BudgetAlertRepo) MarkTriggered(ctx context.Context, id int64) error {
	defer r.dropAlertCache()
	return r.db.WithContext(ctx).Model(&model.BudgetAlert{}).Where("id = ?", id).
		Update("last_triggered_at", time.Now()).Error
}

// Update saves the whole row (the update endpoint rewrites threshold and
// channels together).
func (r *BudgetAlertRepo) Update(ctx context.Context, alert *model.BudgetAlert) error {
	defer r.dropAlertCache()
	return r.db.WithContext(ctx).Save(alert).Error
}

func (r *BudgetAlertRepo) GetByID(ctx context.Context, id int64) (*model.BudgetAlert, error) {
	var alert model.BudgetAlert
	if err := r.db.WithContext(ctx).First(&alert, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrAlertNotFound
		}
		return nil, err
	}
	return &alert, nil
}
