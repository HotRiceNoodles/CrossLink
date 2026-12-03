package provider

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parseErrBody(t *testing.T, status int, body string, hdr map[string]string) *ProviderError {
	t.Helper()
	h := http.Header{}
	for k, v := range hdr {
		h.Set(k, v)
	}
	resp := &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
	err := parseProviderError(resp)
	require.Error(t, err)
	pe, ok := err.(*ProviderError)
	require.True(t, ok)
	return pe
}

func TestParseProviderError_EnvelopeShapes(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantMsg string
		wantCod string
		wantTyp string
	}{
		{
			name:    "nested OpenAI shape, string code",
			status:  429,
			body:    `{"error":{"message":"rate limited","type":"requests","code":"rate_limit_exceeded"}}`,
			wantMsg: "rate limited", wantCod: "rate_limit_exceeded", wantTyp: "requests",
		},
		{
			name:    "nested shape, NUMERIC code (Zhipu 1308)",
			status:  429,
			body:    `{"error":{"code":1308,"message":"已达到 5小时 的使用上限"}}`,
			wantMsg: "已达到 5小时 的使用上限", wantCod: "1308",
		},
		{
			name:    "nested shape, quoted numeric code",
			status:  429,
			body:    `{"error":{"code":"1308","message":"已达到 5小时 的使用上限"}}`,
			wantMsg: "已达到 5小时 的使用上限", wantCod: "1308",
		},
		{
			name:    "TOP-LEVEL code (DashScope / Bailian)",
			status:  429,
			body:    `{"code":"Throttling.AllocationQuota","message":"Requests quota exceeded","request_id":"abc"}`,
			wantMsg: "Requests quota exceeded", wantCod: "Throttling.AllocationQuota",
		},
		{
			name:    "base_resp (MiniMax)",
			status:  429,
			body:    `{"base_resp":{"status_code":2056,"status_msg":"usage limit exceeded"},"data":{}}`,
			wantMsg: "usage limit exceeded", wantCod: "2056",
		},
		{
			name:    "top-level success marker is not an error code",
			status:  500,
			body:    `{"code":0,"message":"internal"}`,
			wantMsg: "internal", wantCod: "",
		},
		{
			name:    "Anthropic shape",
			status:  429,
			body:    `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your rate limit"}}`,
			wantMsg: "This request would exceed your rate limit", wantTyp: "rate_limit_error",
		},
		{
			name:    "non-JSON body falls back to raw text",
			status:  502,
			body:    `<html><body>bad gateway</body></html>`,
			wantMsg: `<html><body>bad gateway</body></html>`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pe := parseErrBody(t, tt.status, tt.body, nil)
			assert.Equal(t, tt.status, pe.StatusCode)
			assert.Contains(t, pe.Message, tt.wantMsg)
			assert.Equal(t, tt.wantCod, pe.Code)
			assert.Equal(t, tt.wantTyp, pe.Type)
			assert.Equal(t, tt.body, pe.RawBody)
			assert.Equal(t, "provider "+labelWord(tt.status)+": "+tt.wantMsg, pe.Message)
		})
	}
}

func labelWord(status int) string {
	switch status {
	case 401, 403:
		return "auth failed"
	case 429:
		return "rate limited"
	case 400:
		return "bad request"
	case 404:
		return "not found"
	default:
		return "error (" + strconv.Itoa(status) + ")"
	}
}

func TestParseProviderError_RawBodyTruncated(t *testing.T) {
	body := `{"error":{"message":"` + strings.Repeat("x", 10000) + `"}}`
	pe := parseErrBody(t, 500, body, nil)
	assert.Len(t, pe.RawBody, rawErrorBodyLimit)
	assert.Contains(t, pe.Message, strings.Repeat("x", 10000), "the message keeps the full text, only RawBody is bounded")
}

func TestParseProviderError_RetryAfter(t *testing.T) {
	pe := parseErrBody(t, 429, `{}`, map[string]string{"Retry-After": "7200"})
	assert.Equal(t, 2*time.Hour, pe.RawRetryAfter)
	assert.Equal(t, 300*time.Second, pe.RetryAfter, "the clamp stays for retries and client headers")

	pe = parseErrBody(t, 429, `{}`, map[string]string{"Retry-After": "30"})
	assert.Equal(t, 30*time.Second, pe.RawRetryAfter)
	assert.Equal(t, 30*time.Second, pe.RetryAfter)

	pe = parseErrBody(t, 429, `{}`, map[string]string{"Retry-After": "999999999"})
	assert.Equal(t, maxRawRetryAfter, pe.RawRetryAfter, "absurd hints are bounded")

	// HTTP-date form (previously unparsable: the hint was dropped).
	httpDate := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	pe = parseErrBody(t, 503, `{}`, map[string]string{"Retry-After": httpDate})
	require.Greater(t, pe.RawRetryAfter, time.Duration(0))
	assert.Less(t, pe.RawRetryAfter, 2*time.Minute)

	for _, bad := range []string{"", "not-a-date", "0", "-5"} {
		pe = parseErrBody(t, 503, `{}`, map[string]string{"Retry-After": bad})
		assert.Equal(t, time.Duration(0), pe.RawRetryAfter, "Retry-After %q", bad)
		assert.Equal(t, time.Duration(0), pe.RetryAfter, "Retry-After %q", bad)
	}
}

