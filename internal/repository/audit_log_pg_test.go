package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

// setupAuditPGDB hands out a throwaway database built by the real
// migrations/postgres chain; it is dropped when the test ends.
func setupAuditPGDB(t *testing.T) (*gorm.DB, dialect.Dialect) {
	t.Helper()
	p := dialecttest.PG(t)
	return p.DB, p.Dia
}

func TestAuditLogRepo_ILike(t *testing.T) {
	db, dia := setupAuditPGDB(t)

	repo := NewAuditLogRepo(db, dia)

	// Insert audit logs with mixed-case values
	now := time.Now()
	rows := []*model.AuditLog{
		{UserID: 1, Username: "TestUser", Action: "create", ResourceType: "key", ResourceID: "1", ResourceName: "TestResource", Status: "success", CreatedAt: now},
		{UserID: 2, Username: "admin", Action: "delete", ResourceType: "key", ResourceID: "2", ResourceName: "Production Key", Status: "success", CreatedAt: now},
		{UserID: 3, Username: "viewer", Action: "list", ResourceType: "key", ResourceID: "3", ResourceName: "OLD_KEY", Status: "success", CreatedAt: now},
	}
	require.NoError(t, repo.CreateBatch(context.Background(), rows))

	// Search for "test" — should match TestUser and TestResource (case-insensitive)
	logs, total, err := repo.List(context.Background(), AuditFilter{Q: "test"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total, "ILike search for 'test' should match 1 row")
	if len(logs) > 0 {
		assert.Equal(t, "TestUser", logs[0].Username)
	}

	// Search for "key" — should match Production Key and OLD_KEY
	_, total2, err := repo.List(context.Background(), AuditFilter{Q: "key"})
	require.NoError(t, err)
	assert.Equal(t, int64(2), total2, "ILike search for 'key' should match 2 rows")

	// Search for "OLD" — should match OLD_KEY
	logs3, total3, err := repo.List(context.Background(), AuditFilter{Q: "OLD"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total3, "ILike search for 'OLD' should match 1 row")
	if len(logs3) > 0 {
		assert.Equal(t, "OLD_KEY", logs3[0].ResourceName)
	}
}

func TestAuditLogRepo_DateRange(t *testing.T) {
	db, dia := setupAuditPGDB(t)

	repo := NewAuditLogRepo(db, dia)

	now := time.Now()
	rows := []*model.AuditLog{
		{UserID: 1, Username: "u1", Action: "create", ResourceType: "key", ResourceID: "1", ResourceName: "early", Status: "success", CreatedAt: now.AddDate(0, 0, -30)},
		{UserID: 2, Username: "u2", Action: "create", ResourceType: "key", ResourceID: "2", ResourceName: "mid", Status: "success", CreatedAt: now.AddDate(0, 0, -10)},
		{UserID: 3, Username: "u3", Action: "create", ResourceType: "key", ResourceID: "3", ResourceName: "recent", Status: "success", CreatedAt: now.AddDate(0, 0, -1)},
	}
	require.NoError(t, repo.CreateBatch(context.Background(), rows))

	// Only mid-range row (within last 15 days)
	startDate := now.AddDate(0, 0, -15).Format("2006-01-02")
	endDate := now.AddDate(0, 0, -5).Format("2006-01-02")
	logs, total, err := repo.List(context.Background(), AuditFilter{StartDate: startDate, EndDate: endDate})
	require.NoError(t, err)
	assert.Equal(t, int64(1), total, "date range should match 1 row")
	if len(logs) > 0 {
		assert.Equal(t, "mid", logs[0].ResourceName)
	}
}

func TestAuditLogRepo_DeleteBefore(t *testing.T) {
	db, dia := setupAuditPGDB(t)

	repo := NewAuditLogRepo(db, dia)

	now := time.Now()
	var rows []*model.AuditLog
	// Insert 5 old rows (30 days ago)
	for i := 0; i < 5; i++ {
		rows = append(rows, &model.AuditLog{
			UserID: 1, Username: "u", Action: "delete", ResourceType: "log", ResourceID: fmt.Sprintf("%d", i),
			ResourceName: "old", Status: "success", CreatedAt: now.AddDate(0, 0, -30),
		})
	}
	// Insert 2 recent rows
	for i := 0; i < 2; i++ {
		rows = append(rows, &model.AuditLog{
			UserID: 1, Username: "u", Action: "create", ResourceType: "log", ResourceID: fmt.Sprintf("r%d", i),
			ResourceName: "recent", Status: "success", CreatedAt: now,
		})
	}
	require.NoError(t, repo.CreateBatch(context.Background(), rows))

	// Delete rows older than 10 days
	cutoff := now.AddDate(0, 0, -10)
	deleted, err := repo.DeleteBefore(context.Background(), cutoff)
	require.NoError(t, err)
	assert.Equal(t, int64(5), deleted, "should delete 5 old rows")

	// Verify 2 recent rows remain
	var remaining int64
	db.Model(&model.AuditLog{}).Count(&remaining)
	assert.Equal(t, int64(2), remaining, "2 recent rows should remain")
}
