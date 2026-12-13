package admin

import (
	"context"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
)

// mockTeamRepo implements TeamRepository for testing.
type mockTeamRepo struct {
	getByIDFn      func(ctx context.Context, id int64) (*model.Team, error)
	getMemberFn    func(ctx context.Context, teamID, userID int64) (*model.TeamMember, error)
	listByUserIDFn func(ctx context.Context, userID int64) ([]model.Team, error)
}

func (m *mockTeamRepo) GetByID(ctx context.Context, id int64) (*model.Team, error) {
	return m.getByIDFn(ctx, id)
}

func (m *mockTeamRepo) GetMember(ctx context.Context, teamID, userID int64) (*model.TeamMember, error) {
	return m.getMemberFn(ctx, teamID, userID)
}

func (m *mockTeamRepo) ListByUserID(ctx context.Context, userID int64) ([]model.Team, error) {
	return m.listByUserIDFn(ctx, userID)
}

// mockKeySvc implements KeyService for testing.
type mockKeySvc struct {
	getByIDFn             func(ctx context.Context, orgID int64, id int64) (*model.APIKey, error)
	listByCreatorFn       func(ctx context.Context, userID int64) ([]model.APIKey, error)
	listByCreatorScopedFn func(ctx context.Context, orgID, userID int64) ([]model.APIKey, error)
	disableByCreatorFn    func(ctx context.Context, orgID, creatorID int64) ([]model.APIKey, error)
	transferKeysFn        func(ctx context.Context, orgID int64, keyIDs []int64, targetUserID int64, targetUsername string, targetTeamID *int64) ([]model.APIKey, error)
	listFn                func(ctx context.Context, orgID int64) ([]model.APIKey, error)
	listByTeamFn          func(ctx context.Context, teamID int64) ([]model.APIKey, error)
	createFn              func(ctx context.Context, input *service.CreateKeyInput) (*service.CreateKeyResult, error)
	fileKeyFn             func(ctx context.Context, key *model.APIKey, projectID, applicationID *int64) error
	updateFn              func(ctx context.Context, key *model.APIKey) error
	deleteFn              func(ctx context.Context, id int64) error
	rotateFn              func(ctx context.Context, apiKeyID int64, gracePeriod time.Duration) (*service.RotateResult, error)
	regenerateFn          func(ctx context.Context, id int64) (*service.CreateKeyResult, error)
	importFn              func(ctx context.Context, input *service.ImportKeysInput) []service.ImportKeyResult
	listHashesFn          func(ctx context.Context, apiKeyID int64) ([]model.APIKeyHash, error)
}

func (m *mockKeySvc) GetByID(ctx context.Context, orgID int64, id int64) (*model.APIKey, error) {
	return m.getByIDFn(ctx, orgID, id)
}

func (m *mockKeySvc) ListByCreator(ctx context.Context, userID int64) ([]model.APIKey, error) {
	return m.listByCreatorFn(ctx, userID)
}

func (m *mockKeySvc) ListByCreatorScoped(ctx context.Context, orgID, userID int64) ([]model.APIKey, error) {
	if m.listByCreatorScopedFn != nil {
		return m.listByCreatorScopedFn(ctx, orgID, userID)
	}
	if m.listByCreatorFn != nil {
		return m.listByCreatorFn(ctx, userID)
	}
	return nil, nil
}

func (m *mockKeySvc) DisableByCreator(ctx context.Context, orgID, creatorID int64) ([]model.APIKey, error) {
	if m.disableByCreatorFn != nil {
		return m.disableByCreatorFn(ctx, orgID, creatorID)
	}
	return nil, nil
}

func (m *mockKeySvc) TransferKeys(ctx context.Context, orgID int64, keyIDs []int64, targetUserID int64, targetUsername string, targetTeamID *int64) ([]model.APIKey, error) {
	if m.transferKeysFn != nil {
		return m.transferKeysFn(ctx, orgID, keyIDs, targetUserID, targetUsername, targetTeamID)
	}
	return nil, nil
}

