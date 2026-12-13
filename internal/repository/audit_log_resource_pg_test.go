package repository

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/crosslink/internal/model"
)

// A capability's change log is one query: its own rows and its members' rows
// share the capability's id as resource_id and differ only in resource_type.
func TestAuditLogRepo_ResourceIDFilter_Postgres(t *testing.T) {
	db, dia := setupAuditPGDB(t)
	repo := NewAuditLogRepo(db, dia)
	ctx := context.Background()
	now := time.Now()
	row := func(action, resourceType, resourceID string) *model.AuditLog {
		return &model.AuditLog{UserID: 1, Username: "u", Action: action, ResourceType: resourceType, ResourceID: resourceID, ResourceName: "n", Status: "success", CreatedAt: now}
	}
	require.NoError(t, repo.CreateBatch(ctx, []*model.AuditLog{
		row("capability:create", "capability", "7"),
		row("capability:update", "capability", "7"),
		row("capability:create", "capability_member", "7"),
		row("capability:delete", "capability_member", "7"),
		row("capability:create", "capability", "17"), // shares a prefix, not the id
		row("capability:create", "capability_member", "8"),
	}))

	for _, tc := range []struct {
		filter AuditFilter
		want   int64
	}{
		{AuditFilter{ResourceID: "7"}, 4},
		{AuditFilter{ResourceID: "7", ResourceType: "capability"}, 2},
		{AuditFilter{ResourceID: "7", ResourceType: "capability_member"}, 2},
		{AuditFilter{ResourceID: "17"}, 1},
		{AuditFilter{ResourceID: "8"}, 1},
		{AuditFilter{ResourceID: "missing"}, 0},
		{AuditFilter{}, 6}, // no filter: every row
	} {
		_, total, err := repo.List(ctx, tc.filter)
		require.NoError(t, err)
		assert.Equal(t, tc.want, total, "filter %+v", tc.filter)
	}
}
