package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A key's project and application are checked before anything is written: the
// application must belong to the chosen project, both must be active rows of
// the key's own organization, and a rejected filing leaves no key behind.

func setupFilingTestService(t *testing.T) (*KeyService, *gorm.DB) {
	t.Helper()
	svc, db := setupKeyTestService(t)
	require.NoError(t, db.AutoMigrate(&model.Project{}, &model.Application{}))
	return svc, db
}

func idPtr(v int64) *int64 { return &v }

func TestKeyFiling_CreateStoresTheRequestedPair(t *testing.T) {
	t.Parallel()
	svc, db := setupFilingTestService(t)
	ctx := context.Background()
	project := model.Project{OrgID: 1, Name: "mobile", CreatedByID: 1}
	require.NoError(t, db.Create(&project).Error)
	app := model.Application{OrgID: 1, ProjectID: project.ID, Name: "mobile-chat", CreatedByID: 1}
	require.NoError(t, db.Create(&app).Error)

	cases := []struct {
		name                 string
		project, application *int64
		wantProject, wantApp *int64
	}{
		{name: "project only", project: idPtr(project.ID), wantProject: idPtr(project.ID)},
		{name: "a lone application brings its project", application: idPtr(app.ID), wantProject: idPtr(project.ID), wantApp: idPtr(app.ID)},
		{name: "both, in agreement", project: idPtr(project.ID), application: idPtr(app.ID), wantProject: idPtr(project.ID), wantApp: idPtr(app.ID)},
		{name: "nothing asked", project: idPtr(0), application: idPtr(0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := svc.Create(ctx, &CreateKeyInput{Name: "k-" + tc.name, OrgID: 1, ProjectID: tc.project, ApplicationID: tc.application})
			require.NoError(t, err)

			var key model.APIKey
			require.NoError(t, db.First(&key, result.ID).Error)
			assert.Equal(t, tc.wantProject, key.ProjectID)
			assert.Equal(t, tc.wantApp, key.ApplicationID)
			assert.Equal(t, tc.wantProject, result.ProjectID, "the result reports the filing as stored")
			assert.Equal(t, tc.wantApp, result.ApplicationID)
		})
	}
}

func TestKeyFiling_CreateRejectsWhatAKeyCannotPointAt(t *testing.T) {
	t.Parallel()
	svc, db := setupFilingTestService(t)
	ctx := context.Background()

	project := model.Project{OrgID: 1, Name: "mobile", CreatedByID: 1}
	require.NoError(t, db.Create(&project).Error)
	app := model.Application{OrgID: 1, ProjectID: project.ID, Name: "mobile-chat", CreatedByID: 1}
	require.NoError(t, db.Create(&app).Error)
	elsewhere := model.Project{OrgID: 2, Name: "mobile", CreatedByID: 1}
	require.NoError(t, db.Create(&elsewhere).Error)
	// Status 0 is written after the insert: a zero Status on Create is left
	// to the column default, which is 1.
	disabled := model.Project{OrgID: 1, Name: "disabled", CreatedByID: 1}
	require.NoError(t, db.Create(&disabled).Error)
	require.NoError(t, db.Model(&disabled).Update("status", 0).Error)
	deleted := model.Project{OrgID: 1, Name: "deleted", CreatedByID: 1}
	require.NoError(t, db.Create(&deleted).Error)
	require.NoError(t, db.Delete(&deleted).Error)
	offlineApp := model.Application{OrgID: 1, ProjectID: project.ID, Name: "offline", CreatedByID: 1}
	require.NoError(t, db.Create(&offlineApp).Error)
	require.NoError(t, db.Model(&offlineApp).Update("status", 0).Error)

	cases := []struct {
		name                 string
		project, application *int64
		want                 error
	}{
		{name: "application of another project", project: idPtr(elsewhere.ID), application: idPtr(app.ID), want: ErrFilingMismatch},
		{name: "missing project", project: idPtr(9999), want: ErrProjectUnavailable},
		{name: "disabled project", project: idPtr(disabled.ID), want: ErrProjectUnavailable},
		{name: "deleted project", project: idPtr(deleted.ID), want: ErrProjectUnavailable},
		{name: "disabled application", application: idPtr(offlineApp.ID), want: ErrApplicationUnavailable},
		{name: "project of another organization", project: idPtr(elsewhere.ID), want: ErrFilingCrossOrg},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Create(ctx, &CreateKeyInput{Name: "k-" + tc.name, OrgID: 1, ProjectID: tc.project, ApplicationID: tc.application})
			require.ErrorIs(t, err, tc.want)
		})
	}

	t.Run("key without an organization", func(t *testing.T) {
		_, err := svc.Create(ctx, &CreateKeyInput{Name: "k-orgless", ProjectID: idPtr(project.ID)})
		require.ErrorIs(t, err, ErrFilingCrossOrg)
	})

	var count int64
	require.NoError(t, db.Model(&model.APIKey{}).Count(&count).Error)
	assert.Zero(t, count, "a rejected filing writes no key")
}

