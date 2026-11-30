package admin

// Server-side session revocation (audit #15). Logout used to only clear the
// cookie and nothing ever invalidated a token: a stolen admin_token stayed
// valid after the victim logged out, and the near-expiry auto-refresh kept
// renewing it for as long as it was used. Two layers close that:
//
//   - users.token_version — bumping the row revokes every token issued to the
//     user before the bump (password change, privilege loss, disablement);
//   - a Redis denylist keyed by session id (jti) for single-session logout.
//     The auto-refresh reuses the jti, so refreshed copies stay revoked.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

const sessionRevokedKeyPrefix = "session_revoked:"

// revokeSession adds a session id (jti) to the denylist for the remaining
// lifetime of the tokens carrying it. Without Redis nothing is stored — the
// token-version check is then the only revocation layer.
func revokeSession(ctx context.Context, rdb *redis.Client, sessionID string, ttl time.Duration) {
	if rdb == nil || sessionID == "" || ttl <= 0 {
		return
	}
	if err := rdb.Set(ctx, sessionRevokedKeyPrefix+sessionID, 1, ttl).Err(); err != nil {
		slog.Warn("session revocation store failed", "error", err)
	}
}

// sessionIsRevoked reports whether a session id is on the denylist. A Redis
// error reads as "not revoked" (fail open): the token-version check still
// covers password-change and disablement revocations.
func sessionIsRevoked(ctx context.Context, rdb *redis.Client, sessionID string) bool {
	n, err := rdb.Exists(ctx, sessionRevokedKeyPrefix+sessionID).Result()
	if err != nil {
		slog.Warn("session revocation lookup failed", "error", err)
		return false
	}
	return n > 0
}

// revokeSessionOfToken revokes the session a signed token belongs to; the
// identity it names is returned for the audit trail. Only a token that
// passes the signature check is honoured, and an already-expired one needs
// no entry.
func revokeSessionOfToken(ctx context.Context, rdb *redis.Client, cfg config.AdminConfig, tokenStr string) (userID int64, username string) {
	claims := &Claims{}
	token, err := jwt.ParseWithClaims(tokenStr, claims, func(t *jwt.Token) (any, error) {
		switch t.Method.Alg() {
		case "HS256", "HS384", "HS512", "HMACSM3":
		default:
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return []byte(cfg.JWTSecret), nil
	})
	if err != nil || !token.Valid {
		return 0, ""
	}
	if claims.ExpiresAt != nil {
		revokeSession(ctx, rdb, claims.ID, time.Until(claims.ExpiresAt.Time))
	}
	return claims.UserID, claims.Username
}

// BumpTokenVersion revokes every session of a user: tokens carry the version
// at issue time and stop validating once the row moves on. Call it in the
// same step as the change that motivates it (password change, role loss,
// disablement).
func BumpTokenVersion(ctx context.Context, db *gorm.DB, userID int64) error {
	return db.WithContext(ctx).Model(&model.User{}).Where("id = ?", userID).
		UpdateColumn("token_version", gorm.Expr("token_version + 1")).Error
}

// RevokeUserCredentials ends every session AND every personal access token of
// a user. Call it whenever the user loses rights — role change, disablement,
// deletion, password reset — so nothing issued under the old rights outlives
// them (audits #11 / #15).
func RevokeUserCredentials(ctx context.Context, db *gorm.DB, userID int64) error {
	if err := BumpTokenVersion(ctx, db, userID); err != nil {
		return err
	}
	return service.NewPatService(repository.NewPatTokenRepo(db)).RevokeAllForUser(ctx, userID)
}
