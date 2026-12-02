package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/model"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type CacheEntry struct {
	Model        string          `json:"model"`
	Endpoint     string          `json:"endpoint"`
	CachedAt     int64           `json:"cached_at"`
	Body         json.RawMessage `json:"body"`
	InputTokens  int             `json:"input_tokens,omitempty"`
	OutputTokens int             `json:"output_tokens,omitempty"`
	// Billing snapshot for cache HIT accounting (r63 probe defect): the
	// serving prices of the request that POPULATED the entry. A HIT re-bills
	// the cached token counts at these prices so every served request lands
	// exactly one ledger row and one budget settlement.
	InputPrice  float64 `json:"input_price,omitempty"`
	OutputPrice float64 `json:"output_price,omitempty"`
	// Priced distinguishes "no price snapshot stored" (legacy entries cached
	// before this field existed — unbillable, must not be served) from a
	// genuine zero-price model (priced at 0 — billable, serve normally).
	// Set() always writes true; the HIT path bypasses unpriced entries to
	// the upstream pipeline, which re-bills at today's prices and
	// overwrites the entry (compatibility-invalidation, not a declared
	// zero-cost grace period).
	Priced     bool `json:"priced,omitempty"`
	Compressed bool `json:"compressed,omitempty"`
}

type CacheStats struct {
	TotalEntries  int64            `json:"total_entries"`
	EstimatedSize int64            `json:"estimated_size_bytes"`
	ByModel       []ModelCacheStat `json:"by_model"`
}

type ModelCacheStat struct {
	Model string `json:"model"`
	Count int64  `json:"count"`
}

type modelCacheEntry struct {
	ttl      time.Duration
	disabled bool
	// hitMultiplier is the mapping's response-cache HIT price multiplier
	// (extra_config.cache_hit_multiplier); 1 = list price.
	hitMultiplier float64
	expiresAt     time.Time
}

type CacheService struct {
	rdb           *redis.Client
	db            *gorm.DB
	enabled       atomic.Bool
	defaultTTL    atomic.Int64
	embeddingsTTL atomic.Int64
	maxBodySize   int
	modelCache    sync.Map

	statsScript *redis.Script

	// modelConfigReader isolates the single provider_models lookup so its
	// bound is unit-testable without a live DB (r78e: fourth unbounded
	// request-path DB call — the semantic-cache middleware queries model
	// cache TTL/disabled flags BEFORE the router's bounded resolver).
	// modelCfgTimeout bounds it; 0 = default 2s. On bound/error the method
	// returns (0,false) = default cache policy — admission is still enforced
	// downstream by the bounded resolver, so this is a latency bound only.
	modelConfigReader func(ctx context.Context, modelName string) (*model.ProviderModel, error)
	modelCfgTimeout   atomic.Int64
}

func NewCacheService(rdb *redis.Client, db *gorm.DB, cfg config.CacheConfig) *CacheService {
	s := &CacheService{
		rdb:         rdb,
		db:          db,
		maxBodySize: cfg.MaxBodySize,
	}
	s.enabled.Store(cfg.Enabled)
	s.defaultTTL.Store(int64(cfg.DefaultTTL))
	s.embeddingsTTL.Store(int64(cfg.EmbeddingsTTL))

	s.statsScript = redis.NewScript(`
		local keys = KEYS
		local models = {}
		local totalSize = 0
		local liveCount = 0
		for _, key in ipairs(keys) do
			local data = redis.call('GET', key)
			if data then
				liveCount = liveCount + 1
				totalSize = totalSize + string.len(data)
				local ok, entry = pcall(cjson.decode, data)
				if ok and type(entry) == "table" and entry.model then
					table.insert(models, entry.model)
				end
			end
		end
		return {tostring(liveCount), tostring(totalSize), unpack(models)}
	`)

	s.modelConfigReader = func(ctx context.Context, modelName string) (*model.ProviderModel, error) {
		var pm model.ProviderModel
		if err := s.db.WithContext(ctx).
			Where("model_name = ? AND status = 1", modelName).
			First(&pm).Error; err != nil {
			return nil, err
		}
		return &pm, nil
	}

	return s
}

