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
	// ListInputPrice / ListOutputPrice are the mapping's list prices behind
	// InputPrice / OutputPrice, per 1000 tokens: 0 where no pricing rule
	// priced the request that filled the entry — and on entries stored before
	// these existed — when the snapshot's own prices are the list prices. A
	// HIT's billing lines name them, as the filling request's lines name the
	// ones in its pricing record.
	ListInputPrice  float64 `json:"list_input_price,omitempty"`
	ListOutputPrice float64 `json:"list_output_price,omitempty"`
	// Priced distinguishes "no price snapshot stored" (legacy entries cached
	// before this field existed — unbillable, must not be served) from a
	// genuine zero-price model (priced at 0 — billable, serve normally).
	// Set() always writes true; the HIT path bypasses unpriced entries to
	// the upstream pipeline, which re-bills at today's prices and
	// overwrites the entry (compatibility-invalidation, not a declared
	// zero-cost grace period).
	Priced     bool `json:"priced,omitempty"`
	Compressed bool `json:"compressed,omitempty"`

	// TokensEstimated: at least one of the counts above is the gateway's
	// estimate, not a number the upstream reported — the answer that filled
	// the entry carried no usage for that side, and the request it answered
	// was booked on an estimate. A HIT says so on its row, as that request did.
	TokensEstimated bool `json:"tokens_estimated,omitempty"`

	// PromptCache is what the request that filled the entry was billed for its
	// prompt-cache tokens — parts of InputTokens — and the pricing it gave
	// them; nil where it had none. A HIT re-bills them the same way (HitCost):
	// a hit of an answer that read most of its input from the prompt cache
	// costs what that answer cost, not every input token at the plain price.
	// Absent on entries stored before it existed: such a HIT is priced as it
	// always was, cache tokens folded into the input.
	PromptCache *PromptCache `json:"prompt_cache,omitempty"`
}

// PromptCache is the prompt-cache share of one request's input, with the
// pricing the request was settled under (CachePricing).
type PromptCache struct {
	ReadTokens       int          `json:"read_tokens,omitempty"`
	CreationTokens   int          `json:"creation_tokens,omitempty"`
	Creation1hTokens int          `json:"creation_1h_tokens,omitempty"`
	Pricing          CachePricing `json:"pricing"`
}

// PromptCacheOf is the prompt-cache share of a request that was billed read
// tokens, creation write tokens (creation1h of them at the 1-hour TTL) under
// pricing; nil when it was billed no prompt-cache token at all.
func PromptCacheOf(read, creation, creation1h int, pricing CachePricing) *PromptCache {
	if read <= 0 && creation <= 0 && creation1h <= 0 {
		return nil
	}
	return &PromptCache{ReadTokens: max(read, 0), CreationTokens: max(creation, 0), Creation1hTokens: max(creation1h, 0), Pricing: pricing}
}

// CacheRead is how many input tokens the request that filled the entry read
// from the prompt cache; CacheCreation how many it wrote, CacheCreation1h the
// share of those written at the 1-hour TTL. Zero where it had none.
func (e *CacheEntry) CacheRead() int {
	if e.PromptCache == nil {
		return 0
	}
	return e.PromptCache.ReadTokens
}

func (e *CacheEntry) CacheCreation() int {
	if e.PromptCache == nil {
		return 0
	}
	return e.PromptCache.CreationTokens
}

