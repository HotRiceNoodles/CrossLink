package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/crosslink/internal/model"
)

// Audit rows are stored in UTC; a caller that leaves CreatedAt zero (the PAT
// audit middleware does) must not end up with a process-zone timestamp.
func TestAuditService_LogStampsZeroCreatedAtInUTC(t *testing.T) {
	s := &AuditService{ch: make(chan *model.AuditLog, 2)}

	before := time.Now().UTC()
	s.Log(&model.AuditLog{Action: "pat:request", ResourceType: "pat"})
	got := <-s.ch
	assert.Equal(t, time.UTC, got.CreatedAt.Location())
	assert.False(t, got.CreatedAt.Before(before))

	own := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s.Log(&model.AuditLog{Action: "key:update", ResourceType: "key", CreatedAt: own})
	assert.True(t, (<-s.ch).CreatedAt.Equal(own), "a timestamp the caller set is kept")
}
