package admin

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
)

// The two routing labels (000141 §2.1) on provider create/update: unknown
// values are rejected writes; on update, absent keeps the stored label and an
// explicit "" clears it; the audit detail names a zone change without any
// credential detail.
func TestProviderHandler_Create_Labels(t *testing.T) {
	var saved *model.Provider
	repo, _ := defaultProviderMocks()
	repo.createFn = func(ctx context.Context, p *model.Provider) error {
		cp := *p
		saved = &cp
		p.ID = 1
		return nil
	}
	h := newProviderHandler(repo, nil)

	c, w := newTestContext(t, http.MethodPost, "/api/v1/providers", map[string]any{
		"name": "local-gpu", "display_name": "Owned", "adapter_type": "openai", "base_url": "https://api.openai.com/v1",
		"compute_zone": "internal_owned", "data_classification": "confidential",
	})
	setAdminContext(c, 1, 1, "admin")
	h.Create(c)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body: %s", w.Code, w.Body.String())
	}
	if saved == nil || saved.ComputeZone != "internal_owned" || saved.DataClassification != "confidential" {
		t.Fatalf("created row = %+v", saved)
	}
	if got := w.Body.String(); !containsStr(got, `"compute_zone":"internal_owned"`) {
		t.Fatalf("response body misses the label: %s", got)
	}
}

func TestProviderHandler_Create_LabelsDefaultEmpty(t *testing.T) {
	var saved *model.Provider
	repo, _ := defaultProviderMocks()
	repo.createFn = func(ctx context.Context, p *model.Provider) error {
		cp := *p
		saved = &cp
		p.ID = 1
		return nil
	}
	h := newProviderHandler(repo, nil)

	c, w := newTestContext(t, http.MethodPost, "/api/v1/providers", map[string]any{
		"name": "plain", "display_name": "P", "adapter_type": "openai", "base_url": "https://api.openai.com/v1",
	})
	setAdminContext(c, 1, 1, "admin")
	h.Create(c)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body: %s", w.Code, w.Body.String())
	}
	if saved == nil || saved.ComputeZone != "" || saved.DataClassification != "" {
		t.Fatalf("unlabeled create = %+v, want empty labels", saved)
	}
}

func TestProviderHandler_Create_UnknownLabelsRejected(t *testing.T) {
	cases := []struct{ name, field, value string }{
		{"unknown zone", "compute_zone", "on_prem"},
		{"unknown classification", "data_classification", "top_secret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			created := false
			repo, _ := defaultProviderMocks()
			repo.createFn = func(ctx context.Context, p *model.Provider) error {
				created = true
				p.ID = 1
				return nil
			}
			h := newProviderHandler(repo, nil)
			body := map[string]any{
				"name": "p", "display_name": "P", "adapter_type": "openai", "base_url": "https://api.openai.com/v1",
				tc.field: tc.value,
			}
			c, w := newTestContext(t, http.MethodPost, "/api/v1/providers", body)
			setAdminContext(c, 1, 1, "admin")
			h.Create(c)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body: %s", w.Code, w.Body.String())
			}
			if created {
				t.Fatal("a rejected label write must not reach the repository")
			}
		})
	}
}

