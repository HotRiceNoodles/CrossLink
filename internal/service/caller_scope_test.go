package service

import (
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
)

func TestCallerScopeOf(t *testing.T) {
	orgID, teamID := int64(7), int64(5)
	key := &model.APIKey{ID: 11, OrgID: &orgID, TeamID: &teamID}
	assert.Equal(t, model.CallerScope{OrgID: 7, TeamID: 5, ProjectID: 9},
		CallerScopeOf(key, Attribution{ProjectID: 9}),
		"the org and team come off the key, the project off the attribution")

	// A key without a team: the team dimension is simply empty.
	solo := &model.APIKey{ID: 12, OrgID: &orgID}
	assert.Equal(t, model.CallerScope{OrgID: 7}, CallerScopeOf(solo, Attribution{}))

	assert.Equal(t, model.CallerScope{}, CallerScopeOf(nil, Attribution{ProjectID: 9}),
		"a playground call has no owner: no allocation covers it")
}
