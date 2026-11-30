package admin

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// newKeyHandler creates a KeyHandler with all mocks initialized.
// rdb and auditSvc are always nil (not needed for these tests).
func newKeyHandler(
	keySvc *mockKeySvc,
	teamRepo *mockTeamRepo,
) *KeyHandler {
	return &KeyHandler{
		keySvc:   keySvc,
		teamRepo: teamRepo,
		rdb:      nil,
		auditSvc: nil,
	}
}

// defaultKeyMocks returns KeyHandler dependencies with permissive defaults.
func defaultKeyMocks() (*mockKeySvc, *mockTeamRepo) {
	keySvc := &mockKeySvc{
		getByIDFn: func(ctx context.Context, orgID int64, id int64) (*model.APIKey, error) {
			uid := id * 10
			return &model.APIKey{ID: id, Name: "test-key", CreatedByID: testInt64Ptr(uid)}, nil
		},
		listByCreatorFn: func(ctx context.Context, userID int64) ([]model.APIKey, error) {
			return nil, nil
		},
		listFn: func(ctx context.Context, orgID int64) ([]model.APIKey, error) {
			return nil, nil
		},
		listByTeamFn: func(ctx context.Context, teamID int64) ([]model.APIKey, error) {
			return nil, nil
		},
		createFn: func(ctx context.Context, input *service.CreateKeyInput) (*service.CreateKeyResult, error) {
			return &service.CreateKeyResult{APIKey: "cl-testkey", KeyPrefix: "cl-te"}, nil
		},
		updateFn: func(ctx context.Context, key *model.APIKey) error {
			return nil
		},
		deleteFn: func(ctx context.Context, id int64) error {
			return nil
		},
		rotateFn: func(ctx context.Context, apiKeyID int64, gracePeriod time.Duration) (*service.RotateResult, error) {
			return &service.RotateResult{NewKey: "cl-rotated", KeyPrefix: "cl-ro"}, nil
		},
		regenerateFn: func(ctx context.Context, id int64) (*service.CreateKeyResult, error) {
			return &service.CreateKeyResult{APIKey: "cl-regen", KeyPrefix: "cl-re"}, nil
		},
		importFn: func(ctx context.Context, input *service.ImportKeysInput) []service.ImportKeyResult {
			return nil
		},
		listHashesFn: func(ctx context.Context, apiKeyID int64) ([]model.APIKeyHash, error) {
			return nil, nil
		},
	}
	teamRepo := &mockTeamRepo{
		getByIDFn: func(ctx context.Context, id int64) (*model.Team, error) {
			return &model.Team{ID: id}, nil
		},
		getMemberFn: func(ctx context.Context, teamID, userID int64) (*model.TeamMember, error) {
			return &model.TeamMember{ID: 1, TeamID: teamID, UserID: userID}, nil
		},
		listByUserIDFn: func(ctx context.Context, userID int64) ([]model.Team, error) {
			return nil, nil
		},
	}
	return keySvc, teamRepo
}

// --- Create tests ---

// --- Import tests ---

