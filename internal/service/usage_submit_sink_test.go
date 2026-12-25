package service

import (
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A billing row that settles with no request around — a finished video task,
// an executed batch file — takes the durable path when the app installed
// one, and is written straight to the database otherwise (as it always was
// in tests, and nowhere else).
func TestUsageService_SubmitTakesTheDurableSink(t *testing.T) {
	t.Parallel()
	entry := func() *UsageEntry {
		return &UsageEntry{RouteType: "video", ModelUsed: "m", StatusCode: 200, PrecomputedCost: 0.5}
	}
	db := setupUsageTestDB(t)
	svc := NewUsageService(repository.NewUsageLogRepo(db))
	rows := func() int64 {
		var n int64
		require.NoError(t, db.Model(&model.UsageLog{}).Count(&n).Error)
		return n
	}

	svc.Submit(entry())
	require.Equal(t, int64(1), rows(), "with no sink installed the row is written to the database")

	var handed []*UsageEntry
	svc.SetDurableSink(func(e *UsageEntry) { handed = append(handed, e) })
	svc.Submit(entry())
	assert.Len(t, handed, 1, "the row is handed to the durable path")
	assert.Equal(t, "video", handed[0].RouteType)
	assert.Equal(t, int64(1), rows(), "and is not written to the database a second time")
}
