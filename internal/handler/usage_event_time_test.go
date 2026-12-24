package handler

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/crosslink/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An event's time is fixed when its id is, and the WAL line carries it. On
// a partitioned usage_logs the idempotency key is (event_id, created_at), so
// a replay has to write the created_at the first attempt wrote.
func TestSubmitUsageEntry_RecordsTheEventsTime(t *testing.T) {
	dir := t.TempDir()
	spool := NewUsageSpool(dir, 1<<20)
	t.Cleanup(spool.Close)
	SetUsageSpool(spool)
	t.Cleanup(func() { SetUsageSpool(nil) })
	oldWorkers := UsageWorkers
	UsageWorkers = nil
	t.Cleanup(func() { UsageWorkers = oldWorkers })

	before := time.Now()
	entry := &service.UsageEntry{RouteType: "openai"}
	submitUsageEntry(&captureLogger{}, entry)

	require.False(t, entry.EventTime.IsZero(), "the event was given no time of its own")
	assert.False(t, entry.EventTime.Before(before), "the event's time is earlier than its submission")
	assert.False(t, entry.EventTime.After(time.Now()), "the event's time is later than its submission")

	// What a replay reads back: the same event, the same time.
	data, err := os.ReadFile(spoolFile(dir))
	require.NoError(t, err)
	var line service.UsageEntry
	require.NoError(t, json.Unmarshal(bytes.SplitN(data, []byte{'\n'}, 2)[0], &line))
	assert.Equal(t, entry.EventID, line.EventID)
	assert.True(t, line.EventTime.Equal(entry.EventTime))
}
