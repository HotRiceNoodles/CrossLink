package service

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Audit #21: the registry resolved templates by name alone. Names are
// globally unique, so a tenant's private system prompt was reachable by any
// caller that knew (or enumerated) its name.
func TestTemplateRegistry_RespectsOrgScope(t *testing.T) {
	t.Parallel()
	db := setupTemplateRegistryDB(t)
	org7, org8 := int64(7), int64(8)
	for _, tpl := range []*model.PromptTemplate{
		{Name: "global", SystemPrompt: "G", TargetFormat: "auto", Status: 1},
		{Name: "seven", SystemPrompt: "S7", TargetFormat: "auto", Status: 1, OrgID: &org7},
		{Name: "eight", SystemPrompt: "S8", TargetFormat: "auto", Status: 1, OrgID: &org8},
	} {
		require.NoError(t, db.Create(tpl).Error)
	}
	reg := NewTemplateRegistry(db)
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		org  int64
		want bool
	}{
		{"seven", 7, true},                // own template
		{"seven", 8, false},               // another tenant's template
		{"seven", 0, false},               // an org-less key sees global templates only
		{"seven", PlatformScope, true},    // the platform scope sees everything
		{"global", 8, true},               // platform-global templates are everyone's
		{"global", 0, true},               //
		{"eight", 7, false},               //
		{"eight", PlatformScope, true},    //
		{"missing", PlatformScope, false}, //
	} {
		got, ok := reg.Get(ctx, tc.name, tc.org)
		assert.Equal(t, tc.want, ok, "Get(%q, org %d)", tc.name, tc.org)
		if tc.want {
			assert.Equal(t, tc.name, got.Name)
		}
	}

	// The org-7 entry was cached by the lookups above; org 8 must not be
	// served from it, and its own miss is remembered instead of re-queried.
	_, cached := reg.cache[templateCacheKey(7, "seven")]
	assert.True(t, cached, "the owning org's lookup is cached")
	_, cached = reg.cache[templateCacheKey(8, "seven")]
	assert.False(t, cached, "a refused lookup is never cached as a hit")
	_, missed := reg.misses[templateCacheKey(8, "seven")]
	assert.True(t, missed, "a refused lookup is negatively cached")

	// Invalidate drops every org variant of the name, hits and misses alike;
	// other names keep their entries.
	reg.Invalidate("seven")
	for key := range reg.cache {
		assert.NotContains(t, key, "|seven", "no org variant of the invalidated name may stay cached")
	}
	assert.NotContains(t, reg.misses, templateCacheKey(8, "seven"))
	assert.Contains(t, reg.misses, templateCacheKey(PlatformScope, "missing"), "other names are untouched")
	assert.Contains(t, reg.cache, templateCacheKey(8, "global"))
}

// An unknown name used to reach the database on every request. Now it is
// answered from the negative cache for a short while.
func TestTemplateRegistry_UnknownNameIsNegativelyCached(t *testing.T) {
	t.Parallel()
	db := setupTemplateRegistryDB(t)
	require.NoError(t, db.Create(&model.PromptTemplate{
		Name: "real", SystemPrompt: "R", TargetFormat: "auto", Status: 1,
		VariablesSchema: datatypes.JSON(`[]`),
	}).Error)
	reg := NewTemplateRegistry(db)
	ctx := context.Background()

	queries := 0
	_ = db.Callback().Query().After("gorm:query").Register("test:count", func(*gorm.DB) { queries++ })
	for i := 0; i < 5; i++ {
		_, ok := reg.Get(ctx, "ghost", 7)
		assert.False(t, ok)
	}
	assert.Equal(t, 1, queries, "five lookups of an unknown name must cost one query")

	// A real template created under that name later becomes visible after
	// its negative entry is invalidated.
	require.NoError(t, db.Create(&model.PromptTemplate{Name: "ghost", SystemPrompt: "G", TargetFormat: "auto", Status: 1}).Error)
	_, ok := reg.Get(ctx, "ghost", 7)
	assert.False(t, ok, "inside the negative TTL the answer is still cached")
	reg.Invalidate("ghost")
	got, ok := reg.Get(ctx, "ghost", 7)
	require.True(t, ok)
	assert.Equal(t, "G", got.SystemPrompt)
}

// The negative cache is keyed by a name the caller picks, so unbounded it was
// memory any authenticated key could fill with unknown names.
func TestTemplateRegistry_MissCacheIsBounded(t *testing.T) {
	t.Parallel()
	db := setupTemplateRegistryDB(t)
	reg := NewTemplateRegistry(db)
	ctx := context.Background()

	for i := 0; i < templateMissMax+500; i++ {
		_, ok := reg.Get(ctx, "ghost-"+strconv.Itoa(i), 7)
		assert.False(t, ok)
	}
	assert.LessOrEqual(t, len(reg.misses), templateMissMax)

	// A name longer than any template can have costs neither a query nor an
	// entry.
	queries := 0
	_ = db.Callback().Query().After("gorm:query").Register("test:count", func(*gorm.DB) { queries++ })
	before := len(reg.misses)
	_, ok := reg.Get(ctx, strings.Repeat("x", templateNameMax+1), 7)
	assert.False(t, ok)
	assert.Equal(t, 0, queries)
	assert.Equal(t, before, len(reg.misses))
}
