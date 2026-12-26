package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// OrgStatusChecker resolves an org's live status for the gateway key path
// (tenant disablement enforcement). OrgCache satisfies it; nil disables the check.
type OrgStatusChecker interface {
	Get(ctx context.Context, orgID int64) *model.Organization
}

func writeGatewayAdmissionDenial(c *gin.Context, denial *KeyAdmissionDenial) {
	if denial.RetryAfter != "" {
		c.Header("Retry-After", denial.RetryAfter)
	}
	errType := "permission_error"
	switch denial.Code {
	case KeyDenyTimeWindowInvalid:
		errType = "time_window_invalid"
	case KeyDenyTimeWindow:
		errType = "time_window_denied"
	}
	writeGatewayError(c, http.StatusForbidden, errType, denial.Message)
}

// NOTE: This middleware enforces IP-based rate limiting on failed authentication attempts.
// If an IP exceeds the failure threshold, it is blocked before any key validation attempt.
func Auth(authKey string, keySvc *service.KeyService, rdb *redis.Client, policy service.IPPolicy, windowPolicy service.KeyWindowPolicy, orgStatus OrgStatusChecker) gin.HandlerFunc {
	var validator KeyValidator
	if keySvc != nil {
		validator = keySvc
	}
	replayPolicies := KeyAdmissionPolicies{
		OrgStatus: orgStatus,
		IP:        policy,
		Window:    windowPolicy,
		Surface:   "replay",
	}
	authCfg := KeyAuthConfig{
		ConfigAuthKey: authKey,
		Validator:     validator,
		RDB:           rdb,
		Policies: KeyAdmissionPolicies{
			OrgStatus: orgStatus,
			IP:        policy,
			Window:    windowPolicy,
			Surface:   "gateway",
		},
	}

	return func(c *gin.Context) {
		// IP-based auth-failure blocking is enforced by the AuthFailureLimit
		// middleware (mounted on the gateway group). Failure counting is done
		// solely by AuthenticateAPIKey on the failure path.

		// Admin debug replay: the replay handler (internal/admin/debug.go)
		// loopback-calls this same process with a single-use X-Replay-Token
		// minted by MintReplayToken, re-running a logged request as its
		// original key (keys are stored hashed; the plaintext is unrecoverable,
		// so a by-ID path is the only option). The TOKEN is the security
		// boundary — never the source address: behind a same-host reverse proxy
		// (the documented nginx setup) every external client arrives with a
		// loopback RemoteAddr while server.trusted_proxies is unset, so
		// isLocalhost is kept as defense-in-depth only. Key ownership is
		// org-checked at mint time; expiry, status, and all key admission
		// policies are enforced via the shared CheckKeyAdmission path.
		if token := c.GetHeader("X-Replay-Token"); token != "" && isLocalhost(c.ClientIP()) && keySvc != nil {
			if keyID, ok := redeemReplayToken(token); ok {
				key, err := keySvc.GetByID(c.Request.Context(), 0, keyID)
				if err == nil && key != nil && key.Status == 1 &&
					(key.ExpiresAt == nil || key.ExpiresAt.After(time.Now())) {
					if denial := CheckKeyAdmission(c, key, replayPolicies); denial != nil {
						writeGatewayAdmissionDenial(c, denial)
						return
					}
					c.Set("api_key", key)
					c.Set("api_key_id", key.ID)
					c.Set("team_id", key.TeamID)
					c.Next()
					return
				}
			}
		}

		outcome := AuthenticateAPIKey(c, authCfg)
		switch outcome.Status {
		case KeyAuthOKDatabase:
			c.Set("api_key", outcome.Key)
			c.Set("api_key_id", outcome.Key.ID)
			c.Next()
		case KeyAuthOKConfig:
			c.Next()
		case KeyAuthMissing:
			writeGatewayError(c, http.StatusUnauthorized, "authentication_error",
				"missing API key: send it as 'Authorization: Bearer <key>' or in the 'x-api-key' header")
		case KeyAuthDenied:
			// Preserve key attribution for downstream usage logging on IP/window denials.
			if outcome.Key != nil && outcome.Denial.Code != KeyDenyOrgDisabled {
				c.Set("api_key", outcome.Key)
				c.Set("api_key_id", outcome.Key.ID)
			}
			writeGatewayAdmissionDenial(c, outcome.Denial)
		case KeyAuthBackendUnavailable:
			c.Header("Retry-After", "2")
			writeGatewayError(c, http.StatusServiceUnavailable, "api_error", "authentication temporarily unavailable, retry")
		case KeyAuthExpired:
			writeGatewayError(c, http.StatusForbidden, "permission_error", "api key has expired")
		default:
			writeGatewayError(c, http.StatusUnauthorized, "authentication_error", "invalid api key")
		}
	}
}

// FormatWallClock renders t in the named IANA zone (falling back to UTC when
// the zone is empty or unresolvable) so time-window denials name the next
// opening instant in the key holder's own wall clock.
func FormatWallClock(t time.Time, tz string) string {
	if tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return t.In(loc).Format(time.RFC3339)
		}
	}
	return t.UTC().Format(time.RFC3339)
}

// ParseAcceptLang maps an Accept-Language header to a template locale.
// Returns "zh-CN" for any header containing "zh", otherwise "en".
// Empty header defaults to "zh-CN" to match the key-email dispatch convention.
// Exported for the other key-authenticated entry (MCP), which hands the
// locale to the same IP-binding policy.
func ParseAcceptLang(header string) string {
	if header == "" || strings.Contains(header, "zh") {
		return "zh-CN"
	}
	return "en"
}