// SetModelConfigLookupTimeout installs the provider_models lookup bound
// (positive values only; wired from gateway.model_config_lookup_timeout).
func (s *CacheService) SetModelConfigLookupTimeout(d time.Duration) {
	if d > 0 {
		s.modelCfgTimeout.Store(int64(d))
	}
}

func (s *CacheService) IsEnabled() bool                  { return s.enabled.Load() }
func (s *CacheService) SetEnabled(v bool)                { s.enabled.Store(v) }
func (s *CacheService) DefaultTTL() time.Duration        { return time.Duration(s.defaultTTL.Load()) }
func (s *CacheService) SetDefaultTTL(d time.Duration)    { s.defaultTTL.Store(int64(d)) }
func (s *CacheService) EmbeddingsTTL() time.Duration     { return time.Duration(s.embeddingsTTL.Load()) }
func (s *CacheService) SetEmbeddingsTTL(d time.Duration) { s.embeddingsTTL.Store(int64(d)) }
func (s *CacheService) MaxBodySize() int                 { return s.maxBodySize }

func (s *CacheService) GetTTLForEndpoint(path string) time.Duration {
	if strings.Contains(path, "/embeddings") {
		return s.EmbeddingsTTL()
	}
	return s.DefaultTTL()
}

func (s *CacheService) GetModelCacheConfig(ctx context.Context, modelName string) (time.Duration, bool) {
	cfg := s.modelConfig(ctx, modelName)
	return cfg.ttl, cfg.disabled
}

// GetCacheHitMultiplier is the response-cache HIT price multiplier of the
// model's mapping (extra_config.cache_hit_multiplier, relative to its unit
// prices): 1 = list price when unset or unresolvable.
func (s *CacheService) GetCacheHitMultiplier(ctx context.Context, modelName string) float64 {
	return s.modelConfig(ctx, modelName).hitMultiplier
}

// modelConfig resolves a model's mapping-level cache policy (TTL override,
// disabled flag, HIT price multiplier) through the first active mapping of
// that model name, memoized for two minutes.
func (s *CacheService) modelConfig(ctx context.Context, modelName string) *modelCacheEntry {
	if cached, ok := s.modelCache.Load(modelName); ok {
		entry := cached.(*modelCacheEntry)
		if time.Now().Before(entry.expiresAt) {
			return entry
		}
		s.modelCache.Delete(modelName)
	}

	// Bounded lookup (r78e: previously this dial had no own deadline and a
	// blackhole DB held the request until the client hung up). Any error —
	// including the bound — keeps the previous (0,false) semantics: default
	// cache policy, admission still fail-closed at the bounded resolver.
	lt := time.Duration(s.modelCfgTimeout.Load())
	if lt <= 0 {
		lt = 2 * time.Second
	}
	lctx, cancel := context.WithTimeout(ctx, lt)
	pm, err := s.modelConfigReader(lctx, modelName)
	cancel()
	if err != nil {
		return &modelCacheEntry{hitMultiplier: 1}
	}

	result := &modelCacheEntry{
		hitMultiplier: 1,
		expiresAt:     time.Now().Add(2 * time.Minute),
	}

	if pm.ExtraConfig != nil {
		var cfg struct {
			CacheTTLMinutes int  `json:"cache_ttl_minutes"`
			CacheDisabled   bool `json:"cache_disabled"`
		}
		if json.Unmarshal(pm.ExtraConfig, &cfg) == nil {
			if cfg.CacheTTLMinutes > 0 {
				result.ttl = time.Duration(cfg.CacheTTLMinutes) * time.Minute
			}
			result.disabled = cfg.CacheDisabled
		}
		result.hitMultiplier = CacheHitMultiplierOf(json.RawMessage(pm.ExtraConfig))
	}

	s.modelCache.Store(modelName, result)
	return result
}