func (e *CacheEntry) CacheCreation1h() int {
	if e.PromptCache == nil {
		return 0
	}
	return e.PromptCache.Creation1hTokens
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

// cacheIndexPrefix keys the per-model index of cached responses: a ZSET
// whose members are cache keys and whose scores are their expiry instants.
// FlushByModel reads it to drop a model's entries at once. The index holds
// only entries that may still be alive — every write sheds the expired
// members, and the key itself lives exactly as long as its longest-lived
// member — so its size follows the traffic of one TTL window. It replaces a
// SET (legacyCacheIndexPrefix) whose TTL every write pushed 24h out and
// whose members were never removed: on a busy model that one grew without
// end. The prefixes differ so a key can never be both types.
const (
	cacheIndexPrefix       = "cl:cache:zidx:"
	legacyCacheIndexPrefix = "cl:cache:idx:"
)

type CacheService struct {
	rdb           *redis.Client
	db            *gorm.DB
	enabled       atomic.Bool
	defaultTTL    atomic.Int64
	embeddingsTTL atomic.Int64
	maxBodySize   int
	modelCache    sync.Map

	statsScript *redis.Script
	indexScript *redis.Script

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

	// indexScript files one cached entry in its model's index and sheds the
	// index's expired members with it. KEYS[1] = the index; ARGV[1] = the
	// entry's expiry (epoch seconds), ARGV[2] = its cache key, ARGV[3] = now
	// (epoch seconds). Returns the index's remaining lifetime in seconds.
	s.indexScript = redis.NewScript(`
	redis.call('ZADD', KEYS[1], ARGV[1], ARGV[2])
	redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', ARGV[3])
	local top = redis.call('ZREVRANGE', KEYS[1], 0, 0, 'WITHSCORES')
	local need = math.ceil(tonumber(top[2]) - tonumber(ARGV[3])) + 1
	if redis.call('TTL', KEYS[1]) < need then
		redis.call('EXPIRE', KEYS[1], need)
	end
	return need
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

	// A NUL byte in the name: PostgreSQL refuses to look it up (SQLSTATE
	// 22021), and it is no model in any case — the default policy answers,
	// as it does for a lookup that found nothing.
	if strings.ContainsRune(modelName, 0) {
		return &modelCacheEntry{hitMultiplier: 1}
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

// Set stores one answer under key with the billing facts of the request that
// produced it: the prices the handler published — the effective ones and the
// list prices behind them (see CacheEntry) — and, bookedInputTokens /
// bookedOutputTokens, the token counts it booked the turn for. The entry's
// own counts are read from the answer's usage; a side the answer leaves empty
// is taken from what the handler booked. That is the estimate it made for a
// count the upstream did not report, and the request was billed on it: a HIT
// has to bill the same counts, not the zero the answer alone would say.
// promptCache is what the request was billed for its prompt-cache tokens
// (PromptCacheOf; nil = none), kept for its HITs.
func (s *CacheService) Set(ctx context.Context, key, model, endpoint string, body []byte, ttl time.Duration, inputPrice, outputPrice, listInputPrice, listOutputPrice float64, bookedInputTokens, bookedOutputTokens int, promptCache *PromptCache) error {
	entry := CacheEntry{
		Model:           model,
		Endpoint:        endpoint,
		CachedAt:        time.Now().Unix(),
		Body:            json.RawMessage(body),
		InputPrice:      inputPrice,
		OutputPrice:     outputPrice,
		ListInputPrice:  listInputPrice,
		ListOutputPrice: listOutputPrice,
		Priced:          true,
		PromptCache:     promptCache,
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
	if entry.InputTokens == 0 && bookedInputTokens > 0 {
		entry.InputTokens, entry.TokensEstimated = bookedInputTokens, true
	}
	if entry.OutputTokens == 0 && bookedOutputTokens > 0 {
		entry.OutputTokens, entry.TokensEstimated = bookedOutputTokens, true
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
	pipe.HIncrBy(ctx, "cl:cache:stats:counts", model, 1)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	now := time.Now()
	if _, err := s.indexScript.Run(ctx, s.rdb, []string{cacheIndexPrefix + model},
		now.Add(ttl).Unix()+1, key, now.Unix()).Result(); err != nil {
		return err
	}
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

// FlushByModel drops every cached entry of one model, in batches, taking
// each batch out of its index as it is deleted so a crash mid-flush leaves a
// consistent index. The index lists only entries that may still be alive, so
// it is as small as one TTL window of traffic. Entries filed by versions
// before the index became a ZSET sit in a SET under the old name; they are
// drained the same way and age out on their own.
func (s *CacheService) FlushByModel(ctx context.Context, modelName string) int {
	const batch = 500
	deleted := int64(0)

	idxKey := cacheIndexPrefix + modelName
	for {
		members, err := s.rdb.ZRange(ctx, idxKey, 0, batch-1).Result()
		if err != nil {
			slog.Warn("flush by model: zrange failed", "error", err, "model", modelName)
			break
		}
		if len(members) == 0 {
			break
		}
		n, ok := s.deleteIndexed(ctx, members, func(pipe redis.Pipeliner, members []interface{}) {
			pipe.ZRem(ctx, idxKey, members...)
		})
		if !ok {
			break // the batch stayed indexed: reading again would return it
		}
		deleted += n
	}
	s.rdb.Del(ctx, idxKey)

	legacyKey := legacyCacheIndexPrefix + modelName
	var cursor uint64
	for {
		members, next, err := s.rdb.SScan(ctx, legacyKey, cursor, "", batch).Result()
		if err != nil {
			slog.Warn("flush by model: sscan failed", "error", err, "model", modelName)
			break
		}
		if len(members) > 0 {
			if n, ok := s.deleteIndexed(ctx, members, func(pipe redis.Pipeliner, members []interface{}) {
				pipe.SRem(ctx, legacyKey, members...)
			}); ok {
				deleted += n
			}
		}
		if next == 0 {
			break
		}
		cursor = next
	}
	s.rdb.Del(ctx, legacyKey)

	s.rdb.HDel(ctx, "cl:cache:stats:counts", modelName)
	return int(deleted)
}

// deleteIndexed deletes one batch of cached entries and takes them out of
// their index in a single round trip. ok is false when the batch did not go
// through.
func (s *CacheService) deleteIndexed(ctx context.Context, members []string, unindex func(pipe redis.Pipeliner, members []interface{})) (deleted int64, ok bool) {
	args := make([]interface{}, len(members))
	for i, m := range members {
		args[i] = m
	}
	pipe := s.rdb.Pipeline()
	del := pipe.Del(ctx, members...)
	unindex(pipe, args)
	if _, err := pipe.Exec(ctx); err != nil {
		slog.Warn("flush by model: batch del failed", "error", err, "batch", len(members))
		return 0, false
	}
	return del.Val(), true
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
