package provider

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestErrorQuotaConstant(t *testing.T) {
	if ErrorQuota != "quota" {
		t.Fatalf("ErrorQuota = %q, want %q", ErrorQuota, "quota")
	}
}

func TestParseProviderError_FillsCodeAndType(t *testing.T) {
	body := `{"error":{"message":"no quota","type":"insufficient_quota","code":"insufficient_quota"}}`
	resp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{},
	}
	err := parseProviderError(resp)
	pe, ok := err.(*ProviderError)
	if !ok || pe == nil {
		t.Fatalf("expected *ProviderError, got %T", err)
	}
	if pe.Code != "insufficient_quota" {
		t.Fatalf("Code = %q, want insufficient_quota", pe.Code)
	}
	if pe.Type != "insufficient_quota" {
		t.Fatalf("Type = %q, want insufficient_quota", pe.Type)
	}
}

// The upstream's own wording and retry hint are kept separately from the
// gateway-labelled Message: handlers return the former verbatim on a 400/422
// and forward the latter (see handler/upstream_rejection.go).
func TestParseProviderError_KeepsUpstreamMessageAndShouldRetry(t *testing.T) {
	t.Parallel()
	body := `{"error":{"type":"invalid_request_error","message":"nope from upstream"}}`
	resp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"X-Should-Retry": []string{"false"}},
	}
	err := parseProviderError(resp)
	pe, ok := err.(*ProviderError)
	if !ok || pe == nil {
		t.Fatalf("expected *ProviderError, got %T", err)
	}
	if pe.UpstreamMessage != "nope from upstream" {
		t.Fatalf("UpstreamMessage = %q", pe.UpstreamMessage)
	}
	if strings.HasPrefix(pe.UpstreamMessage, "provider ") {
		t.Fatalf("UpstreamMessage must not carry the gateway label: %q", pe.UpstreamMessage)
	}
	if pe.ShouldRetry == nil || *pe.ShouldRetry {
		t.Fatalf("ShouldRetry = %v, want false", pe.ShouldRetry)
	}

	// Absent or malformed header leaves ShouldRetry nil; a non-JSON body keeps
	// the raw text as the upstream message.
	resp2 := &http.Response{
		StatusCode: http.StatusUnprocessableEntity,
		Body:       io.NopCloser(strings.NewReader("<html>nope</html>")),
		Header:     http.Header{"X-Should-Retry": []string{"maybe"}},
	}
	pe2, ok := parseProviderError(resp2).(*ProviderError)
	if !ok || pe2.ShouldRetry != nil || pe2.UpstreamMessage != "<html>nope</html>" {
		t.Fatalf("unexpected parse result: %+v", pe2)
	}
}