func (s *CacheService) Get(ctx context.Context, key string) (*CacheEntry, bool) {
	data, err := s.rdb.Get(ctx, key).Bytes()
	if err != nil || len(data) == 0 {
		return nil, false
	}

	// Try JSON first (uncompressed or legacy)
	var entry CacheEntry
	if json.Unmarshal(data, &entry) == nil {
		// Backward compat: check Body is valid JSON
		if len(entry.Body) > 0 && entry.Body[0] != '{' && entry.Body[0] != '[' && entry.Body[0] != '"' {
			return nil, false
		}
		return &entry, true
	}

	// Try gzip decompression
	gz, gzErr := gzip.NewReader(bytes.NewReader(data))
	if gzErr != nil {
		return nil, false
	}
	decompressed, readErr := io.ReadAll(gz)
	gz.Close()
	if readErr != nil {
		return nil, false
	}
	if json.Unmarshal(decompressed, &entry) != nil {
		return nil, false
	}
	if len(entry.Body) > 0 && entry.Body[0] != '{' && entry.Body[0] != '[' && entry.Body[0] != '"' {
		return nil, false
	}
	return &entry, true
}

func (s *CacheService) Set(ctx context.Context, key, model, endpoint string, body []byte, ttl time.Duration, inputPrice, outputPrice float64) error {
	entry := CacheEntry{
		Model:       model,
		Endpoint:    endpoint,
		CachedAt:    time.Now().Unix(),
		Body:        json.RawMessage(body),
		InputPrice:  inputPrice,
		OutputPrice: outputPrice,
		Priced:      true,
	}
	// Extract token usage from response body for cache hit accounting.
	// OpenAI prompt_tokens already includes cached tokens; Anthropic
	// input_tokens excludes cache reads/writes (and compaction iterations live
	// in usage.iterations), so fold them into the gateway's unified total.
	var usageProbe struct {
		Usage struct {
			PromptTokens             int `json:"prompt_tokens"`
			CompletionTokens         int `json:"completion_tokens"`
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			Iterations               []struct {
				InputTokens              int `json:"input_tokens"`
				OutputTokens             int `json:"output_tokens"`
				CacheReadInputTokens     int `json:"cache_read_input_tokens"`
				CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			} `json:"iterations"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &usageProbe) == nil {
		u := usageProbe.Usage
		if u.PromptTokens > 0 || u.CompletionTokens > 0 {
			entry.InputTokens = u.PromptTokens
			entry.OutputTokens = u.CompletionTokens
		} else if len(u.Iterations) > 0 {
			for _, it := range u.Iterations {
				entry.InputTokens += it.InputTokens + it.CacheReadInputTokens + it.CacheCreationInputTokens
				entry.OutputTokens += it.OutputTokens
			}
		} else if u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0 {
			entry.InputTokens = u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
			entry.OutputTokens = u.OutputTokens
		}
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	// Compress large entries (>4KB) to save Redis memory
	if len(body) > 4096 {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		if _, gzErr := gz.Write(data); gzErr == nil {
			gz.Close()
			if buf.Len() < len(data) {
				data = buf.Bytes()
			}
		}
	}
	pipe := s.rdb.Pipeline()
	pipe.Set(ctx, key, data, ttl)
	pipe.SAdd(ctx, "cl:cache:idx:"+model, key)
	pipe.HIncrBy(ctx, "cl:cache:stats:counts", model, 1)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	// Set TTL on index set to prevent unbounded growth; 24h covers typical cache TTL range
	s.rdb.Expire(ctx, "cl:cache:idx:"+model, 24*time.Hour)
	return nil
}

func (s *CacheService) FlushAll(ctx context.Context) {
	var cursor uint64
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, "cl:cache:*", 500).Result()
		if err != nil {
			slog.Warn("flush cache scan failed", "error", err)
			return
		}
		if len(keys) > 0 {
			if _, err := s.rdb.Del(ctx, keys...).Result(); err != nil {
				slog.Warn("flush cache del failed", "error", err, "batch", len(keys))
			}
		}
		if next == 0 {
			break
		}
		cursor = next
	}
	// Clean up index sets and stats
	s.rdb.Del(ctx, "cl:cache:stats:counts")
	idxCursor := uint64(0)
	for {
		keys, next, err := s.rdb.Scan(ctx, idxCursor, "cl:cache:idx:*", 500).Result()
		if err != nil {
			break
		}
		if len(keys) > 0 {
			s.rdb.Del(ctx, keys...)
		}
		if next == 0 {
			break
		}
		idxCursor = next
	}
}

func (s *CacheService) FlushByModel(ctx context.Context, modelName string) int {
	// U-20: SSCAN with cursor batches + chunked DEL. SMembers materialized
	// the whole index set (unbounded for high-frequency models whose members
	// include long-expired keys) and a single Del(members...) could carry
	// millions of arguments. SREM the batch as it is deleted so a crash
	// mid-flush leaves a consistent index; the index key itself is dropped
	// at the end.
	idxKey := "cl:cache:idx:" + modelName
	const batch = 500
	var cursor uint64
	deleted := int64(0)
	for {
		members, next, err := s.rdb.SScan(ctx, idxKey, cursor, "", batch).Result()
		if err != nil {
			slog.Warn("flush by model: sscan failed", "error", err, "model", modelName)
			break
		}
		if len(members) > 0 {
			pipe := s.rdb.Pipeline()
			delCmd := pipe.Del(ctx, members...)
			pipe.SRem(ctx, idxKey, members)
			if _, err := pipe.Exec(ctx); err != nil {
				slog.Warn("flush by model: batch del failed", "error", err, "model", modelName, "batch", len(members))
			} else {
				deleted += delCmd.Val()
			}
		}
		if next == 0 {
			break
		}
		cursor = next
	}
	s.rdb.Del(ctx, idxKey)
	s.rdb.HDel(ctx, "cl:cache:stats:counts", modelName)
	return int(deleted)
}

func (s *CacheService) Stats(ctx context.Context) (*CacheStats, error) {
	stats := &CacheStats{}
	modelCounts := make(map[string]int64)
	var cursor uint64
	for {
		keys, next, err := s.rdb.Scan(ctx, cursor, "cl:cache:*", 500).Result()
		if err != nil {
			return stats, err
		}
		if len(keys) > 0 {
			result, err := s.statsScript.Run(ctx, s.rdb, keys).Slice()
			if err != nil {
				slog.Warn("cache stats script failed", "error", err)
			} else if len(result) >= 2 {
				if liveCount, err := strconv.ParseInt(toString(result[0]), 10, 64); err == nil {
					stats.TotalEntries += liveCount
				}
				if totalSize, err := strconv.ParseInt(toString(result[1]), 10, 64); err == nil {
					stats.EstimatedSize += totalSize
				}
				for i := 2; i < len(result); i++ {
					if m := toString(result[i]); m != "" {
						modelCounts[m]++
					}
				}
			}
		}
		if next == 0 {
			break
		}
		cursor = next
	}

	for m, count := range modelCounts {
		stats.ByModel = append(stats.ByModel, ModelCacheStat{Model: m, Count: count})
	}
	return stats, nil
}

func toString(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func (s *CacheService) InvalidateModelCache(modelName string) {
	s.modelCache.Delete(modelName)
	slog.Info("invalidated model config cache", "model", modelName)
}

func (s *CacheService) QuickStats(ctx context.Context) *CacheStats {
	stats := &CacheStats{}
	result, err := s.rdb.HGetAll(ctx, "cl:cache:stats:counts").Result()
	if err != nil {
		return stats
	}
	var total int64
	for m, val := range result {
		count, _ := strconv.ParseInt(val, 10, 64)
		if count > 0 {
			stats.ByModel = append(stats.ByModel, ModelCacheStat{Model: m, Count: count})
			total += count
		}
	}
	stats.TotalEntries = total
	return stats
}
