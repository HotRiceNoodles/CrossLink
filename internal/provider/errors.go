package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type ErrorType string

const (
	ErrorRateLimit  ErrorType = "rate_limit"
	ErrorAuth       ErrorType = "auth"
	ErrorNotFound   ErrorType = "not_found"
	ErrorBadRequest ErrorType = "bad_request"
	ErrorServer     ErrorType = "server"
	ErrorNetwork    ErrorType = "network"
	ErrorTimeout    ErrorType = "timeout"
	ErrorQuota      ErrorType = "quota"
)

// ProviderError carries the upstream HTTP status code and error type.
type ProviderError struct {
	StatusCode int
	Message    string
	ErrorType  ErrorType
	Code       string
	Type       string
	// Param is the upstream error.param (OpenAI convention): the request
	// field the upstream rejected, e.g. "max_tokens". The most direct
	// locator for diagnosing a 400 (error observability L1.5).
	Param string
	// RetryAfter is the upstream's backoff hint clamped to 5 minutes. It feeds
	// provider.WithRetry and the client-facing Retry-After header, which must
	// stay short.
	RetryAfter time.Duration
	// RawRetryAfter is the same hint WITHOUT the 5-minute clamp. A plan vendor
	// answering 429 with "retry in 2h" is reporting a usage-window limit, not a
	// burst — the clamp hid that signal entirely.
	RawRetryAfter time.Duration
	// RateLimitReset is the earliest FUTURE window-reset instant advertised by
	// the response's rate-limit headers; RateLimitWindow names the window when
	// the header did ("5h" / "7d" — Anthropic's unified subscription headers).
	// Zero unless the response was a 429: the standard API's per-minute reset
	// headers ride EVERY response and say nothing about exhaustion on their own.
	RateLimitReset  time.Time
	RateLimitWindow string
	// RawBody is the first 4KB of the error body. Vendors disagree on the
	// envelope, so operator-written quota patterns may need the original text.
	RawBody string
	// UpstreamMessage is the upstream's message exactly as it wrote it, without
	// the gateway's "provider ..." label. Client recovery in agent clients
	// (Claude Code's capability-rejection retry) matches on this wording, so
	// handlers return it verbatim for upstream 4xx responses.
	UpstreamMessage string
	// ShouldRetry is the upstream's x-should-retry header ("true"/"false"),
	// nil when absent. Clients such as Claude Code read it as one input when
	// deciding whether to retry, so the handlers pass it through.
	ShouldRetry *bool
}

func (e *ProviderError) Error() string {
	return e.Message
}

// errorEnvelope decodes the three error shapes seen in the wild:
//
//	OpenAI / Anthropic / Zhipu / Volcengine   {"error":{"message","type","code"}}
//	DashScope (Bailian)                       {"code":"...","message":"..."}
//	MiniMax                                   {"base_resp":{"status_code":1002,"status_msg":"..."}}
//
// The code fields are `any` on purpose: vendors emit both "1308" and 1308, and
// a string-typed field silently comes back empty for the numeric form.
type errorEnvelope struct {
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Param   string `json:"param"`
	} `json:"error"`
	Code     any    `json:"code"`
	Message  string `json:"message"`
	Type     string `json:"type"`
	BaseResp *struct {
		StatusCode any    `json:"status_code"`
		StatusMsg  string `json:"status_msg"`
	} `json:"base_resp"`
}

func codeToString(v any) string {
	switch c := v.(type) {
	case string:
		return strings.TrimSpace(c)
	case float64:
		return strconv.FormatFloat(c, 'f', -1, 64)
	case json.Number:
		return c.String()
	}
	return ""
}

// code prefers the nested envelope. The top-level and base_resp forms also
// carry success markers on some gateways (code 0 / 200 next to an error
// message), which identify nothing and are dropped.
func (e errorEnvelope) code() string {
	if e.Error != nil {
		if c := codeToString(e.Error.Code); c != "" {
			return c
		}
	}
	if c := codeToString(e.Code); c != "" && c != "0" && c != "200" {
		return c
	}
	if e.BaseResp != nil {
		if c := codeToString(e.BaseResp.StatusCode); c != "" && c != "0" {
			return c
		}
	}
	return ""
}

func (e errorEnvelope) message() string {
	if e.Error != nil && e.Error.Message != "" {
		return e.Error.Message
	}
	if e.Message != "" {
		return e.Message
	}
	if e.BaseResp != nil {
		return e.BaseResp.StatusMsg
	}
	return ""
}

func (e errorEnvelope) typ() string {
	if e.Error != nil && e.Error.Type != "" {
		return e.Error.Type
	}
	return e.Type
}

func (e errorEnvelope) param() string {
	if e.Error != nil {
		return e.Error.Param
	}
	return ""
}

// rawErrorBodyLimit bounds RawBody: it exists for pattern matching and the
// admin view, not for replaying megabyte HTML error pages.
const rawErrorBodyLimit = 4 << 10

// maxRawRetryAfter bounds an untrusted time hint so a buggy or hostile upstream
// cannot park an account for an absurd time.
const maxRawRetryAfter = 30 * 24 * time.Hour

