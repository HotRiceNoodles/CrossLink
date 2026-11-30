package guardapp

import (
	"container/list"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
)

// 结构化流式 API（设计 DD-2 ①，M3）：POST /api/v1/traces/{trace_id}/stream
// 按分片提交响应流，final 或空闲超时触发一次整段终检（MVP 不做增量水位
// ——旁路不回写，终检已满足检测语义）。分片文本只存在于 TTL 窗口内的
// 进程内存（原文红线 DD-5 的既定豁免区），终检即释放。
//
// 分片序号仅用于幂等（重复 seq 409）；乱序到达按到达序拼接（与 SSE 终检
// 同语义，排序责任在客户端）。
const (
	// streamDirection 幂等方向键：与非流式 response 提交互不挤占——同一
	// trace 两条路径都提交属客户端误用，但不应互相吞幂等位。
	streamDirection = "response_stream"
	// streamIdleTimeout 空闲终检：最后一个分片后静默即视为流结束（客户端
	// 崩溃/断连时终检不悬空）；TTL 仍是硬上限——建条目时定死，不随追加顺延。
	streamIdleTimeout = 5 * time.Minute
	// streamDefaultMaxTraceBytes 单条流缓冲文本的默认上限（配置
	// guard.trace_store.max_trace_bytes 为 0 或未设时）。超出即终检并作废
	// 该条目：没有它，一个 trace 可以无界占用进程内存。
	streamDefaultMaxTraceBytes = 2 << 20
	// streamChunkMaxBodyBytes 分片提交的 body 上限：分片是增量片段，
	// ingest.max_body_bytes（10 MiB）是给整段提交设计的。
	streamChunkMaxBodyBytes = 256 << 10
	// streamField* 分片字段：content 是终检主文本，reasoning 仅在 content
	// 全空时兜底（推理链同样可检，但绝不与 content 混拼）。
	streamFieldContent   = "content"
	streamFieldReasoning = "reasoning"
)

