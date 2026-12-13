package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// A key may carry its own in-flight cap. The write path stores it, refuses a
// negative one, and leaves it alone when an update does not mention it.
type concurrencyLimitEnv struct {
	h     *KeyHandler
	db    *gorm.DB
	stop  context.CancelFunc
	audit *service.AuditService
}

func newConcurrencyLimitEnv(t *testing.T) *concurrencyLimitEnv {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.AuditLog{}))
	auditCtx, stop := context.WithCancel(context.Background())
	audit := service.NewAuditService(repository.NewAuditLogRepo(db, dialecttest.SQLite()), auditCtx)
	t.Cleanup(func() { stop(); audit.Wait() })
	keySvc, _ := defaultKeyMocks()
	h := NewKeyHandler(keySvc, nil, nil, audit)
	return &concurrencyLimitEnv{h: h, db: db, stop: stop, audit: audit}
}

// auditNumber reads detail.section[field] from a decoded audit row.
func auditNumber(t *testing.T, row map[string]any, section, field string) float64 {
	t.Helper()
	value, ok := row["detail"].(map[string]any)[section].(map[string]any)[field].(float64)
	require.True(t, ok, "audit row %v lacks %s.%s", row["action"], section, field)
	return value
}

// trail returns the audit rows as action → detail, in order.
func (e *concurrencyLimitEnv) trail(t *testing.T) []map[string]any {
	t.Helper()
	e.stop()
	e.audit.Wait()
	var logs []model.AuditLog
	require.NoError(t, e.db.Order("id ASC").Find(&logs).Error)
	trail := make([]map[string]any, 0, len(logs))
	for _, l := range logs {
		var detail map[string]any
		require.NoError(t, json.Unmarshal(l.Detail, &detail), l.Detail)
		trail = append(trail, map[string]any{"action": l.Action, "status": l.Status, "detail": detail})
	}
	return trail
}

func TestKeyHandler_Create_StoresConcurrencyLimit(t *testing.T) {
	t.Parallel()
	env := newConcurrencyLimitEnv(t)
	keySvc, _ := defaultKeyMocks()
	var created *service.CreateKeyInput
	keySvc.createFn = func(_ context.Context, input *service.CreateKeyInput) (*service.CreateKeyResult, error) {
		created = input
		return &service.CreateKeyResult{APIKey: "cl-testkey", KeyPrefix: "cl-te"}, nil
	}
	h := NewKeyHandler(keySvc, nil, nil, env.audit)

	c, w := newTestContext(t, http.MethodPost, "/admin/api/keys", map[string]any{"name": "capped", "concurrency_limit": 5})
	setAdminContext(c, 1, 1, model.RoleAdmin)
	h.Create(c)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.NotNil(t, created)
	assert.Equal(t, 5, created.ConcurrencyLimit)

	c, w = newTestContext(t, http.MethodPost, "/admin/api/keys", map[string]any{"name": "capped", "concurrency_limit": -1})
	setAdminContext(c, 1, 1, model.RoleAdmin)
	h.Create(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, ErrInvalidRequest, filingErrorCode(t, w))

	trail := env.trail(t)
	require.Len(t, trail, 2)
	assert.Equal(t, float64(5), auditNumber(t, trail[0], "after", "concurrency_limit"))
	assert.Equal(t, "invalid_request", trail[1]["detail"].(map[string]any)["reason"])
	assert.Equal(t, "failure", trail[1]["status"])
}

func TestKeyHandler_Update_ConcurrencyLimit(t *testing.T) {
	t.Parallel()
	env := newConcurrencyLimitEnv(t)
	keySvc, _ := defaultKeyMocks()
	keyRow := &model.APIKey{ID: 99, Name: "capped", CreatedByID: testInt64Ptr(10), ConcurrencyLimit: 2}
	keySvc.getByIDFn = func(_ context.Context, _ int64, id int64) (*model.APIKey, error) {
		if id != 99 {
			return nil, repository.ErrKeyNotFound
		}
		return keyRow, nil
	}
	var saved *model.APIKey
	keySvc.updateFn = func(_ context.Context, key *model.APIKey) error {
		saved = key
		return nil
	}
	h := NewKeyHandler(keySvc, nil, nil, env.audit)
	update := func(body map[string]any) *int {
		saved = nil
		c, w := newTestContext(t, http.MethodPut, "/admin/api/keys/99", body)
		setAdminContext(c, 10, 2, model.RoleAdmin)
		setPathParams(c, gin.Params{{Key: "id", Value: "99"}})
		h.Update(c)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return &saved.ConcurrencyLimit
	}

	// An update that leaves the field out keeps the stored cap.
	assert.Equal(t, 2, *update(map[string]any{"tpm_limit": 1000}))
	// One that sets it applies it — 0 lifts the cap.
	assert.Equal(t, 7, *update(map[string]any{"concurrency_limit": 7}))
	assert.Equal(t, 0, *update(map[string]any{"concurrency_limit": 0}))

	c, w := newTestContext(t, http.MethodPut, "/admin/api/keys/99", map[string]any{"concurrency_limit": -3})
	setAdminContext(c, 10, 2, model.RoleAdmin)
	setPathParams(c, gin.Params{{Key: "id", Value: "99"}})
	h.Update(c)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, ErrInvalidRequest, filingErrorCode(t, w))

	trail := env.trail(t)
	require.Len(t, trail, 4)
	assert.Equal(t, float64(2), auditNumber(t, trail[1], "before", "concurrency_limit"))
	assert.Equal(t, float64(7), auditNumber(t, trail[1], "after", "concurrency_limit"))
	assert.Equal(t, "failure", trail[3]["status"])
}