func TestProviderHandler_Update_Labels(t *testing.T) {
	stored := &model.Provider{ID: 7, Name: "dual", DisplayName: "D", AdapterType: "openai", Status: 1,
		ComputeZone: "external_cloud", DataClassification: "internal"}
	var saved *model.Provider
	repo, _ := defaultProviderMocks()
	repo.getByIDFn = func(ctx context.Context, orgID, id int64) (*model.Provider, error) {
		cp := *stored
		return &cp, nil
	}
	repo.updateFn = func(ctx context.Context, p *model.Provider) error {
		cp := *p
		saved = &cp
		return nil
	}
	h := newProviderHandler(repo, nil)

	// Absent fields = unchanged.
	c, w := newTestContext(t, http.MethodPut, "/api/v1/providers/7", map[string]any{
		"display_name": "Renamed",
	})
	setAdminContext(c, 1, 1, "admin")
	setPathParams(c, gin.Params{{Key: "id", Value: "7"}})
	h.Update(c)
	if w.Code != http.StatusOK {
		t.Fatalf("absent-labels update status = %d, body: %s", w.Code, w.Body.String())
	}
	if saved == nil || saved.ComputeZone != "external_cloud" || saved.DataClassification != "internal" {
		t.Fatalf("absent patch changed the labels: %+v", saved)
	}

	// "" clears, a value replaces.
	c, w = newTestContext(t, http.MethodPut, "/api/v1/providers/7", map[string]any{
		"compute_zone": "", "data_classification": "secret",
	})
	setAdminContext(c, 1, 1, "admin")
	setPathParams(c, gin.Params{{Key: "id", Value: "7"}})
	h.Update(c)
	if w.Code != http.StatusOK {
		t.Fatalf("clearing update status = %d, body: %s", w.Code, w.Body.String())
	}
	if saved == nil || saved.ComputeZone != "" || saved.DataClassification != "secret" {
		t.Fatalf("clear/replace patch = %+v", saved)
	}
}

func TestProviderHandler_Update_UnknownLabelsRejected(t *testing.T) {
	stored := &model.Provider{ID: 7, Name: "dual", DisplayName: "D", AdapterType: "openai", Status: 1,
		ComputeZone: "external_cloud"}
	updated := false
	repo, _ := defaultProviderMocks()
	repo.getByIDFn = func(ctx context.Context, orgID, id int64) (*model.Provider, error) {
		cp := *stored
		return &cp, nil
	}
	repo.updateFn = func(ctx context.Context, p *model.Provider) error { updated = true; return nil }
	h := newProviderHandler(repo, nil)

	c, w := newTestContext(t, http.MethodPut, "/api/v1/providers/7", map[string]any{"compute_zone": "self_hosted"})
	setAdminContext(c, 1, 1, "admin")
	setPathParams(c, gin.Params{{Key: "id", Value: "7"}})
	h.Update(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body: %s", w.Code, w.Body.String())
	}
	if updated {
		t.Fatal("a rejected label patch must not reach the repository")
	}
}

// The audit detail carries the two labels (plain enums, not secrets), so a
// before/after diff shows a zone change without credential detail.
func TestProviderAudit_LabelsPresent(t *testing.T) {
	p := &model.Provider{ID: 3, Name: "n", DisplayName: "N", AdapterType: "openai", Status: 1,
		BaseURL: "https://x", APIKey: "sk-super-secret",
		ComputeZone: "internal_owned", DataClassification: "secret"}
	m := sanitizeProviderFromModel(p)
	if m["compute_zone"] != "internal_owned" || m["data_classification"] != "secret" {
		t.Fatalf("audit map = %+v", m)
	}
	for k, v := range m {
		if s, ok := v.(string); ok && containsStr(s, "sk-super-secret") {
			t.Fatalf("audit key %q carries the api key", k)
		}
	}

	input := providerCreateInput{
		Name: "n", DisplayName: "N", AdapterType: "openai", BaseURL: "https://x", APIKey: "sk-input-key",
		ComputeZone: "external_cloud", DataClassification: "public",
	}
	m = sanitizeProviderMap(input)
	if m["compute_zone"] != "external_cloud" || m["data_classification"] != "public" {
		t.Fatalf("create audit map = %+v", m)
	}
	if m["api_key_length"] != len("sk-input-key") {
		t.Fatalf("create audit api_key_length = %v", m["api_key_length"])
	}
	for _, v := range m {
		if s, ok := v.(string); ok && containsStr(s, "sk-input-key") {
			t.Fatal("create audit map carries the raw api key")
		}
	}
}

func containsStr(s, sub string) bool { return strings.Contains(s, sub) }
