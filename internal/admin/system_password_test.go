package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
)

// The current password of an account is the one that signs it in: the users
// row. The hash seeded at boot from admin.password (the .env value) is only
// its first password — the mandatory first-login change rewrites the users
// row alone — so a later change must not be verified against that seed.
func TestSystemChangePassword_VerifiesTheCurrentRow(t *testing.T) {
	t.Parallel()
	const seeded, first, second = "config-pass-001", "rotated-pass-002", "rotated-pass-003"
	db := setupLoginTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SystemSetting{}))
	u := seedLoginUser(t, db, "alice", seeded)
	u.ForcePasswordChange = true
	require.NoError(t, repository.NewUserRepo(db).Update(t.Context(), u))
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)

	// Boot: the config password's hash is persisted to system_settings and
	// cached in the config the handler is built with.
	cfg := config.AdminConfig{Username: "alice", Password: seeded, JWTSecret: "test-jwt-secret-0123456789abcdef-test", TokenExpiry: 1}
	LoadAdminPassword(db, &cfg)

	// First login: the mandatory change.
	c, w := newTestContext(t, http.MethodPost, "/admin/api/auth/change-forced-password", map[string]any{
		"current_password": seeded, "new_password": first, "confirm_password": first,
	})
	c.Set("user_id", u.ID)
	ChangeForcedPasswordHandler(repository.NewUserRepo(db), repository.NewRoleRepo(db), repository.NewOrgRepo(db), repository.NewTeamRepo(db), cfg, nil, cp)(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	h := &SystemHandler{db: db, cfg: &cfg}
	change := func(oldPassword string) *httptest.ResponseRecorder {
		c, w := newTestContext(t, http.MethodPost, "/admin/api/system/password", map[string]any{
			"old_password": oldPassword, "new_password": second,
		})
		setAdminContext(c, u.ID, u.RoleID, model.RoleAdmin)
		h.ChangePassword(c)
		return w
	}
	passwordIs := func(password string) bool {
		row, err := repository.NewUserRepo(db).GetByID(t.Context(), u.ID)
		require.NoError(t, err)
		return bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(password)) == nil
	}

	// The seeded password no longer signs in, so it must not authorize a change.
	w = change(seeded)
	assert.Equal(t, http.StatusForbidden, w.Code, "the config-file password is no longer the current one: %s", w.Body.String())
	assert.True(t, passwordIs(first), "a refused change leaves the account untouched")

	// The password set at first login does.
	w = change(first)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, passwordIs(second))
	assert.False(t, passwordIs(first))
}

// The same rule as on the self-service endpoint: a change must be a new password.
func TestSystemChangePassword_RejectsUnchangedPassword(t *testing.T) {
	t.Parallel()
	const seeded = "config-pass-001"
	db := setupLoginTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SystemSetting{}))
	u := seedLoginUser(t, db, "alice", seeded)
	cfg := config.AdminConfig{Username: "alice", Password: seeded}
	LoadAdminPassword(db, &cfg)
	h := &SystemHandler{db: db, cfg: &cfg}

	c, w := newTestContext(t, http.MethodPost, "/admin/api/system/password", map[string]any{
		"old_password": seeded, "new_password": seeded,
	})
	setAdminContext(c, u.ID, u.RoleID, model.RoleAdmin)
	h.ChangePassword(c)

	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), ErrPasswordUnchanged)
	row, err := repository.NewUserRepo(db).GetByID(t.Context(), u.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, row.TokenVersion)
}

// Every invalid request used to be reported as "new password must be at least
// 8 characters", a missing old password included.
func TestSystemChangePassword_ReportsWhyTheRequestIsRefused(t *testing.T) {
	t.Parallel()
	const seeded = "config-pass-001"
	db := setupLoginTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SystemSetting{}))
	u := seedLoginUser(t, db, "alice", seeded)
	cfg := config.AdminConfig{Username: "alice", Password: seeded}
	LoadAdminPassword(db, &cfg)
	h := &SystemHandler{db: db, cfg: &cfg}

	for _, tc := range []struct {
		name string
		body any
		code string
	}{
		{"no old password", map[string]any{"new_password": "rotated-pass-002"}, ErrOldPasswordRequired},
		{"new password too short", map[string]any{"old_password": seeded, "new_password": "1234567"}, ErrPasswordTooShort},
		{"new password too long", map[string]any{"old_password": seeded, "new_password": strings.Repeat("a", 73)}, ErrPasswordTooLong},
		{"malformed body", "{not json", ErrInvalidRequest},
	} {
		c, w := newTestContext(t, http.MethodPost, "/admin/api/system/password", tc.body)
		setAdminContext(c, u.ID, u.RoleID, model.RoleAdmin)
		h.ChangePassword(c)
		assert.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", tc.name, w.Body.String())
		assert.Contains(t, w.Body.String(), tc.code, tc.name)
	}

	row, err := repository.NewUserRepo(db).GetByID(t.Context(), u.ID)
	require.NoError(t, err)
	assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(seeded)), "the account is untouched")
	assert.Equal(t, 0, row.TokenVersion)
}
