package admin

// Audit #32: an unknown username cost one cut-price bcrypt comparison while a
// wrong password cost a full-price one plus the stand-in, so the response
// time told an attacker which accounts exist. A legacy SHA-256 row was just
// as telling: the comparison against it returns at once.

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/crypto"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

func TestDummyHashMatchesWorkingCost(t *testing.T) {
	t.Parallel()
	cost, err := bcrypt.Cost(dummyHash)
	require.NoError(t, err)
	assert.Equal(t, bcryptCost, cost)
	assert.False(t, verifyPassword("anything-at-all", string(dummyHash)), "the stand-in never matches a submitted password")
}

// Not parallel: it measures wall-clock time and runs while the parallel
// tests of the package are parked.
func TestLoginHandler_FailureCostDoesNotRevealTheUsername(t *testing.T) {
	db := setupLoginTestDB(t)
	role := model.Role{Name: model.RoleAdmin}
	require.NoError(t, db.Create(&role).Error)
	// The bcrypt row is generated at the working cost, like a real one.
	bcryptRow, err := bcrypt.GenerateFromPassword([]byte("correct-password"), bcryptCost)
	require.NoError(t, err)
	legacy := sha256.Sum256([]byte("correct-password"))
	for _, u := range []model.User{
		{Username: "bcrypt-user", PasswordHash: string(bcryptRow), DisplayName: "b", RoleID: role.ID, Status: 1},
		{Username: "legacy-user", PasswordHash: hex.EncodeToString(legacy[:]), DisplayName: "l", RoleID: role.ID, Status: 1},
	} {
		require.NoError(t, db.Create(&u).Error)
	}

	cfg := config.AdminConfig{Username: "admin", Password: "unused", JWTSecret: "test-secret", TokenExpiry: 1}
	cp, _ := crypto.NewProvider("standard")
	h := adminLoginHandlerForTest(repository.NewUserRepo(db), repository.NewRoleRepo(db), cfg, cp, nil)

	// Fastest of a few attempts: load only ever adds time.
	fastest := func(username string) time.Duration {
		best := time.Duration(1 << 62)
		for i := 0; i < 3; i++ {
			start := time.Now()
			w := callLogin(t, h, map[string]any{"username": username, "password": "wrong-password"})
			require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
			if d := time.Since(start); d < best {
				best = d
			}
		}
		return best
	}
	wrong := fastest("bcrypt-user")
	for _, username := range []string{"no-such-user", "legacy-user"} {
		ratio := float64(fastest(username)) / float64(wrong)
		assert.InDelta(t, 1.0, ratio, 0.4, "a failed login for %q must cost what a wrong password costs", username)
	}
}
