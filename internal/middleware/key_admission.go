package middleware

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// KeyValidator validates a raw API key against the database.
// *service.KeyService implements this interface.
type KeyValidator interface {
	Validate(ctx context.Context, rawKey string) (*model.APIKey, error)
}

// KeyAdmissionCode identifies why an active API key was denied by the shared
// post-lookup admission checks.
type KeyAdmissionCode string

const (
	KeyDenyOrgDisabled       KeyAdmissionCode = "org_disabled"
	KeyDenyIPBinding         KeyAdmissionCode = "ip_binding_denied"
	KeyDenyTimeWindowInvalid KeyAdmissionCode = "time_window_invalid"
	KeyDenyTimeWindow        KeyAdmissionCode = "time_window_denied"
)

// KeyAdmissionDenial is the canonical denial verdict returned by CheckKeyAdmission.
type KeyAdmissionDenial struct {
	Code       KeyAdmissionCode
	Message    string
	RetryAfter string // optional Retry-After header value (seconds)
}

// KeyAdmissionPolicies bundles every post-lookup policy enforced on an active
// database API key. Gateway Auth, debug replay, and MCPAuth all invoke
// CheckKeyAdmission with this struct so policy ordering, fail-closed handling,
// metrics, and audit warnings stay identical across all three entry points.
type KeyAdmissionPolicies struct {
	OrgStatus OrgStatusChecker
	IP        service.IPPolicy
	Window    service.KeyWindowPolicy
	Surface   string // log label: "gateway" | "replay" | "mcp"
}

// CheckKeyAdmission enforces all post-lookup policies on an active database API
// key in a single canonical order:
//  1. Organization disablement (disabled tenant -> denied)
//  2. Client IP binding (address not permitted -> denied)
//  3. Allowed time windows (outside window or invalid policy -> fail-closed denied)
//
// Returns nil when the key is admitted.
func CheckKeyAdmission(c *gin.Context, key *model.APIKey, p KeyAdmissionPolicies) *KeyAdmissionDenial {
	if key == nil {
		return nil
	}

	// 1. Tenant disablement boundary: key's org status != 1 -> 403.
	// Query miss (org == nil) is treated as unknown, matching rate-limit policy.
	if p.OrgStatus != nil && key.OrgID != nil && *key.OrgID != 0 {
		if org := p.OrgStatus.Get(c.Request.Context(), *key.OrgID); org != nil && org.Status != 1 {
			return &KeyAdmissionDenial{
				Code:    KeyDenyOrgDisabled,
				Message: "organization is disabled",
			}
		}
	}

	// 2. IP binding (Pro/Enterprise; NoopPolicy / nil in Community is a no-op).
	if p.IP != nil {
		if err := p.IP.Check(key, c.ClientIP(), ParseAcceptLang(c.GetHeader("Accept-Language"))); err != nil {
			allowedCount := 0
			if len(key.AllowedIPs) > 0 {
				var ips []string
				if json.Unmarshal(key.AllowedIPs, &ips) == nil {
					allowedCount = len(ips)
				}
			}
			args := []any{
				"key_id", key.ID,
				"key_prefix", key.KeyPrefix,
				"client_ip", c.ClientIP(),
				"allowed_count", allowedCount,
			}
			if p.Surface != "" {
				args = append([]any{"surface", p.Surface}, args...)
			}
			slog.Warn("ip binding denied", args...)
			return &KeyAdmissionDenial{
				Code:    KeyDenyIPBinding,
				Message: "forbidden",
			}
		}
	}

	// 3. Time-window admission (docs/design/api-key-time-window-control.md):
	// fail-closed on invalid or non-conforming policy verdicts.
	if p.Window != nil {
		if err := p.Window.Check(key, time.Now()); err != nil {
			var twe *service.TimeWindowError
			if !errors.As(err, &twe) {
				twe = &service.TimeWindowError{Invalid: true}
			}
			if twe.Invalid {
				RecordTimeWindowDenial("invalid")
				slog.Error("time window policy invalid (fail-closed)",
					"surface", p.Surface, "key_id", key.ID, "key_prefix", key.KeyPrefix, "err", err)
				return &KeyAdmissionDenial{
					Code:    KeyDenyTimeWindowInvalid,
					Message: "api key time-window policy is invalid; contact an administrator",
				}
			}
			RecordTimeWindowDenial("denied")
			msg := "API key is outside its allowed time windows."
			retryAfter := ""
			if !twe.NextOpen.IsZero() {
				msg = fmt.Sprintf("API key is outside its allowed time windows. Next open at %s.", FormatWallClock(twe.NextOpen, twe.TZ))
				if wait := time.Until(twe.NextOpen); wait > 0 {
					if wait > 24*time.Hour {
						wait = 24 * time.Hour // cap: extremely long closures must not pin clients
					}
					retryAfter = strconv.Itoa(int(wait.Seconds() + 0.5))
				}
			}
			return &KeyAdmissionDenial{
				Code:       KeyDenyTimeWindow,
				Message:    msg,
				RetryAfter: retryAfter,
			}
		}
	}

	return nil
}

