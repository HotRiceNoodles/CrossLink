package middleware

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
)

// projectMetaRepo narrows what ProjectCache needs from the repository, the
// same way teamMetaRepo does for TeamCache. GetByID must return
// repository.ErrProjectNotFound (wrapped or not) when the row is missing or
// soft-deleted.
type projectMetaRepo interface {
	GetByID(ctx context.Context, id int64) (*model.Project, error)
}

// ProjectCache is the budget-enforcement lookup for projects, with the same
// fail-safe modes as TeamCache (see GetSafe there): fresh, last-known-good
// within ttl+staleWindow, or unavailable — which the budget middleware
// answers by rejecting the request rather than skipping the project limit.
//
// One deliberate difference: a lookup that comes back "no such project" is a
// successful answer, not an outage. The key then simply has no project-level
// limits, instead of being refused until someone re-files it.
type ProjectCache struct {
	mu            sync.RWMutex
	items         map[int64]*projectCacheEntry
	repo          projectMetaRepo
	ttl           time.Duration
	staleWindow   time.Duration
	lookupTimeout time.Duration
}

type projectCacheEntry struct {
	project   *model.Project
	expiresAt time.Time
}

func NewProjectCache(repo projectMetaRepo, ctx context.Context) *ProjectCache {
	pc := &ProjectCache{
		items:         make(map[int64]*projectCacheEntry),
		repo:          repo,
		ttl:           30 * time.Second,
		staleWindow:   10 * time.Minute,
		lookupTimeout: 2 * time.Second,
	}
	go pc.evictLoop(ctx)
	return pc
}

func (pc *ProjectCache) Get(ctx context.Context, projectID int64) *model.Project {
	pc.mu.RLock()
	if entry, ok := pc.items[projectID]; ok && entry.expiresAt.After(time.Now()) {
		pc.mu.RUnlock()
		return entry.project
	}
	pc.mu.RUnlock()

	project, err := pc.repo.GetByID(ctx, projectID)
	if err != nil {
		return nil
	}

	pc.mu.Lock()
	pc.items[projectID] = &projectCacheEntry{project: project, expiresAt: time.Now().Add(pc.ttl)}
	pc.mu.Unlock()

	return project
}

func (pc *ProjectCache) evictLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pc.evictExpired()
		}
	}
}

func (pc *ProjectCache) evictExpired() {
	now := time.Now()
	pc.mu.Lock()
	defer pc.mu.Unlock()
	for id, entry := range pc.items {
		if now.Sub(entry.expiresAt) > pc.staleWindow+pc.ttl {
			delete(pc.items, id)
		}
	}
}

func (pc *ProjectCache) SetStaleWindow(d time.Duration) {
	pc.mu.Lock()
	pc.staleWindow = d
	pc.mu.Unlock()
}

func (pc *ProjectCache) SetLookupTimeout(d time.Duration) {
	pc.mu.Lock()
	pc.lookupTimeout = d
	pc.mu.Unlock()
}

func (pc *ProjectCache) SetTTL(d time.Duration) {
	pc.mu.Lock()
	pc.ttl = d
	pc.mu.Unlock()
}

// Invalidate drops a project's entry so the next lookup re-reads the row: a
// change to its budget or token quota then takes effect on this instance at
// once instead of when the entry expires. See TeamCache.Invalidate for why the
// last-known-good snapshot goes with it.
func (pc *ProjectCache) Invalidate(projectID int64) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	delete(pc.items, projectID)
}

// GetSafe mirrors TeamCache.GetSafe. A missing project returns (nil,
// CacheModeFresh): the lookup succeeded and there is nothing to enforce.
func (pc *ProjectCache) GetSafe(ctx context.Context, projectID int64) (project *model.Project, mode string) {
	now := time.Now()
	pc.mu.RLock()
	entry, ok := pc.items[projectID]
	sw := pc.staleWindow
	lt := pc.lookupTimeout
	ttl := pc.ttl
	pc.mu.RUnlock()
	if ok && entry.expiresAt.After(now) {
		return entry.project, CacheModeFresh
	}
	if lt <= 0 {
		lt = 2 * time.Second
	}
	lctx, cancel := context.WithTimeout(ctx, lt)
	p, err := pc.repo.GetByID(lctx, projectID)
	cancel()
	if errors.Is(err, repository.ErrProjectNotFound) {
		return nil, CacheModeFresh
	}
	if err == nil {
		pc.mu.Lock()
		pc.items[projectID] = &projectCacheEntry{project: p, expiresAt: now.Add(pc.ttl)}
		pc.mu.Unlock()
		return p, CacheModeFresh
	}
	if ok && now.Sub(entry.expiresAt) <= sw+ttl {
		return entry.project, CacheModeStaleLKG
	}
	return nil, CacheModeUnavailable
}
