package admin

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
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
