package repository

import (
	"testing"
	"time"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On the schema the migrations build — a usage_logs partitioned by month,
// whose unique index is (event_id, created_at) — writing an event again is a
// no-op as long as it carries the time it was first written with; the same
// event id with another time is another row, which is why an event's time
// is fixed when the event is minted. Plain usage_logs tables, where the
// unique index is on event_id alone, get the same statements.
// Not parallel: dialecttest.PG moves the working directory.
func TestUsageLogRepo_ReplayOnThePartitionedTable(t *testing.T) {
	db := dialecttest.PG(t).DB
	repo := NewUsageLogRepo(db)
	ctx := t.Context()
	at := time.Date(2026, time.December, 23, 12, 0, 0, 123456000, time.UTC)
	row := func(createdAt time.Time) *model.UsageLog {
		id := uuid.NewString()
		return &model.UsageLog{
			RequestID: "req-" + id, RouteType: "openai", ModelRequested: "m", ModelUsed: "m",
			StatusCode: 200, EventID: &id, CreatedAt: createdAt,
		}
	}
	count := func() int64 {
		var n int64
		require.NoError(t, db.Raw("SELECT count(*) FROM usage_logs").Scan(&n).Error)
		return n
	}

	// Once, then again as a replay writes it: the same event, the same time.
	first := row(at)
	require.NoError(t, repo.Create(ctx, first))
	replay := *first
	replay.ID = 0
	require.NoError(t, repo.Create(ctx, &replay))
	assert.EqualValues(t, 1, count())

	// In a batch too, next to a new event.
	second, third := row(at.Add(time.Second)), row(at.Add(2*time.Second))
	again := *first
	again.ID = 0
	require.NoError(t, repo.CreateBatch(ctx, []*model.UsageLog{&again, second, third}))
	assert.EqualValues(t, 3, count())

	// StoredEventIDs is for events that carry no time of their own.
	stored, err := repo.StoredEventIDs(ctx, []string{*first.EventID, *third.EventID, "never-written"})
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{*first.EventID: true, *third.EventID: true}, stored)
	stored, err = repo.StoredEventIDs(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, stored)
}