func TestFileKey_FollowsTheProject(t *testing.T) {
	t.Parallel()
	svc, db := setupFilingTestService(t)
	ctx := context.Background()

	mobile := model.Project{OrgID: 1, Name: "mobile", CreatedByID: 1}
	require.NoError(t, db.Create(&mobile).Error)
	web := model.Project{OrgID: 1, Name: "web", CreatedByID: 1}
	require.NoError(t, db.Create(&web).Error)
	chat := model.Application{OrgID: 1, ProjectID: mobile.ID, Name: "chat", CreatedByID: 1}
	require.NoError(t, db.Create(&chat).Error)
	portal := model.Application{OrgID: 1, ProjectID: web.ID, Name: "portal", CreatedByID: 1}
	require.NoError(t, db.Create(&portal).Error)

	var created int
	filed := func(t *testing.T) *model.APIKey {
		created++
		key := &model.APIKey{Name: "k", KeyHash: fmt.Sprintf("hash-%d", created), OrgID: idPtr(1), ProjectID: idPtr(mobile.ID), ApplicationID: idPtr(chat.ID)}
		require.NoError(t, db.Create(key).Error)
		return key
	}
	reload := func(t *testing.T, key *model.APIKey) model.APIKey {
		var got model.APIKey
		require.NoError(t, db.First(&got, key.ID).Error)
		return got
	}

	t.Run("a request without filing fields leaves the key alone", func(t *testing.T) {
		key := filed(t)
		require.NoError(t, svc.FileKey(ctx, key, nil, nil))
		assert.Equal(t, idPtr(mobile.ID), key.ProjectID)
		assert.Equal(t, idPtr(chat.ID), key.ApplicationID)
	})

	t.Run("0 clears both", func(t *testing.T) {
		key := filed(t)
		require.NoError(t, svc.FileKey(ctx, key, idPtr(0), nil))
		assert.Nil(t, key.ProjectID)
		assert.Nil(t, key.ApplicationID)
	})

	t.Run("a changed project drops the application that was left behind", func(t *testing.T) {
		key := filed(t)
		require.NoError(t, svc.FileKey(ctx, key, idPtr(web.ID), nil))
		assert.Equal(t, idPtr(web.ID), key.ProjectID)
		assert.Nil(t, key.ApplicationID)
	})

	t.Run("a lone application brings its project", func(t *testing.T) {
		key := filed(t)
		require.NoError(t, svc.FileKey(ctx, key, nil, idPtr(portal.ID)))
		assert.Equal(t, idPtr(web.ID), key.ProjectID)
		assert.Equal(t, idPtr(portal.ID), key.ApplicationID)
	})

	t.Run("a rejected filing leaves the key as it was", func(t *testing.T) {
		key := filed(t)
		err := svc.FileKey(ctx, key, idPtr(web.ID), idPtr(chat.ID))
		require.ErrorIs(t, err, ErrFilingMismatch)
		assert.Equal(t, idPtr(mobile.ID), key.ProjectID)
		assert.Equal(t, idPtr(chat.ID), key.ApplicationID)
	})

	t.Run("an unfiled key can be filed later", func(t *testing.T) {
		created++
		key := &model.APIKey{Name: "k-plain", KeyHash: fmt.Sprintf("hash-%d", created), OrgID: idPtr(1)}
		require.NoError(t, db.Create(key).Error)
		require.NoError(t, svc.FileKey(ctx, key, idPtr(mobile.ID), idPtr(chat.ID)))
		require.NoError(t, svc.Update(ctx, key))
		got := reload(t, key)
		assert.Equal(t, idPtr(mobile.ID), got.ProjectID)
		assert.Equal(t, idPtr(chat.ID), got.ApplicationID)
	})
}
