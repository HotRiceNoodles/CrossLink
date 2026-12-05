package service

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/dialect"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openAuditTestDB(t *testing.T) (*gorm.DB, *repository.AuditLogRepo) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.AuditLog{}))
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	return db, repository.NewAuditLogRepo(db, dialect.NewSQLiteDialect(dialect.DBConfig{}))
}

func TestAuditService_ChannelFullFallsBackToSyncWrite(t *testing.T) {
	t.Parallel()
	db, repo := openAuditTestDB(t)

	// Saturated 1-slot channel with no background consumer forces default branch.
	s := &AuditService{
		repo: repo,
		ch:   make(chan *model.AuditLog, 1),
		done: make(chan struct{}),
	}
	s.ch <- &model.AuditLog{Action: "filler", ResourceType: "test"}

	s.Log(&model.AuditLog{
		Action:       "guardrail:copy",
		ResourceType: "guardrail",
		ResourceID:   "42",
		Status:       "success",
	})

	var rows []model.AuditLog
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "guardrail:copy", rows[0].Action)
	assert.Equal(t, "42", rows[0].ResourceID)
}

func TestAuditService_ShutdownDrainsAndFlushes(t *testing.T) {
	t.Parallel()
	db, repo := openAuditTestDB(t)

	ctx, cancel := context.WithCancel(context.Background())
	s := NewAuditService(repo, ctx)
	// More than two full batches, so the drain has to loop over batches.
	const queued = 120
	for i := 0; i < queued; i++ {
		s.Log(&model.AuditLog{Action: "security_profile:create", ResourceType: "security_profile", ResourceID: strconv.Itoa(i), Status: "success"})
	}
	// Let the consumer dequeue everything first, so the tail (the last partial
	// batch) sits in its in-flight buffer rather than the channel — the state a
	// shutdown most often interrupts.
	require.Eventually(t, func() bool { return len(s.ch) == 0 }, 5*time.Second, time.Millisecond)

	cancel()
	s.Wait()

	var count int64
	require.NoError(t, db.Model(&model.AuditLog{}).Count(&count).Error)
	assert.Equal(t, int64(queued), count, "a healthy store gets every buffered entry at shutdown")
}

// Entries already dequeued into the consumer's batch — fewer than a full batch,
// so no flush has run yet — must be written at shutdown, not just what is still
// sitting in the channel.
func TestAuditService_DrainFlushesDequeuedButUnflushedEntries(t *testing.T) {
	t.Parallel()
	db, repo := openAuditTestDB(t)
	s := &AuditService{repo: repo, ch: make(chan *model.AuditLog, 10), done: make(chan struct{})}

	pending := make([]*model.AuditLog, 0, auditBatchSize)
	for i := 0; i < 7; i++ {
		pending = append(pending, &model.AuditLog{Action: "user:delete", ResourceType: "user"})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // shutdown: the lifecycle context is already done

	s.drain(ctx, &pending)
	assert.Empty(t, pending)
	assert.Empty(t, s.ch)

	var count int64
	require.NoError(t, db.Model(&model.AuditLog{}).Count(&count).Error)
	assert.Equal(t, int64(7), count)
}

// When the store is gone at shutdown, the first failed batch ends the drain:
// a bounded exit matters more than retrying batches that cannot land.
func TestAuditService_ShutdownDrainStopsAtFirstFailedBatch(t *testing.T) {
	t.Parallel()
	db, repo := openAuditTestDB(t)

	var attempts atomic.Int32
	require.NoError(t, db.Callback().Create().Before("gorm:create").
		Register("test:count_audit_batch_writes", func(*gorm.DB) { attempts.Add(1) }))
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close()) // the store leaves before the process does

	s := &AuditService{repo: repo, ch: make(chan *model.AuditLog, 200), done: make(chan struct{})}
	// One full batch already dequeued, plus 70 still queued behind it.
	pending := make([]*model.AuditLog, 0, auditBatchSize)
	for i := 0; i < auditBatchSize; i++ {
		pending = append(pending, &model.AuditLog{Action: "user:update", ResourceType: "user"})
	}
	for i := 0; i < 70; i++ {
		s.ch <- &model.AuditLog{Action: "user:update", ResourceType: "user"}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // shutdown: the lifecycle context is already done

	s.drain(ctx, &pending)
	s.retryWg.Wait()

	assert.Equal(t, int32(1), attempts.Load(), "one failed batch ends the drain")
	assert.Empty(t, s.ch, "the rest of the queue is abandoned, not attempted")
}
