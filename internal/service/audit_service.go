package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"gorm.io/datatypes"
)

const auditChannelSize = 4096
const auditBatchSize = 50
const auditFlushInterval = 2 * time.Second
const auditSyncFallbackTimeout = 2 * time.Second

type AuditService struct {
	repo    *repository.AuditLogRepo
	ch      chan *model.AuditLog
	done    chan struct{}
	retryWg sync.WaitGroup
	// Per-batch write timeout and the pause before the single retry. Zero
	// means the default; tests shorten them to exercise the shutdown path.
	flushTimeout time.Duration
	retryDelay   time.Duration
}

func (s *AuditService) writeTimeout() time.Duration {
	if s.flushTimeout > 0 {
		return s.flushTimeout
	}
	return 5 * time.Second
}

func (s *AuditService) pauseBeforeRetry() time.Duration {
	if s.retryDelay > 0 {
		return s.retryDelay
	}
	return time.Second
}

func NewAuditService(repo *repository.AuditLogRepo, ctx context.Context) *AuditService {
	s := &AuditService{
		repo: repo,
		ch:   make(chan *model.AuditLog, auditChannelSize),
		done: make(chan struct{}),
	}
	go s.run(ctx)
	return s
}

func (s *AuditService) Wait() {
	<-s.done
}

var auditEventsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "cl_audit_events_total",
}, []string{"action", "resource_type"})

var auditDroppedTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "cl_audit_events_dropped_total",
}, []string{"action", "resource_type"})

func (s *AuditService) Log(entry *model.AuditLog) {
	if entry.CreatedAt.IsZero() {
		// Audit rows are stored in UTC; on SQLite they are compared as text,
		// so a row left to GORM's time.Now() would land in the process zone.
		entry.CreatedAt = time.Now().UTC()
	}
	select {
	case s.ch <- entry:
		auditEventsTotal.WithLabelValues(entry.Action, entry.ResourceType).Inc()
	default:
		// Channel saturated: fall back to a bounded synchronous write so compliance
		// audit records are not silently dropped under burst load.
		if s.repo != nil {
			syncCtx, cancel := context.WithTimeout(context.Background(), auditSyncFallbackTimeout)
			err := s.repo.CreateBatch(syncCtx, []*model.AuditLog{entry})
			cancel()
			if err == nil {
				auditEventsTotal.WithLabelValues(entry.Action, entry.ResourceType).Inc()
				slog.Warn("audit log channel full, persisted entry via sync fallback", "action", entry.Action, "resource_type", entry.ResourceType)
				return
			}
			slog.Error("audit log sync fallback failed, dropping entry", "action", entry.Action, "resource_type", entry.ResourceType, "error", err)
		} else {
			slog.Warn("audit log channel full, dropping entry", "action", entry.Action, "resource_type", entry.ResourceType)
		}
		auditDroppedTotal.WithLabelValues(entry.Action, entry.ResourceType).Inc()
	}
}

func (s *AuditService) logFromContext(c *gin.Context, action, resourceType, resourceID, resourceName string, detail datatypes.JSON, status string) {
	userID, _ := c.Get("user_id")
	username, _ := c.Get("username")
	entry := &model.AuditLog{
		UserID:       auditInt64(userID),
		Username:     toString(username),
		Action:       action,
		ResourceType: resourceType,
		ResourceID:   resourceID,
		ResourceName: resourceName,
		Detail:       detail,
		IPAddress:    c.ClientIP(),
		UserAgent:    c.Request.UserAgent(),
		Status:       status,
		CreatedAt:    time.Now().UTC(),
	}
	/* 租户归属（审计中心多租户维度）：org_id=0（平台上下文）保持 NULL 指针——
	   「平台级 = IS NULL」筛选语义依赖它；读取口径与 admin.GetOrgID 一致（context 键 int64） */
	if v, ok := c.Get("org_id"); ok {
		if orgID, ok := v.(int64); ok && orgID != 0 {
			entry.OrgID = &orgID
		}
	}
	s.Log(entry)
}

