package service

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/require"
)

func TestAttributionOf(t *testing.T) {
	t.Parallel()

	holder, project, application, teamID, costCenter := int64(7), int64(3), int64(4), int64(5), int64(9)
	key := &model.APIKey{CreatedByID: &holder, ProjectID: &project, ApplicationID: &application, TeamID: &teamID}
	team := &model.Team{CostCenterID: &costCenter}

	t.Run("signed-in caller wins over the key holder", func(t *testing.T) {
		t.Parallel()
		a := AttributionOf(key, team, 42)
		require.Equal(t, Attribution{UserID: 42, ProjectID: 3, ApplicationID: 4, CostCenterID: 9}, a)
	})

	t.Run("the key holder stands in when nobody is signed in", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, int64(7), AttributionOf(key, team, 0).UserID)
	})

	t.Run("a key without a team bills to no cost center", func(t *testing.T) {
		t.Parallel()
		a := AttributionOf(key, nil, 0)
		require.Zero(t, a.CostCenterID, "the team lookup failing leaves the cost center out")
		require.Equal(t, Attribution{UserID: 7, ProjectID: 3, ApplicationID: 4}, a)
	})

	t.Run("a signed-in call without a key is the caller alone", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, Attribution{UserID: 42}, AttributionOf(nil, team, 42))
	})

	t.Run("nothing to attribute", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, Attribution{}, AttributionOf(&model.APIKey{}, &model.Team{}, 0))
	})
}

func TestBuildUsageLog_Attribution(t *testing.T) {
	t.Parallel()

	log := buildUsageLog(&UsageEntry{UserID: 5, ApplicationID: 2, CostCenterID: 3})
	require.NotNil(t, log.UserID)
	require.Equal(t, int64(5), *log.UserID)
	// Zero stays NULL: the column reads "no such owner", never a fabricated 0.
	require.Nil(t, log.ProjectID)
	require.NotNil(t, log.ApplicationID)
	require.Equal(t, int64(2), *log.ApplicationID)
	require.NotNil(t, log.CostCenterID)
	require.Equal(t, int64(3), *log.CostCenterID)
}

// The disk spool serializes the whole entry as one JSON line: a row replayed
// after a restart must come back with the attribution it was submitted with.
func TestUsageEntry_AttributionSurvivesTheSpoolLine(t *testing.T) {
	t.Parallel()

	line, err := json.Marshal(&UsageEntry{RouteType: "openai", UserID: 5, ProjectID: 1, ApplicationID: 2, CostCenterID: 3})
	require.NoError(t, err)
	var back UsageEntry
	require.NoError(t, json.Unmarshal(line, &back))
	require.Equal(t, "openai", back.RouteType)
	require.Equal(t, Attribution{UserID: 5, ProjectID: 1, ApplicationID: 2, CostCenterID: 3},
		Attribution{UserID: back.UserID, ProjectID: back.ProjectID, ApplicationID: back.ApplicationID, CostCenterID: back.CostCenterID})
}