// KeyAuthStatus is the outcome classification returned by AuthenticateAPIKey.
type KeyAuthStatus int

const (
	KeyAuthOKDatabase KeyAuthStatus = iota
	KeyAuthOKConfig
	KeyAuthMissing
	KeyAuthInvalid
	KeyAuthExpired
	KeyAuthBackendUnavailable
	KeyAuthDenied
)

// KeyAuthOutcome carries the credential and admission verdict for a request.
type KeyAuthOutcome struct {
	Status KeyAuthStatus
	Key    *model.APIKey       // populated for KeyAuthOKDatabase and KeyAuthDenied
	Denial *KeyAdmissionDenial // populated for KeyAuthDenied
}

// KeyAuthConfig configures the shared API-key authentication pipeline used by
// gateway Auth and MCPAuth.
type KeyAuthConfig struct {
	ConfigAuthKey string
	Validator     KeyValidator
	RDB           *redis.Client
	Policies      KeyAdmissionPolicies
}

// AuthenticateAPIKey executes the canonical API-key authentication sequence:
// extract header -> validate DB key -> CheckKeyAdmission -> handle backend/expiry
// errors -> constant-time fallback to config auth key -> auth-failure accounting.
//
// Callers only translate the returned outcome into their surface-specific HTTP
// response and Gin context keys; security semantics stay identical everywhere.
func AuthenticateAPIKey(c *gin.Context, cfg KeyAuthConfig) KeyAuthOutcome {
	apiKey := extractAPIKey(c)
	if apiKey == "" {
		return KeyAuthOutcome{Status: KeyAuthMissing}
	}

	if cfg.Validator != nil {
		key, err := cfg.Validator.Validate(c.Request.Context(), apiKey)
		if err == nil && key != nil {
			if denial := CheckKeyAdmission(c, key, cfg.Policies); denial != nil {
				return KeyAuthOutcome{Status: KeyAuthDenied, Key: key, Denial: denial}
			}
			clearAuthFailuresAfterSuccess(c, cfg.RDB)
			return KeyAuthOutcome{Status: KeyAuthOKDatabase, Key: key}
		}
		if errors.Is(err, service.ErrAuthUnavailable) {
			// Authentication BACKEND failure — NOT a credential verdict; never
			// count toward the per-IP auth-failure lock.
			return KeyAuthOutcome{Status: KeyAuthBackendUnavailable}
		}
		if errors.Is(err, service.ErrKeyExpired) {
			return KeyAuthOutcome{Status: KeyAuthExpired}
		}
	}

	// Fallback to config auth key (no expiration or per-key restrictions).
	if cfg.ConfigAuthKey != "" && subtle.ConstantTimeCompare([]byte(apiKey), []byte(cfg.ConfigAuthKey)) == 1 {
		args := []any{"ip", c.ClientIP()}
		if cfg.Policies.Surface != "" {
			args = append([]any{"surface", cfg.Policies.Surface}, args...)
		}
		slog.Warn("gateway request authenticated via config auth key (not a database key); consider migrating to database-managed API keys", args...)
		clearAuthFailuresAfterSuccess(c, cfg.RDB)
		return KeyAuthOutcome{Status: KeyAuthOKConfig}
	}

	RecordAuthFailure(cfg.RDB, c.ClientIP(), apiKey, 15*time.Minute, "")
	return KeyAuthOutcome{Status: KeyAuthInvalid}
}

// clearAuthFailuresAfterSuccess forgets, once a request authenticated, the
// failures its own credential had piled up at this address: a key that was
// fixed in the meantime must not stay refused for failures that are no longer
// happening. The Redis DEL goes out only when there is something to delete —
// the limiter read the count on the way in.
//
// The OTHER credentials the address had rejected are not forgotten. A success
// proves only that the caller holds one valid key — which is exactly what
// someone trying keys holds too. Any success used to clear them, so
// alternating one valid key with guessed ones kept the address below its limit
// forever: the lock never came. They now expire with their window. An address
// is refused only when that many DIFFERENT credentials were rejected from it
// inside one window — a stale key in a batch job, or a few misconfigured
// clients, never add up to that.
func clearAuthFailuresAfterSuccess(c *gin.Context, rdb *redis.Client) {
	credential := extractAPIKey(c)
	if credential == "" {
		return
	}
	n, known := c.Get(ctxAuthFailPair)
	if !known || n.(int) > 0 {
		addr, digest := rateLimitAddr(c.ClientIP()), credentialDigest(credential)
		authFailFallback.clear(authFailPairFallbackKey("", addr, digest))
		if rdb != nil {
			rdb.Del(context.Background(), authFailCredKey("", addr, digest))
		}
	}
}