func parseProviderError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1 MB cap

	var env errorEnvelope
	_ = json.Unmarshal(body, &env)

	msg := env.message()
	if msg == "" {
		msg = string(body)
	}

	var label string
	var et ErrorType
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		label = "provider auth failed"
		et = ErrorAuth
	case http.StatusTooManyRequests:
		label = "provider rate limited"
		et = ErrorRateLimit
	case http.StatusBadRequest:
		label = "provider bad request"
		et = ErrorBadRequest
	case http.StatusNotFound:
		label = "provider not found"
		et = ErrorNotFound
	default:
		label = fmt.Sprintf("provider error (%d)", resp.StatusCode)
		et = ErrorServer
	}

	pe := &ProviderError{
		StatusCode:      resp.StatusCode,
		Message:         fmt.Sprintf("%s: %s", label, msg),
		UpstreamMessage: msg,
		ErrorType:       et,
		Code:            env.code(),
		Type:            env.typ(),
		Param:           env.param(),
		RawBody:         string(body),
	}
	if sr := strings.ToLower(strings.TrimSpace(resp.Header.Get("x-should-retry"))); sr == "true" || sr == "false" {
		v := sr == "true"
		pe.ShouldRetry = &v
	}
	if len(pe.RawBody) > rawErrorBodyLimit {
		pe.RawBody = pe.RawBody[:rawErrorBodyLimit]
	}

	now := time.Now()
	// Parse Retry-After header (rate-limit, 503, and other retryable errors)
	if ra, ok := parseRetryAfter(resp.Header.Get("Retry-After"), now); ok {
		pe.RawRetryAfter = ra
		if ra > 300*time.Second {
			ra = 300 * time.Second
		}
		pe.RetryAfter = ra
	}
	// Window resets only on a 429 — see RateLimitReset.
	if resp.StatusCode == http.StatusTooManyRequests {
		pe.RateLimitReset, pe.RateLimitWindow = earliestFutureReset(resp.Header, now)
	}

	return pe
}

// parseRetryAfter accepts delay-seconds and HTTP-date forms and returns the
// (bounded) delay. Non-positive and unparsable values report ok=false.
func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs <= 0 {
			return 0, false
		}
		return boundHint(time.Duration(secs) * time.Second), true
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := t.Sub(now); d > 0 {
			return boundHint(d), true
		}
	}
	return 0, false
}

func boundHint(d time.Duration) time.Duration {
	if d > maxRawRetryAfter {
		return maxRawRetryAfter
	}
	return d
}

// rateLimitResetHeaders lists, with their window tag, the headers that
// advertise when a usage window resets. The unified pair belongs to Claude
// subscription endpoints; the anthropic-ratelimit-* family is the standard
// API's per-minute windows; the x-ratelimit family is the OpenRouter-style
// convention. Lookup is case-insensitive (http.Header.Get canonicalizes).
var rateLimitResetHeaders = []struct{ name, window string }{
	{"Anthropic-Ratelimit-Unified-5h-Reset", "5h"},
	{"Anthropic-Ratelimit-Unified-7d-Reset", "7d"},
	{"Anthropic-Ratelimit-Tokens-Reset", ""},
	{"Anthropic-Ratelimit-Requests-Reset", ""},
	{"Anthropic-Ratelimit-Input-Tokens-Reset", ""},
	{"Anthropic-Ratelimit-Output-Tokens-Reset", ""},
	{"X-Ratelimit-Reset-Tokens", ""},
	{"X-Ratelimit-Reset-Requests", ""},
	{"X-Ratelimit-Reset", ""},
}

// earliestFutureReset picks the soonest reset that is still ahead of us. The
// window that ran out is the one that resets first: a 5h window always resets
// before the weekly one, so cooling until that instant costs one probe if the
// guess was wrong and the weekly window was the real cause.
func earliestFutureReset(h http.Header, now time.Time) (time.Time, string) {
	var best time.Time
	var window string
	for _, rh := range rateLimitResetHeaders {
		t, ok := parseResetTime(h.Get(rh.name), now)
		if !ok || t.Before(now.Add(-time.Minute)) || t.After(now.Add(maxRawRetryAfter)) {
			continue
		}
		if best.IsZero() || t.Before(best) {
			best, window = t, rh.window
		}
	}
	return best, window
}

// parseResetTime reads a reset instant in any of the formats vendors use:
// Unix seconds, Unix milliseconds, RFC 3339, "2006-01-02 15:04:05" (UTC),
// HTTP-date, or a relative Go duration ("90s", "2h15m", "7d").
func parseResetTime(raw string, now time.Time) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if n > 1_000_000_000_000 {
			return time.UnixMilli(n), true
		}
		return time.Unix(n, 0), true
	}
	if d, ok := parseDurationLike(raw); ok {
		return now.Add(d), true
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", http.TimeFormat} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// parseDurationLike extends time.ParseDuration with a "d" (day) suffix.
func parseDurationLike(raw string) (time.Duration, bool) {
	if n, err := strconv.ParseFloat(strings.TrimSuffix(raw, "d"), 64); err == nil && strings.HasSuffix(raw, "d") {
		if n > 0 {
			return boundHint(time.Duration(n * float64(24*time.Hour))), true
		}
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false
	}
	return boundHint(d), true
}

func ClassifyError(err error) ErrorType {
	if err == nil {
		return ""
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe.ErrorType
	}
	// Client-initiated cancellations are not provider errors
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ""
	}
	// Distinguish timeout from other network errors
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return ErrorTimeout
		}
		return ErrorNetwork
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return ErrorNetwork
	}
	return "" // unknown errors are not retryable
}

func IsRetryableError(err error) bool {
	switch ClassifyError(err) {
	case ErrorAuth, ErrorNotFound, ErrorBadRequest:
		return false
	case "":
		return false // context.Canceled or nil
	default:
		return true
	}
}
