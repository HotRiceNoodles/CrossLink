package service

import (
	"context"
	"errors"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A key issued through CreateWith belongs to the row extra writes beside it:
// both commit, or neither does. The key request claim relies on this — a
// request must never read claimed without its key, nor leave a key behind
// when the request itself slipped out from under it.
func TestKeyService_CreateWithCommitsOrRollsBackWithExtra(t *testing.T) {
	svc, db := setupFilingTestService(t) // the project table too, for the filing refusal below
	require.NoError(t, db.AutoMigrate(&model.KeyRequest{}))
	ctx := context.Background()

	// keys, hashes, requests
	counts := func() [3]int64 {
		var out [3]int64
		require.NoError(t, db.Model(&model.APIKey{}).Count(&out[0]).Error)
		require.NoError(t, db.Model(&model.APIKeyHash{}).Count(&out[1]).Error)
		require.NoError(t, db.Model(&model.KeyRequest{}).Count(&out[2]).Error)
		return out
	}

	// The extra write lands with the key, and sees the key's stored id.
	var seenID int64
	claimed, err := svc.CreateWith(ctx, &CreateKeyInput{Name: "claimed", OrgID: 1, CreatedByID: 7}, func(tx *gorm.DB, created *CreateKeyResult) error {
		seenID = created.ID
		return tx.Create(&model.KeyRequest{OrgID: 1, ProjectID: 3, Name: "claimed", Status: model.KeyRequestClaimed, CreatedBy: 7, APIKeyID: &created.ID}).Error
	})
	require.NoError(t, err)
	assert.Equal(t, claimed.ID, seenID, "extra sees the stored id")
	assert.NotEmpty(t, claimed.APIKey)
	var request model.KeyRequest
	require.NoError(t, db.First(&request, "name = ?", "claimed").Error)
	assert.Equal(t, &claimed.ID, request.APIKeyID)
	assert.Equal(t, [3]int64{1, 1, 1}, counts())

	// When extra refuses, the key row and its hash roll back with it.
	refused := errors.New("request already processed")
	_, err = svc.CreateWith(ctx, &CreateKeyInput{Name: "rolled-back", OrgID: 1, CreatedByID: 7}, func(tx *gorm.DB, created *CreateKeyResult) error {
		return refused
	})
	require.ErrorIs(t, err, refused)
	assert.Equal(t, [3]int64{1, 1, 1}, counts(), "the refused key is not left behind")

	// A filing the key cannot take refuses before extra runs at all.
	_, err = svc.CreateWith(ctx, &CreateKeyInput{Name: "unfiled", OrgID: 1, ProjectID: idPtr(9999)}, func(tx *gorm.DB, created *CreateKeyResult) error {
		t.Error("extra must not run for a key that cannot be filed")
		return nil
	})
	require.ErrorIs(t, err, ErrProjectUnavailable)
	assert.Equal(t, [3]int64{1, 1, 1}, counts())
}
