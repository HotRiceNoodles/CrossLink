package admin

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
)

// Audit #24: the self-service password change took only the new password, so
// anyone holding a session (stolen cookie, forged JWT) could set a password
// they know and keep the account. The current password is now required.
func TestChangeForcedPassword_RequiresCurrentPassword(t *testing.T) {
	t.Parallel()
	db := setupLoginTestDB(t)
	const oldPass, newPass = "old-pass-1234", "new-pass-5678"
	u := seedLoginUser(t, db, "alice", oldPass)
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	handler := ChangeForcedPasswordHandler(
		repository.NewUserRepo(db), repository.NewRoleRepo(db), repository.NewOrgRepo(db), repository.NewTeamRepo(db),
		config.AdminConfig{JWTSecret: "test-jwt-secret-0123456789abcdef-test", TokenExpiry: 1}, nil, cp,
	)

	call := func(body map[string]any) int {
		c, w := newTestContext(t, http.MethodPost, "/admin/api/auth/change-forced-password", body)
		c.Set("user_id", u.ID)
		handler(c)
		return w.Code
	}
	passwordIs := func(password string) bool {
		got, err := repository.NewUserRepo(db).GetByID(t.Context(), u.ID)
		require.NoError(t, err)
		return bcrypt.CompareHashAndPassword([]byte(got.PasswordHash), []byte(password)) == nil
	}

	// Missing current password.
	assert.Equal(t, http.StatusBadRequest, call(map[string]any{
		"new_password": newPass, "confirm_password": newPass,
	}))
	// Wrong current password: refused, and the account is untouched.
	assert.Equal(t, http.StatusForbidden, call(map[string]any{
		"current_password": "wrong-pass-0000", "new_password": newPass, "confirm_password": newPass,
	}))
	assert.True(t, passwordIs(oldPass), "a wrong current password must not change the account")

	// Correct current password: changed.
	assert.Equal(t, http.StatusOK, call(map[string]any{
		"current_password": oldPass, "new_password": newPass, "confirm_password": newPass,
	}))
	assert.True(t, passwordIs(newPass))
	assert.False(t, passwordIs(oldPass))

	// The old password no longer authorizes another change.
	assert.Equal(t, http.StatusForbidden, call(map[string]any{
		"current_password": oldPass, "new_password": "another-pass-90", "confirm_password": "another-pass-90",
	}))
}

// A caller without a session identity cannot change anyone's password.
func TestChangeForcedPassword_NoSessionIdentity(t *testing.T) {
	t.Parallel()
	db := setupLoginTestDB(t)
	seedLoginUser(t, db, "alice", "old-pass-1234")
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	handler := ChangeForcedPasswordHandler(
		repository.NewUserRepo(db), repository.NewRoleRepo(db), repository.NewOrgRepo(db), repository.NewTeamRepo(db),
		config.AdminConfig{JWTSecret: "test-jwt-secret-0123456789abcdef-test", TokenExpiry: 1}, nil, cp,
	)

	c, w := newTestContext(t, http.MethodPost, "/admin/api/auth/change-forced-password", map[string]any{
		"current_password": "old-pass-1234", "new_password": "new-pass-5678", "confirm_password": "new-pass-5678",
	})
	handler(c)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

// The first-login change exists to retire the seeded password — the one in the
// config file or the welcome mail. Re-entering it used to clear the flag.
func TestChangeForcedPassword_RejectsUnchangedPassword(t *testing.T) {
	t.Parallel()
	db := setupLoginTestDB(t)
	const seeded = "config-pass-001"
	u := seedLoginUser(t, db, "alice", seeded)
	u.ForcePasswordChange = true
	require.NoError(t, repository.NewUserRepo(db).Update(t.Context(), u))
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	handler := ChangeForcedPasswordHandler(
		repository.NewUserRepo(db), repository.NewRoleRepo(db), repository.NewOrgRepo(db), repository.NewTeamRepo(db),
		config.AdminConfig{JWTSecret: "test-jwt-secret-0123456789abcdef-test", TokenExpiry: 1}, nil, cp,
	)

	c, w := newTestContext(t, http.MethodPost, "/admin/api/auth/change-forced-password", map[string]any{
		"current_password": seeded, "new_password": seeded, "confirm_password": seeded,
	})
	c.Set("user_id", u.ID)
	handler(c)

	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), ErrPasswordUnchanged)

	// Nothing moved: the seeded password is still the one in use.
	row, err := repository.NewUserRepo(db).GetByID(t.Context(), u.ID)
	require.NoError(t, err)
	assert.True(t, row.ForcePasswordChange)
	assert.Equal(t, 0, row.TokenVersion)
}