func TestKeyHandler_Import_PerItemResultsAndPlaintextNotInResponse(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	keySvc.importFn = func(ctx context.Context, input *service.ImportKeysInput) []service.ImportKeyResult {
		return []service.ImportKeyResult{
			{Index: 0, Name: "app-1", Status: service.ImportStatusCreated, KeyPrefix: "sk-abc", KeyID: 11},
			{Index: 1, Status: service.ImportStatusDuplicate, ExistingKeyID: 11, Reason: "key already registered on this gateway"},
			{Index: 2, Status: service.ImportStatusInvalid, Reason: "key too short (min 16 chars)"},
		}
	}
	h := newKeyHandler(keySvc, nil)

	body := map[string]any{
		"keys": []map[string]any{
			{"key": "sk-vendor-key-aaaaaaaaaa", "vendor": "openai", "name": "app-1"},
			{"key": "sk-vendor-key-aaaaaaaaaa", "vendor": "openai"},
			{"key": "sk-short", "vendor": "openai"},
		},
	}
	c, w := newTestContext(t, http.MethodPost, "/api/v1/keys/import", body)
	setAdminContext(c, 1, 1, "admin")

	h.Import(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	var resp struct {
		Data struct {
			Created int                       `json:"created"`
			Results []service.ImportKeyResult `json:"results"`
		} `json:"data"`
	}
	decodeResponse(t, w, &resp)
	if resp.Data.Created != 1 {
		t.Errorf("created = %d, want 1", resp.Data.Created)
	}
	if len(resp.Data.Results) != 3 {
		t.Fatalf("results len = %d, want 3", len(resp.Data.Results))
	}
	if resp.Data.Results[0].Status != service.ImportStatusCreated {
		t.Errorf("results[0].status = %s, want created", resp.Data.Results[0].Status)
	}
	if resp.Data.Results[1].Status != service.ImportStatusDuplicate {
		t.Errorf("results[1].status = %s, want duplicate", resp.Data.Results[1].Status)
	}
	// Plaintext keys must never be echoed back in the result payload.
	if s := w.Body.String(); strings.Contains(s, "sk-vendor-key-aaaaaaaaaa") {
		t.Errorf("response body leaks plaintext key: %s", w.Body.String())
	}
}

// Audit #3: the imported key's team must come from the session, like Create.
// It used to be taken per item from the request body, so any holder of
// key:import could park a key in another tenant's team.
func TestKeyHandler_Import_TeamComesFromSessionNotBody(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	var got *service.ImportKeysInput
	keySvc.importFn = func(ctx context.Context, input *service.ImportKeysInput) []service.ImportKeyResult {
		got = input
		return nil
	}
	h := newKeyHandler(keySvc, nil)

	body := map[string]any{
		"keys": []map[string]any{
			// A foreign team id in the body: unknown fields are ignored.
			{"key": "sk-vendor-key-cccccccccc", "team_id": 999},
		},
	}
	c, w := newTestContext(t, http.MethodPost, "/api/v1/keys/import", body)
	setAdminContext(c, 1, 1, model.RoleMember)
	c.Set("org_id", int64(7))
	c.Set("team_id", int64(7))

	h.Import(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusOK, w.Body.String())
	}
	if got == nil {
		t.Fatal("import service was not called")
	}
	if got.OrgID != 7 || got.TeamID != 7 {
		t.Errorf("import scoped to org=%d team=%d, want the session's org=7 team=7 (body team_id must be ignored)", got.OrgID, got.TeamID)
	}
}

func TestKeyHandler_Import_EmptyBatchRejected(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	h := newKeyHandler(keySvc, nil)

	c, w := newTestContext(t, http.MethodPost, "/api/v1/keys/import", map[string]any{"keys": []map[string]any{}})
	setAdminContext(c, 1, 1, "admin")

	h.Import(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
}

func TestKeyHandler_Create_InvalidBudgetPeriod(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	h := newKeyHandler(keySvc, nil)

	body := map[string]any{
		"name":          "test-key",
		"budget_period": "yearly",
	}
	c, w := newTestContext(t, http.MethodPost, "/api/v1/keys", body)
	setAdminContext(c, 1, 1, "admin")

	h.Create(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
	var resp map[string]any
	decodeResponse(t, w, &resp)
	if resp["error_code"] != ErrBudgetPeriodInvalid {
		t.Errorf("error_code = %v, want %s", resp["error_code"], ErrBudgetPeriodInvalid)
	}
}

func TestKeyHandler_Create_NegativeBudget(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	h := newKeyHandler(keySvc, nil)

	body := map[string]any{
		"name":       "test-key",
		"max_budget": -10.0,
	}
	c, w := newTestContext(t, http.MethodPost, "/api/v1/keys", body)
	setAdminContext(c, 1, 1, "admin")

	h.Create(c)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
	var resp map[string]any
	decodeResponse(t, w, &resp)
	if resp["error_code"] != ErrBudgetNegative {
		t.Errorf("error_code = %v, want %s", resp["error_code"], ErrBudgetNegative)
	}
}

func TestKeyHandler_Create_Success(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	h := newKeyHandler(keySvc, nil)

	body := map[string]any{
		"name":          "test-key",
		"budget_period": "monthly",
		"max_budget":    100.0,
	}
	c, w := newTestContext(t, http.MethodPost, "/api/v1/keys", body)
	setAdminContext(c, 1, 1, "admin")

	h.Create(c)

	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusCreated)
	}
	var resp map[string]any
	decodeResponse(t, w, &resp)
	data, ok := resp["data"].(map[string]any)
	if !ok {
		t.Fatal("response missing 'data' key")
	}
	if data["key"] == nil {
		t.Error("expected key in response data")
	}
}