// RequireModel checks if the API key allows the requested model.
// Must be placed after Auth middleware. Reads model from request body
// without consuming it by using GetRawData + re-setting it.
//
// Known exemption (R7): /v1/batch submissions carry no top-level "model" field
// (the model lives inside the batch input file), so this check is a no-op for
// batch and AllowedModels is not enforced at submission time. Per-item model
// enforcement is deferred to upstream batch execution. This is accepted.
func RequireModel() gin.HandlerFunc {
	return func(c *gin.Context) {
		key := GetAPIKeyFromContext(c)
		if key == nil {
			c.Next()
			return
		}

		if len(key.AllowedModels) == 0 {
			c.Next()
			return
		}

		var models []string
		if err := json.Unmarshal(key.AllowedModels, &models); err != nil {
			c.Next()
			return
		}

		if len(models) == 0 {
			c.Next()
			return
		}

		// File-upload routes carry the model in a form field, which cannot be
		// JSON-parsed — for those, skip the body read entirely to avoid
		// truncating large uploads. The exemption is decided by the ROUTE,
		// never by the client-supplied Content-Type: a JSON route with a
		// spoofed multipart header used to skip this check altogether and let
		// a model-restricted key call any model (audit #10). The check is not
		// skipped: their handlers run it on the parsed form (ModelAllowedFor).
		if isFileUploadPath(c.Request.URL.Path) &&
			strings.HasPrefix(c.Request.Header.Get("Content-Type"), "multipart/form-data") {
			c.Next()
			return
		}

		// Read body — prefer cached bytes from ReadBody middleware
		bodyBytes := GetBodyBytes(c)
		if bodyBytes == nil {
			var err error
			bodyBytes, err = io.ReadAll(io.LimitReader(c.Request.Body, 10<<20))
			if err != nil {
				c.Next()
				return
			}
			c.Request.Body.Close()
			c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}

		probe := RequestProbeFor(c, bodyBytes)
		if !probe.Valid || probe.Model == "" {
			c.Next()
			return
		}

		if !ModelAllowedFor(c, probe.Model) {
			RefuseModel(c)
			return
		}

		c.Next()
	}
}

// ModelAllowedFor reports whether the request's key may use model — the
// check RequireModel makes, for a route that learns its model only once the
// body is parsed. The file-upload routes are those: the model is a form
// field there, RequireModel reads it off the JSON body or not at all, and a
// key allowed one model could edit images or transcribe audio with any
// model of the deployment. Entries may be patterns ("glm-*", "*") as well
// as exact names.
func ModelAllowedFor(c *gin.Context, model string) bool {
	key := GetAPIKeyFromContext(c)
	if key == nil {
		return true
	}
	var models []string
	if json.Unmarshal(key.AllowedModels, &models) != nil || len(models) == 0 {
		return true
	}
	for _, m := range models {
		if router.MatchModelPattern(m, model) {
			return true
		}
	}
	return false
}

// RefuseModel is the answer to a model the key may not use — the same one
// RequireModel gives, so a client is told the same thing on every route.
func RefuseModel(c *gin.Context) {
	writeGatewayError(c, http.StatusForbidden, "permission_error", "model not allowed for this key")
}

// RequireRoute checks if the API key allows the requested route type.
// routeType should be "anthropic" or "openai".
func RequireRoute(routeType string) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := GetAPIKeyFromContext(c)
		if key == nil {
			c.Next()
			return
		}

		if len(key.AllowedRoutes) == 0 {
			c.Next()
			return
		}

		var routes []string
		if err := json.Unmarshal(key.AllowedRoutes, &routes); err != nil {
			c.Next()
			return
		}

		if len(routes) == 0 {
			c.Next()
			return
		}

		allowed := false
		for _, r := range routes {
			if r == routeType {
				allowed = true
				break
			}
		}

		if !allowed {
			writeGatewayError(c, http.StatusForbidden, "permission_error", "route not allowed for this key")
			return
		}

		c.Next()
	}
}

func extractAPIKey(c *gin.Context) string {
	apiKey := c.GetHeader("x-api-key")
	if apiKey == "" {
		if token, ok := BearerCredentials(c.GetHeader("Authorization")); ok {
			apiKey = token
		}
	}
	return apiKey
}

// BearerCredentials is the credential of an Authorization header whose scheme
// is Bearer. The scheme is case-insensitive (RFC 9110 §11.4): read with a
// prefix comparison, "bearer …" carried no credential at all and the request
// was refused as an unauthenticated one.
func BearerCredentials(header string) (string, bool) {
	const scheme = "bearer "
	if len(header) <= len(scheme) || !strings.EqualFold(header[:len(scheme)], scheme) {
		return "", false
	}
	return header[len(scheme):], true
}

// isLocalhost reports whether the client IP is a loopback address.
func isLocalhost(ip string) bool {
	return ip == "127.0.0.1" || ip == "::1" || ip == "[::1]"
}

// ExtractAPIKey extracts the API key from x-api-key header or Authorization Bearer token.
func ExtractAPIKey(c *gin.Context) string {
	return extractAPIKey(c)
}

// GetAPIKeyFromContext retrieves the validated API key from gin context.
func GetAPIKeyFromContext(c *gin.Context) *model.APIKey {
	val, exists := c.Get("api_key")
	if !exists {
		return nil
	}
	key, ok := val.(*model.APIKey)
	if !ok {
		return nil
	}
	return key
}