// The change used to write the whole row back as it was read, half a second
// of bcrypt earlier: an edit made to the same user in that window — a
// disablement, a role change, a profile edit — was silently undone.
func TestChangeForcedPassword_WritesOnlyThePasswordColumns(t *testing.T) {
	t.Parallel()
	db := setupLoginTestDB(t)
	const oldPass, newPass = "old-pass-1234", "new-pass-5678"
	u := seedLoginUser(t, db, "alice", oldPass)
	u.ForcePasswordChange = true
	require.NoError(t, repository.NewUserRepo(db).Update(t.Context(), u))
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	handler := ChangeForcedPasswordHandler(
		repository.NewUserRepo(db), repository.NewRoleRepo(db), repository.NewOrgRepo(db), repository.NewTeamRepo(db),
		config.AdminConfig{JWTSecret: "test-jwt-secret-0123456789abcdef-test", TokenExpiry: 1}, nil, cp,
	)

	// Edit the row between the handler's read and its write.
	var editErr error
	edited := false
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:edit_mid_flight", func(tx *gorm.DB) {
		if edited {
			return
		}
		edited = true
		editErr = tx.Session(&gorm.Session{SkipHooks: true}).
			Exec("UPDATE users SET status = 0, display_name = ? WHERE id = ?", "renamed mid-flight", u.ID).Error
	}))
	t.Cleanup(func() { _ = db.Callback().Update().Remove("test:edit_mid_flight") })

	c, w := newTestContext(t, http.MethodPost, "/admin/api/auth/change-forced-password", map[string]any{
		"current_password": oldPass, "new_password": newPass, "confirm_password": newPass,
	})
	c.Set("user_id", u.ID)
	handler(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.True(t, edited, "the edit must land between the read and the write")
	require.NoError(t, editErr)

	row, err := repository.NewUserRepo(db).GetByID(t.Context(), u.ID)
	require.NoError(t, err)
	assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(newPass)))
	assert.False(t, row.ForcePasswordChange)
	assert.Equal(t, 1, row.TokenVersion)
	assert.Equal(t, int16(0), row.Status, "a disablement in flight is not undone")
	assert.Equal(t, "renamed mid-flight", row.DisplayName)
}

// This endpoint is the one every role can reach: the pages that change the
// signed-in password post here.
func TestChangeForcedPassword_ServesNonAdminRoles(t *testing.T) {
	t.Parallel()
	db := setupLoginTestDB(t)
	const oldPass, newPass = "old-pass-1234", "new-pass-5678"
	memberRole := model.Role{Name: model.RoleMember}
	require.NoError(t, db.Create(&memberRole).Error)
	hash, err := bcrypt.GenerateFromPassword([]byte(oldPass), bcrypt.MinCost)
	require.NoError(t, err)
	u := &model.User{Username: "bob", PasswordHash: string(hash), DisplayName: "bob", RoleID: memberRole.ID, Status: 1}
	require.NoError(t, db.Create(u).Error)
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	handler := ChangeForcedPasswordHandler(
		repository.NewUserRepo(db), repository.NewRoleRepo(db), repository.NewOrgRepo(db), repository.NewTeamRepo(db),
		config.AdminConfig{JWTSecret: "test-jwt-secret-0123456789abcdef-test", TokenExpiry: 1}, nil, cp,
	)

	c, w := newTestContext(t, http.MethodPost, "/admin/api/auth/change-forced-password", map[string]any{
		"current_password": oldPass, "new_password": newPass, "confirm_password": newPass,
	})
	c.Set("user_id", u.ID)
	handler(c)

	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	row, err := repository.NewUserRepo(db).GetByID(t.Context(), u.ID)
	require.NoError(t, err)
	assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(newPass)))
}

// bcrypt hashes 72 bytes and refuses anything longer; that refusal used to
// surface as a 500. And eight is a count of characters: three CJK characters
// are three, not the nine bytes they take.
func TestChangeForcedPassword_RefusesUnusableNewPassword(t *testing.T) {
	t.Parallel()
	db := setupLoginTestDB(t)
	const oldPass = "old-pass-1234"
	u := seedLoginUser(t, db, "alice", oldPass)
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	handler := ChangeForcedPasswordHandler(
		repository.NewUserRepo(db), repository.NewRoleRepo(db), repository.NewOrgRepo(db), repository.NewTeamRepo(db),
		config.AdminConfig{JWTSecret: "test-jwt-secret-0123456789abcdef-test", TokenExpiry: 1}, nil, cp,
	)

	for _, tc := range []struct{ name, password, code string }{
		{"73 bytes", strings.Repeat("a", 73), ErrPasswordTooLong},
		{"25 CJK characters, 75 bytes", strings.Repeat("密", 25), ErrPasswordTooLong},
		{"3 CJK characters, 9 bytes", strings.Repeat("密", 3), ErrInvalidRequest},
	} {
		c, w := newTestContext(t, http.MethodPost, "/admin/api/auth/change-forced-password", map[string]any{
			"current_password": oldPass, "new_password": tc.password, "confirm_password": tc.password,
		})
		c.Set("user_id", u.ID)
		handler(c)
		assert.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", tc.name, w.Body.String())
		assert.Contains(t, w.Body.String(), tc.code, tc.name)
	}

	row, err := repository.NewUserRepo(db).GetByID(t.Context(), u.ID)
	require.NoError(t, err)
	assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(oldPass)), "the account is untouched")
}

// An account provisioned by SSO has no password to check against. "Current
// password is incorrect" sent its user looking for a typo.
func TestChangeForcedPassword_AccountWithoutPassword(t *testing.T) {
	t.Parallel()
	db := setupLoginTestDB(t)
	memberRole := model.Role{Name: model.RoleMember}
	require.NoError(t, db.Create(&memberRole).Error)
	carol := &model.User{Username: "carol", DisplayName: "carol", RoleID: memberRole.ID, Status: 1}
	require.NoError(t, db.Create(carol).Error)
	cp, err := crypto.NewProvider("standard")
	require.NoError(t, err)
	handler := ChangeForcedPasswordHandler(
		repository.NewUserRepo(db), repository.NewRoleRepo(db), repository.NewOrgRepo(db), repository.NewTeamRepo(db),
		config.AdminConfig{JWTSecret: "test-jwt-secret-0123456789abcdef-test", TokenExpiry: 1}, nil, cp,
	)

	c, w := newTestContext(t, http.MethodPost, "/admin/api/auth/change-forced-password", map[string]any{
		"current_password": "any-pass-0000", "new_password": "new-pass-5678", "confirm_password": "new-pass-5678",
	})
	c.Set("user_id", carol.ID)
	handler(c)

	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), ErrPasswordNotSet)
}
