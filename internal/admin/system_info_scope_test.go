package admin

// Audit #31: /system/info and /system/readiness answer every signed-in
// viewer. The first returned the platform admin's username — half of the
// platform login — and the second the deployment figures behind its checks
// (provider, key and plaintext-secret counts, timezone names).

import (
	"net/http"
	"testing"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rolesForScopeTests covers the role the endpoints special-case and two that
// they must not.
var rolesForScopeTests = []struct {
	name    string
	role    string
	isAdmin bool
}{
	{"platform admin", model.RoleAdmin, true},
	{"member", model.RoleMember, false},
	{"custom role", "auditor", false},
}

func TestSystemInfo_AdminUsernameOnlyForPlatformAdmin(t *testing.T) {
	t.Parallel()
	for _, tc := range rolesForScopeTests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := NewSystemHandler(setupLoginTestDB(t), nil,
				config.AdminConfig{Username: "platform-admin", TokenExpiry: 12}, nil, nil, nil, nil, nil)

			c, w := newTestContext(t, http.MethodGet, "/admin/api/system/info", nil)
			setAdminContext(c, 1, 1, tc.role)
			h.Info(c)
			require.Equal(t, http.StatusOK, w.Code)

			var resp struct {
				Data map[string]any `json:"data"`
			}
			decodeResponse(t, w, &resp)
			username, present := resp.Data["admin_username"]
			assert.Equal(t, tc.isAdmin, present, "admin_username in the response")
			if tc.isAdmin {
				assert.Equal(t, "platform-admin", username)
			}
			assert.Equal(t, "ok", resp.Data["db_status"], "deployment health stays visible to everyone")
		})
	}
}

func TestReadinessHandler_CheckDetailsOnlyForPlatformAdmin(t *testing.T) {
	t.Parallel()
	for _, tc := range rolesForScopeTests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := setupReadinessTestDB(t)
			require.NoError(t, db.Create(&model.Provider{
				Name: "p", DisplayName: "p", AdapterType: "openai_compatible",
				BaseURL: "https://api.openai.com/v1", APIKey: "k", Status: 1,
			}).Error)
			h := NewReadinessHandler(newReadinessCheckerForTest(db, nil))

			c, w := newTestContext(t, http.MethodGet, "/admin/api/system/readiness", nil)
			setAdminContext(c, 1, 1, tc.role)
			h.Report(c)
			require.Equal(t, http.StatusOK, w.Code)

			var resp struct {
				Data ReadinessReport `json:"data"`
			}
			decodeResponse(t, w, &resp)
			require.NotEmpty(t, resp.Data.Checks)

			// What the dashboard banner and the setup wizard read is there for everyone.
			assert.NotZero(t, resp.Data.Summary)
			assert.Equal(t, len(resp.Data.Checks),
				resp.Data.Summary.Danger+resp.Data.Summary.Warn+resp.Data.Summary.Info+resp.Data.Summary.OK)
			enc := findCheck(&resp.Data, "encryption_key")
			require.NotNil(t, enc)
			assert.NotNil(t, enc.UiGenerationAllowed)
			assert.NotEmpty(t, resp.Data.Tier)

			providers := findCheck(&resp.Data, "providers_configured")
			require.NotNil(t, providers)
			if tc.isAdmin {
				// JSON numbers decode as float64.
				assert.Equal(t, map[string]any{"provider_count": float64(1)}, providers.DetailParams)
				assert.NotEmpty(t, providers.TitleKey, "the settings page lists the checks with their texts")
				return
			}
			assert.Nil(t, providers.DetailParams, "provider counts are the platform admin's")
			assert.Empty(t, providers.TitleKey)
			for _, check := range resp.Data.Checks {
				assert.Nil(t, check.DetailParams, "check %q", check.ID)
				assert.Empty(t, check.DetailKey, "check %q", check.ID)
				assert.Empty(t, check.FixHintKey, "check %q", check.ID)
				assert.Empty(t, check.FixAction, "check %q", check.ID)
				assert.Contains(t, []string{SeverityDanger, SeverityWarn, SeverityInfo, SeverityOK}, check.Severity, "check %q", check.ID)
			}
		})
	}
}