func (m *mockKeySvc) List(ctx context.Context, orgID int64) ([]model.APIKey, error) {
	return m.listFn(ctx, orgID)
}

func (m *mockKeySvc) ListByTeam(ctx context.Context, teamID int64) ([]model.APIKey, error) {
	return m.listByTeamFn(ctx, teamID)
}

func (m *mockKeySvc) Create(ctx context.Context, input *service.CreateKeyInput) (*service.CreateKeyResult, error) {
	return m.createFn(ctx, input)
}

func (m *mockKeySvc) FileKey(ctx context.Context, key *model.APIKey, projectID, applicationID *int64) error {
	return m.fileKeyFn(ctx, key, projectID, applicationID)
}

func (m *mockKeySvc) Update(ctx context.Context, key *model.APIKey) error {
	return m.updateFn(ctx, key)
}

func (m *mockKeySvc) Delete(ctx context.Context, id int64) error {
	return m.deleteFn(ctx, id)
}

func (m *mockKeySvc) Rotate(ctx context.Context, apiKeyID int64, gracePeriod time.Duration) (*service.RotateResult, error) {
	return m.rotateFn(ctx, apiKeyID, gracePeriod)
}

func (m *mockKeySvc) Regenerate(ctx context.Context, id int64) (*service.CreateKeyResult, error) {
	return m.regenerateFn(ctx, id)
}

func (m *mockKeySvc) Import(ctx context.Context, input *service.ImportKeysInput) []service.ImportKeyResult {
	return m.importFn(ctx, input)
}

func (m *mockKeySvc) ListHashes(ctx context.Context, apiKeyID int64) ([]model.APIKeyHash, error) {
	return m.listHashesFn(ctx, apiKeyID)
}

// mockProviderRepo implements ProviderRepository for testing.
type mockProviderRepo struct {
	listFn    func(ctx context.Context, orgID int64) ([]model.Provider, error)
	getByIDFn func(ctx context.Context, orgID, id int64) (*model.Provider, error)
	createFn  func(ctx context.Context, provider *model.Provider) error
	updateFn  func(ctx context.Context, provider *model.Provider) error
	deleteFn  func(ctx context.Context, id int64) error
}

func (m *mockProviderRepo) List(ctx context.Context, orgID int64) ([]model.Provider, error) {
	return m.listFn(ctx, orgID)
}

func (m *mockProviderRepo) GetByID(ctx context.Context, orgID, id int64) (*model.Provider, error) {
	return m.getByIDFn(ctx, orgID, id)
}

func (m *mockProviderRepo) Create(ctx context.Context, provider *model.Provider) error {
	return m.createFn(ctx, provider)
}

func (m *mockProviderRepo) Update(ctx context.Context, provider *model.Provider) error {
	return m.updateFn(ctx, provider)
}

func (m *mockProviderRepo) Delete(ctx context.Context, id int64) error {
	return m.deleteFn(ctx, id)
}

// mockProviderModelRepo implements ProviderModelRepository for testing.
type mockProviderModelRepo struct {
	countByProviderIDFn func(ctx context.Context, providerID int64) (int64, error)
	firstByProviderIDFn func(ctx context.Context, providerID int64) (*model.ProviderModel, error)
	listByProviderIDFn  func(ctx context.Context, providerID int64) ([]model.ProviderModel, error)
}

func (m *mockProviderModelRepo) CountByProviderID(ctx context.Context, providerID int64) (int64, error) {
	return m.countByProviderIDFn(ctx, providerID)
}

func (m *mockProviderModelRepo) FirstByProviderID(ctx context.Context, providerID int64) (*model.ProviderModel, error) {
	return m.firstByProviderIDFn(ctx, providerID)
}

func (m *mockProviderModelRepo) ListByProviderID(ctx context.Context, providerID int64) ([]model.ProviderModel, error) {
	if m.listByProviderIDFn != nil {
		return m.listByProviderIDFn(ctx, providerID)
	}
	return nil, nil
}
