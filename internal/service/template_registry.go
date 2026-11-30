package service

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/crosslink/internal/model"
	"gorm.io/gorm"
)

// TemplateRegistry is an in-memory cache of active prompt_templates keyed by
// name. It lazy-loads from the DB on miss and caches for the process lifetime
// (zero steady-state DB load). TemplateRegistrySync (Redis Pub/Sub) invalidates
// entries across instances on CRUD. See
// docs/plans/2026-07-14-context-engineering-gateway-design.md.
//
// Entries are keyed by (caller org, name): a template is resolved only if it
// is platform-global or owned by the caller's org. The registry used to
// resolve by name alone — names are globally unique — so any API key could
// assemble its requests from another tenant's private system prompt
// (audit #21).
type TemplateRegistry struct {
	db     *gorm.DB
	mu     sync.RWMutex
	cache  map[string]*model.PromptTemplate
	misses map[string]time.Time // negative cache: unknown (org, name) pairs, with expiry
}

// PlatformScope is the org argument for a caller that may use every template:
// the config auth key, a root credential. Any other caller sees
// platform-global templates plus those owned by its own org; org 0 (an
// org-less key) sees platform-global templates only.
const PlatformScope int64 = -1

// templateMissTTL bounds how long an unknown (org, name) pair is answered
// from memory instead of the database.
const templateMissTTL = 30 * time.Second

// templateMissMax bounds the negative cache. The name of an entry is chosen
// by the caller, so an unbounded map is memory any authenticated key can
// fill. Past the bound the expired entries are dropped; a map that is still
// full starts over — a miss then costs one query, which is what every lookup
// cost before the cache existed.
const templateMissMax = 4096

// templateNameMax is longer than any name a template can have (64 characters
// at most, 4 bytes each). Lookups beyond it are refused outright: no query,
// no cache entry.
const templateNameMax = 256

func NewTemplateRegistry(db *gorm.DB) *TemplateRegistry {
	return &TemplateRegistry{db: db, cache: make(map[string]*model.PromptTemplate), misses: make(map[string]time.Time)}
}

func templateCacheKey(orgID int64, name string) string {
	return strconv.FormatInt(orgID, 10) + "|" + name
}

// Get returns the active (status=1, non-deleted) template by name that is
// visible to orgID (see PlatformScope), loading from the DB on cache miss.
// Returns (nil, false) if there is none.
func (r *TemplateRegistry) Get(ctx context.Context, name string, orgID int64) (*model.PromptTemplate, bool) {
	if len(name) > templateNameMax {
		return nil, false
	}
	key := templateCacheKey(orgID, name)
	r.mu.RLock()
	tpl, ok := r.cache[key]
	if !ok {
		if until, missed := r.misses[key]; missed && time.Now().Before(until) {
			r.mu.RUnlock()
			return nil, false
		}
	}
	r.mu.RUnlock()
	if ok {
		return tpl, true
	}

	q := r.db.WithContext(ctx).Where("name = ? AND deleted_at IS NULL AND status = 1", name)
	switch orgID {
	case PlatformScope:
	case 0:
		q = q.Where("org_id IS NULL")
	default:
		q = q.Where("org_id IS NULL OR org_id = ?", orgID)
	}
	var m model.PromptTemplate
	if err := q.First(&m).Error; err != nil {
		r.rememberMiss(key)
		return nil, false
	}
	r.mu.Lock()
	r.cache[key] = &m
	delete(r.misses, key)
	r.mu.Unlock()
	return &m, true
}

func (r *TemplateRegistry) rememberMiss(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if len(r.misses) >= templateMissMax {
		for k, until := range r.misses {
			if !now.Before(until) {
				delete(r.misses, k)
			}
		}
		if len(r.misses) >= templateMissMax {
			r.misses = make(map[string]time.Time)
		}
	}
	r.misses[key] = now.Add(templateMissTTL)
}

// Invalidate drops every cached variant of the named template so the next Get
// re-reads from the DB. Called on template update/delete and via Redis Pub/Sub
// from other instances.
func (r *TemplateRegistry) Invalidate(name string) {
	r.mu.Lock()
	suffix := "|" + name
	for k := range r.cache {
		if len(k) >= len(suffix) && k[len(k)-len(suffix):] == suffix {
			delete(r.cache, k)
		}
	}
	for k := range r.misses {
		if len(k) >= len(suffix) && k[len(k)-len(suffix):] == suffix {
			delete(r.misses, k)
		}
	}
	r.mu.Unlock()
}