func TestParseProviderError_RateLimitReset(t *testing.T) {
	now := time.Now()

	t.Run("unified 5h and 7d: the sooner reset wins", func(t *testing.T) {
		five := now.Add(90 * time.Minute).UTC().Format(time.RFC3339)
		seven := now.Add(3 * 24 * time.Hour).UTC().Format(time.RFC3339)
		pe := parseErrBody(t, 429, `{}`, map[string]string{
			"anthropic-ratelimit-unified-5h-reset": five,
			"anthropic-ratelimit-unified-7d-reset": seven,
		})
		require.False(t, pe.RateLimitReset.IsZero())
		assert.WithinDuration(t, now.Add(90*time.Minute), pe.RateLimitReset, 5*time.Second)
		assert.Equal(t, "5h", pe.RateLimitWindow)
	})

	t.Run("only the weekly header present", func(t *testing.T) {
		seven := strconv.FormatInt(now.Add(60*time.Hour).Unix(), 10)
		pe := parseErrBody(t, 429, `{}`, map[string]string{"anthropic-ratelimit-unified-7d-reset": seven})
		assert.Equal(t, "7d", pe.RateLimitWindow)
		assert.WithinDuration(t, now.Add(60*time.Hour), pe.RateLimitReset, 5*time.Second)
	})

	t.Run("unix seconds", func(t *testing.T) {
		want := now.Add(20 * time.Minute)
		pe := parseErrBody(t, 429, `{}`, map[string]string{"x-ratelimit-reset": strconv.FormatInt(want.Unix(), 10)})
		assert.WithinDuration(t, want, pe.RateLimitReset, 5*time.Second)
		assert.Empty(t, pe.RateLimitWindow)
	})

	t.Run("unix milliseconds", func(t *testing.T) {
		want := now.Add(20 * time.Minute)
		pe := parseErrBody(t, 429, `{}`, map[string]string{"x-ratelimit-reset-tokens": strconv.FormatInt(want.UnixMilli(), 10)})
		assert.WithinDuration(t, want, pe.RateLimitReset, 5*time.Second)
	})

	t.Run("relative durations", func(t *testing.T) {
		pe := parseErrBody(t, 429, `{}`, map[string]string{"x-ratelimit-reset": "2h15m"})
		assert.WithinDuration(t, now.Add(135*time.Minute), pe.RateLimitReset, 5*time.Second)

		pe = parseErrBody(t, 429, `{}`, map[string]string{"x-ratelimit-reset": "7d"})
		assert.WithinDuration(t, now.Add(7*24*time.Hour), pe.RateLimitReset, 5*time.Second)
	})

	t.Run("no-zone timestamp is read as UTC", func(t *testing.T) {
		want := time.Now().Add(30 * time.Minute).UTC().Truncate(time.Second)
		pe := parseErrBody(t, 429, `{}`, map[string]string{"x-ratelimit-reset": want.Format("2006-01-02 15:04:05")})
		assert.True(t, pe.RateLimitReset.Equal(want))
	})

	t.Run("resets in the past or absurdly far are ignored", func(t *testing.T) {
		past := strconv.FormatInt(now.Add(-30*time.Minute).Unix(), 10)
		pe := parseErrBody(t, 429, `{}`, map[string]string{"x-ratelimit-reset": past})
		assert.True(t, pe.RateLimitReset.IsZero())

		far := strconv.FormatInt(now.Add(400*24*time.Hour).Unix(), 10)
		pe = parseErrBody(t, 429, `{}`, map[string]string{"x-ratelimit-reset": far})
		assert.True(t, pe.RateLimitReset.IsZero())
	})

	t.Run("non-429 responses carry no reset even when headers are present", func(t *testing.T) {
		five := now.Add(90 * time.Minute).UTC().Format(time.RFC3339)
		pe := parseErrBody(t, 500, `{}`, map[string]string{"anthropic-ratelimit-unified-5h-reset": five})
		assert.True(t, pe.RateLimitReset.IsZero())
		assert.Empty(t, pe.RateLimitWindow)
	})
}

func TestParseProviderError_ErrorTypesUnchanged(t *testing.T) {
	for status, want := range map[int]ErrorType{
		401: ErrorAuth, 403: ErrorAuth, 429: ErrorRateLimit,
		400: ErrorBadRequest, 404: ErrorNotFound, 500: ErrorServer,
	} {
		pe := parseErrBody(t, status, `{"error":{"message":"x"}}`, nil)
		assert.Equal(t, want, pe.ErrorType, "status %d", status)
	}
}

func TestParseProviderError_Param(t *testing.T) {
	pe := parseErrBody(t, 400, `{"error":{"message":"bad","param":"max_tokens","code":"invalid_value"}}`, nil)
	assert.Equal(t, "max_tokens", pe.Param)
	assert.Equal(t, "invalid_value", pe.Code)
}