func (s *AuditService) LogFromContext(c *gin.Context, action, resourceType, resourceID, resourceName string, detail datatypes.JSON) {
	s.logFromContext(c, action, resourceType, resourceID, resourceName, detail, "success")
}

func (s *AuditService) LogFailure(c *gin.Context, action, resourceType, resourceID, resourceName string, detail datatypes.JSON) {
	s.logFromContext(c, action, resourceType, resourceID, resourceName, detail, "failure")
}

func AuditDetail(v any) datatypes.JSON {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return datatypes.JSON(b)
}

func (s *AuditService) run(ctx context.Context) {
	batch := make([]*model.AuditLog, 0, auditBatchSize)
	ticker := time.NewTicker(auditFlushInterval)
	defer ticker.Stop()

	for {
		select {
		case entry := <-s.ch:
			batch = append(batch, entry)
			if len(batch) >= auditBatchSize {
				s.flush(batch, ctx)
				batch = batch[:0]
			}
		case <-ticker.C:
			if len(batch) > 0 {
				s.flush(batch, ctx)
				batch = batch[:0]
			}
		case <-ctx.Done():
			s.drain(ctx, &batch)
			s.retryWg.Wait()
			close(s.done)
			return
		}
	}
}

// drain flushes what is left at shutdown: the entries already dequeued into
// pending (an incomplete batch waiting for the next tick) plus whatever is
// still queued. It stops at the first failed batch — the lifecycle context is
// already done, so flush() cancels its retry at once and that batch is lost;
// every later batch would meet the same store, and draining them would only
// spend the stop grace. Whatever is left behind is counted as dropped.
func (s *AuditService) drain(lifecycle context.Context, pending *[]*model.AuditLog) {
	for len(*pending) > 0 || len(s.ch) > 0 {
		for len(*pending) < auditBatchSize && len(s.ch) > 0 {
			*pending = append(*pending, <-s.ch)
		}
		if !s.flush(*pending, lifecycle) {
			s.abandonQueued()
			return
		}
		*pending = (*pending)[:0]
	}
}

func (s *AuditService) abandonQueued() {
	dropped := 0
	for len(s.ch) > 0 {
		e := <-s.ch
		auditDroppedTotal.WithLabelValues(e.Action, e.ResourceType).Inc()
		dropped++
	}
	slog.Warn("audit shutdown drain abandoned, dropping queued entries", "count", dropped)
}

// flush writes one batch. It reports false when the write failed: the batch
// goes to a single background retry, which is cancelled (entries dropped) if
// the lifecycle context is already done — i.e. during the shutdown drain.
func (s *AuditService) flush(batch []*model.AuditLog, lifecycle context.Context) bool {
	flushCtx, cancel := context.WithTimeout(context.Background(), s.writeTimeout())
	defer cancel()
	if err := s.repo.CreateBatch(flushCtx, batch); err != nil {
		retry := make([]*model.AuditLog, len(batch))
		copy(retry, batch)
		s.retryWg.Add(1)
		go func() {
			defer s.retryWg.Done()
			select {
			case <-time.After(s.pauseBeforeRetry()):
			case <-lifecycle.Done():
				for _, e := range retry {
					auditDroppedTotal.WithLabelValues(e.Action, e.ResourceType).Inc()
				}
				slog.Warn("audit retry cancelled on shutdown, dropping entries", "count", len(retry))
				return
			}
			retryCtx, retryCancel := context.WithTimeout(context.Background(), s.writeTimeout())
			defer retryCancel()
			if err := s.repo.CreateBatch(retryCtx, retry); err != nil {
				slog.Error("audit flush retry failed", "error", err, "count", len(retry))
				for _, e := range retry {
					auditDroppedTotal.WithLabelValues(e.Action, e.ResourceType).Inc()
					slog.Error("dropped audit entry", "action", e.Action, "resource_type", e.ResourceType, "resource_id", e.ResourceID, "user_id", e.UserID)
				}
			}
		}()
		return false
	}
	return true
}

func auditInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}