// streamChunk 分片提交体。model/metadata/tenant 随首个分片生效（后续分片
// 的同名非空值不覆盖——流属性以首片为准）。
type streamChunk struct {
	Event    string          `json:"event"`
	Seq      int64           `json:"seq"`
	Field    string          `json:"field,omitempty"`
	Text     string          `json:"text,omitempty"`
	Model    string          `json:"model,omitempty"`
	Tenant   string          `json:"tenant,omitempty"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// streamItem 一条流缓冲：按字段累积的分片文本 + 流属性 + 空闲终检定时器。
type streamItem struct {
	apiKeyID  int64
	orgID     int64
	traceID   string
	fields    map[string]*strings.Builder
	size      int // 已缓冲的文本字节数（各字段之和）
	model     string
	metadata  map[string]string
	expiresAt time.Time
	timer     *time.Timer
}

func (it *streamItem) text() string {
	if t := it.fields[streamFieldContent].String(); t != "" {
		return t
	}
	return it.fields[streamFieldReasoning].String()
}

// StreamStore 流式分片缓冲：与 TraceStore/idemStore 同款治理（TTL+LRU+
// 容量上限），淘汰计 cl_guard_ingest_dropped_total（整条流未被终检=有
// 流量未被检测，与队列打满同一观测面）。
type StreamStore struct {
	mu         sync.Mutex
	lru        *list.List // front=最近；element.Value=*streamItem
	items      map[string]*list.Element
	ttl        time.Duration
	maxEntries int
	maxBytes   int // 单条流缓冲文本上限
	idle       time.Duration
	now        func() time.Time

	// finalize 在锁外回调（终检递交不得持有 store 锁）。
	finalize func(req *DetectRequest)

	evictedTTL atomic.Int64
	evictedLRU atomic.Int64
}

// NewStreamStore：ttl/maxEntries/maxBytes 复用 guard.trace_store 治理配置
// （同一配置对窗口语义）；finalize 收空闲终检与超限终检的检测请求
// （SubmitAsync 语义）。maxBytes<=0 取默认值。
func NewStreamStore(ttl time.Duration, maxEntries, maxBytes int, finalize func(req *DetectRequest)) *StreamStore {
	if maxBytes <= 0 {
		maxBytes = streamDefaultMaxTraceBytes
	}
	return &StreamStore{
		lru:        list.New(),
		items:      make(map[string]*list.Element),
		ttl:        ttl,
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		idle:       streamIdleTimeout,
		now:        time.Now,
		finalize:   finalize,
	}
}

// streamAppendResult 一个分片追加后的去向。
type streamAppendResult int

const (
	// streamBuffered 分片已缓冲。
	streamBuffered streamAppendResult = iota
	// streamOverflow 再写就超出单流字节上限（或单片自身超限）：条目已
	// 移除，其中已缓冲的文本已终检，本片未被检测。
	streamOverflow
	// streamExpired 条目已过 TTL：条目已移除，缓冲文本按过期丢弃，本片
	// 未被检测。调用方应换一个 trace 重开流。
	streamExpired
)

// Append 追加一个分片：建/刷新流条目并重置空闲定时器。TTL 在建条目时
// 定死，不随追加顺延。返回当前有文本的字段数与该分片的去向。容量淘汰
// 在锁内完成，被淘汰流的定时器一并停止。
func (s *StreamStore) Append(orgID int64, traceID, field, text, model string, metadata map[string]string) (int, streamAppendResult) {
	return s.appendBound(orgID, 0, traceID, field, text, model, metadata)
}
func (s *StreamStore) appendBound(orgID, keyID int64, traceID, field, text, model string, metadata map[string]string) (int, streamAppendResult) {
	s.mu.Lock()
	n, result, finalized := s.appendLocked(orgID, keyID, traceID, field, text, model, metadata)
	s.mu.Unlock()
	if result == streamOverflow {
		// 本片未被检测，计入 ingest_dropped_total（与队列打满同一观测
		// 面）；已缓冲部分的终检递交在锁外执行。
		ingestDroppedTotal.Inc()
		if finalized != nil && s.finalize != nil {
			s.finalize(finalized)
		}
	}
	return n, result
}

// appendLocked 必须已持有 s.mu。finalized 仅在 streamOverflow 时可能非 nil：
// 被作废条目已缓冲文本的终检请求。
func (s *StreamStore) appendLocked(orgID, keyID int64, traceID, field, text, model string, metadata map[string]string) (n int, result streamAppendResult, finalized *DetectRequest) {
	key := streamKey(orgID, keyID, traceID)
	var it *streamItem
	if el, ok := s.items[key]; ok {
		it = el.Value.(*streamItem)
		// 条目在，但这次追加不能再写进去：过了 TTL，或再写就超字节上限
		// （没有上限时一个 trace 可以无界占用进程内存）。先按既有语义
		// 取走——过期丢弃、超限则交出缓冲文本终检——再答复调用方。
		if s.now().After(it.expiresAt) {
			s.takeLocked(orgID, keyID, traceID)
			return 0, streamExpired, nil
		}
		if it.size+len(text) > s.maxBytes {
			req := s.takeLocked(orgID, keyID, traceID)
			return 0, streamOverflow, req
		}
	} else {
		// 单片自身就超限：不建条目，直接拒绝。
		if len(text) > s.maxBytes {
			return 0, streamOverflow, nil
		}
		it = &streamItem{
			orgID: orgID, traceID: traceID, apiKeyID: keyID,
			fields: map[string]*strings.Builder{streamFieldContent: {}, streamFieldReasoning: {}},
			model:  model, metadata: metadata,
			expiresAt: s.now().Add(s.ttl),
		}
		s.items[key] = s.lru.PushFront(it)
		for s.lru.Len() > s.maxEntries {
			back := s.lru.Back()
			if back == nil {
				break
			}
			victim := back.Value.(*streamItem)
			victim.timer.Stop()
			s.lru.Remove(back)
			delete(s.items, streamKey(victim.orgID, victim.apiKeyID, victim.traceID))
			s.evictedLRU.Add(1)
			ingestDroppedTotal.Inc()
		}
	}
	if text != "" {
		if it.fields[field] == nil {
			it.fields[field] = &strings.Builder{}
		}
		it.fields[field].WriteString(text)
		it.size += len(text)
	}
	if it.timer != nil {
		it.timer.Stop()
	}
	it.timer = time.AfterFunc(s.idle, func() { s.finalizeIdle(orgID, keyID, traceID) })
	s.lru.MoveToFront(s.items[key])
	for _, b := range it.fields {
		if b.Len() > 0 {
			n++
		}
	}
	return n, streamBuffered, nil
}

// Finalize 主动终检（final 分片）：取走并删除条目（一次性）。返回 nil
// 表示无可终检文本（从未提交分片 / 已终检 / TTL 过期 / LRU 淘汰 / 空流）。
func streamKey(org, key int64, trace string) string {
	return strconv.FormatInt(key, 10) + "/" + traceKey(org, trace)
}
func (s *StreamStore) Finalize(orgID int64, traceID string) *DetectRequest {
	return s.finalizeBound(orgID, 0, traceID)
}
func (s *StreamStore) finalizeBound(orgID, keyID int64, traceID string) *DetectRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.takeLocked(orgID, keyID, traceID)
}

// finalizeIdle 空闲终检回调（定时器 goroutine）：条目仍在（未被 final
// 抢先/未被淘汰）才终检；递交在锁外执行。
func (s *StreamStore) finalizeIdle(orgID, keyID int64, traceID string) {
	s.mu.Lock()
	req := s.takeLocked(orgID, keyID, traceID)
	s.mu.Unlock()
	if req != nil && s.finalize != nil {
		s.finalize(req)
	}
}

// takeLocked 删除并返回终检请求；过期条目按 TTL 淘汰计数，空流/无条目
// 返回 nil。必须已持有 s.mu。
func (s *StreamStore) takeLocked(orgID, keyID int64, traceID string) *DetectRequest {
	key := streamKey(orgID, keyID, traceID)
	el, ok := s.items[key]
	if !ok {
		return nil
	}
	it := el.Value.(*streamItem)
	if it.timer != nil {
		it.timer.Stop()
	}
	s.lru.Remove(el)
	delete(s.items, key)
	if s.now().After(it.expiresAt) {
		s.evictedTTL.Add(1)
		ingestDroppedTotal.Inc()
		return nil
	}
	if it.text() == "" {
		return nil
	}
	return &DetectRequest{
		OrgID: orgID, APIKeyID: it.apiKeyID,
		TraceID:   traceID,
		Direction: string(guardrail.DirectionResponse),
		Text:      it.text(),
		Model:     it.model,
		Metadata:  it.metadata,
	}
}

// Evicted 返回两类淘汰计数（TTL 过期 / LRU 容量），供指标暴露。
func (s *StreamStore) Evicted() (ttl, lru int64) {
	return s.evictedTTL.Load(), s.evictedLRU.Load()
}

// handleStreamChunk 分片提交：chunk 累积、final 终检（异步递交，影子判定
// ——响应体只报受理，不回同步裁决）。
func (a *App) handleStreamChunk(c *gin.Context) {
	traceID := c.Param("trace_id")
	if len(traceID) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "invalid_trace_id",
			"message": "trace_id exceeds 64 chars"}})
		return
	}
	// 分片是增量片段：上限远小于整段提交的 ingest.max_body_bytes。
	limit := int64(streamChunkMaxBodyBytes)
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, limit+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "read_error", "message": err.Error()}})
		return
	}
	if int64(len(body)) > limit {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": gin.H{"code": "payload_too_large",
			"message": "chunk exceeds stream chunk body limit"}})
		return
	}
	var p streamChunk
	if err := json.Unmarshal(body, &p); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "malformed_json", "message": err.Error()}})
		return
	}
	if p.Event != "chunk" && p.Event != "final" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "invalid_event",
			"message": "event must be chunk or final"}})
		return
	}
	if p.Field == "" {
		p.Field = streamFieldContent
	}
	if p.Field != streamFieldContent && p.Field != streamFieldReasoning {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "invalid_field",
			"message": "field must be content or reasoning"}})
		return
	}
	if !a.checkTenant(c, p.Tenant) {
		return
	}
	// 幂等：重复 seq 409（结构化 API 家族语义，客户可感知重试）。
	if !a.Idem.Seen(c.GetInt64("org_id"), streamKey(c.GetInt64("org_id"), c.GetInt64("bound_key_id"), traceID), streamDirection, p.Seq) {
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{"code": "duplicate",
			"message": "stream chunk already ingested"}})
		return
	}

	orgID, keyID := c.GetInt64("org_id"), c.GetInt64("bound_key_id")
	if p.Event == "chunk" {
		n, result := a.Streams.appendBound(orgID, keyID, traceID, p.Field, p.Text, p.Model, MetadataMap(p.Metadata))
		if !a.answerStreamAppend(c, traceID, result) {
			return
		}
		c.JSON(http.StatusAccepted, gin.H{"accepted": true, "trace_id": traceID, "buffered": n})
		return
	}

	// final：并入本片文本后取缓冲终检（final 常是最后一段增量——直接取
	// 缓冲会丢尾段，跨 chunk/final 的关键词漏检）。无缓冲/空流记覆盖
	// 缺口事件（fire-and-forget 语义不回错误，202 如实告知）。
	if p.Text != "" {
		_, result := a.Streams.appendBound(orgID, keyID, traceID, p.Field, p.Text, p.Model, MetadataMap(p.Metadata))
		if !a.answerStreamAppend(c, traceID, result) {
			return
		}
	}
	req := a.Streams.finalizeBound(c.GetInt64("org_id"), c.GetInt64("bound_key_id"), traceID)
	if req == nil {
		a.recordStreamGap(c, traceID, "stream finalized with no buffered text")
		c.JSON(http.StatusAccepted, gin.H{"accepted": false, "trace_id": traceID, "reason": "no_buffer"})
		return
	}
	if !a.Pipeline.SubmitAsync(req) {
		c.JSON(http.StatusAccepted, gin.H{"accepted": false, "trace_id": traceID, "dropped": true})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"accepted": true, "trace_id": traceID, "finalized": true})
}

// answerStreamAppend 答复被拒绝的分片，返回 false 表示条目已作废、本片
// 未被缓冲：超限流（缓冲文本已终检）回 413，过期流（缓冲文本已丢弃）回 410。
func (a *App) answerStreamAppend(c *gin.Context, traceID string, result streamAppendResult) bool {
	switch result {
	case streamOverflow:
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": gin.H{"code": "trace_too_large",
			"message": "trace exceeds the stream buffer limit; buffered text was finalized"}, "trace_id": traceID})
	case streamExpired:
		c.JSON(http.StatusGone, gin.H{"error": gin.H{"code": "trace_expired",
			"message": "stream trace expired; start a new trace"}, "trace_id": traceID})
	default:
		return true
	}
	return false
}

// recordStreamGap 落一条覆盖缺口事件（与镜像端拒绝同观测面：有流量到达
// 但未被检测）。
func (a *App) recordStreamGap(c *gin.Context, traceID, message string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := a.Pipeline.events.Create(ctx, &model.GuardEvent{
		TraceID:    traceID,
		OrgID:      c.GetInt64("org_id"),
		EngineType: engineGuardService,
		Direction:  string(guardrail.DirectionResponse),
		Action:     "log",
		Severity:   "medium",
		Reason:     sanitizePreview(truncateRunes(message, reasonMaxRunes)),
		CreatedAt:  time.Now(),
	})
	if err != nil {
		slog.Warn("guard: persist stream-gap event", "error", err, "trace_id", traceID)
	}
}