// --- Update ownership tests ---

func TestKeyHandler_Update_NonOwnerForbidden(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	// Key created by user 10, but request is from user 42 (non-admin, no team)
	keySvc.getByIDFn = func(ctx context.Context, orgID int64, id int64) (*model.APIKey, error) {
		return &model.APIKey{
			ID:          id,
			Name:        "owned-key",
			CreatedByID: testInt64Ptr(10),
			TeamID:      nil, // no team — ownership is based on CreatedByID
		}, nil
	}
	h := newKeyHandler(keySvc, nil)

	body := map[string]any{
		"tpm_limit": 1000,
	}
	c, w := newTestContext(t, http.MethodPut, "/api/v1/keys/1", body)
	// user_id=42, role=user — not admin, not the creator
	setAdminContext(c, 42, 2, "user")
	setPathParams(c, gin.Params{{Key: "id", Value: "1"}})

	h.Update(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusForbidden)
	}
	var resp map[string]any
	decodeResponse(t, w, &resp)
	if resp["error_code"] != ErrInsufficientPermissions {
		t.Errorf("error_code = %v, want %s", resp["error_code"], ErrInsufficientPermissions)
	}
}

func TestKeyHandler_Update_OwnerSuccess(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	// Key created by user 10, request from same user
	keySvc.getByIDFn = func(ctx context.Context, orgID int64, id int64) (*model.APIKey, error) {
		return &model.APIKey{
			ID:          id,
			Name:        "owned-key",
			CreatedByID: testInt64Ptr(10),
			TeamID:      nil,
		}, nil
	}
	h := newKeyHandler(keySvc, nil)

	body := map[string]any{
		"tpm_limit": 1000,
	}
	c, w := newTestContext(t, http.MethodPut, "/api/v1/keys/1", body)
	// user_id=10 — matches CreatedByID
	setAdminContext(c, 10, 2, "user")
	setPathParams(c, gin.Params{{Key: "id", Value: "1"}})

	h.Update(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
}

// --- Delete ownership tests ---

func TestKeyHandler_Delete_Success(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	// Key created by user 10, request from same user
	keySvc.getByIDFn = func(ctx context.Context, orgID int64, id int64) (*model.APIKey, error) {
		return &model.APIKey{
			ID:          id,
			Name:        "owned-key",
			CreatedByID: testInt64Ptr(10),
			TeamID:      nil,
		}, nil
	}
	h := newKeyHandler(keySvc, nil)

	c, w := newTestContext(t, http.MethodDelete, "/api/v1/keys/1", nil)
	// user_id=10 — matches CreatedByID
	setAdminContext(c, 10, 2, "user")
	setPathParams(c, gin.Params{{Key: "id", Value: "1"}})

	h.Delete(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	var resp map[string]any
	decodeResponse(t, w, &resp)
	if resp["data"] != "deleted" {
		t.Errorf("data = %v, want 'deleted'", resp["data"])
	}
}

func TestKeyHandler_Delete_NonOwnerForbidden(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	// Key created by user 10, request from user 42 (non-admin)
	keySvc.getByIDFn = func(ctx context.Context, orgID int64, id int64) (*model.APIKey, error) {
		return &model.APIKey{
			ID:          id,
			Name:        "owned-key",
			CreatedByID: testInt64Ptr(10),
			TeamID:      nil,
		}, nil
	}
	h := newKeyHandler(keySvc, nil)

	c, w := newTestContext(t, http.MethodDelete, "/api/v1/keys/1", nil)
	// user_id=42 — not admin, not the creator
	setAdminContext(c, 42, 2, "user")
	setPathParams(c, gin.Params{{Key: "id", Value: "1"}})

	h.Delete(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusForbidden)
	}
	var resp map[string]any
	decodeResponse(t, w, &resp)
	if resp["error_code"] != ErrInsufficientPermissions {
		t.Errorf("error_code = %v, want %s", resp["error_code"], ErrInsufficientPermissions)
	}
}

func TestKeyHandler_Delete_TeamMemberAllowed(t *testing.T) {
	t.Parallel()
	keySvc, teamRepo := defaultKeyMocks()
	// Key belongs to team 5, user 42 is a member of that team
	teamID := int64(5)
	keySvc.getByIDFn = func(ctx context.Context, orgID int64, id int64) (*model.APIKey, error) {
		return &model.APIKey{
			ID:          id,
			Name:        "team-key",
			CreatedByID: testInt64Ptr(10),
			TeamID:      &teamID,
		}, nil
	}
	// teamRepo.GetMember returns successfully — user 42 is a member
	teamRepo.getMemberFn = func(ctx context.Context, teamID, userID int64) (*model.TeamMember, error) {
		return &model.TeamMember{ID: 1, TeamID: teamID, UserID: userID}, nil
	}
	h := newKeyHandler(keySvc, teamRepo)

	c, w := newTestContext(t, http.MethodDelete, "/api/v1/keys/1", nil)
	setAdminContext(c, 42, 2, "user")
	setPathParams(c, gin.Params{{Key: "id", Value: "1"}})

	h.Delete(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestKeyHandler_Delete_TeamNonMemberForbidden(t *testing.T) {
	t.Parallel()
	keySvc, teamRepo := defaultKeyMocks()
	// Key belongs to team 5, user 42 is NOT a member
	teamID := int64(5)
	keySvc.getByIDFn = func(ctx context.Context, orgID int64, id int64) (*model.APIKey, error) {
		return &model.APIKey{
			ID:          id,
			Name:        "team-key",
			CreatedByID: testInt64Ptr(10),
			TeamID:      &teamID,
		}, nil
	}
	// teamRepo.GetMember returns error — user 42 is not a member
	teamRepo.getMemberFn = func(ctx context.Context, teamID, userID int64) (*model.TeamMember, error) {
		return nil, errors.New("not a member")
	}
	h := newKeyHandler(keySvc, teamRepo)

	c, w := newTestContext(t, http.MethodDelete, "/api/v1/keys/1", nil)
	setAdminContext(c, 42, 2, "user")
	setPathParams(c, gin.Params{{Key: "id", Value: "1"}})

	h.Delete(c)

	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusForbidden)
	}
	var resp map[string]any
	decodeResponse(t, w, &resp)
	if resp["error_code"] != ErrInsufficientPermissions {
		t.Errorf("error_code = %v, want %s", resp["error_code"], ErrInsufficientPermissions)
	}
}

func TestKeyHandler_Delete_NotFound(t *testing.T) {
	t.Parallel()
	keySvc, _ := defaultKeyMocks()
	keySvc.getByIDFn = func(ctx context.Context, orgID int64, id int64) (*model.APIKey, error) {
		return nil, errors.New("not found")
	}
	h := newKeyHandler(keySvc, nil)

	c, w := newTestContext(t, http.MethodDelete, "/api/v1/keys/999", nil)
	setAdminContext(c, 1, 1, "admin")
	setPathParams(c, gin.Params{{Key: "id", Value: "999"}})

	h.Delete(c)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusNotFound)
	}
	var resp map[string]any
	decodeResponse(t, w, &resp)
	if resp["error_code"] != ErrKeyNotFound {
		t.Errorf("error_code = %v, want %s", resp["error_code"], ErrKeyNotFound)
	}
}
