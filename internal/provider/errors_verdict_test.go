package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// The verdicts an upstream's 4xx carries, for the error shapes that reach
// the engine and the handlers in practice (upstreamAnswer is defined with the
// rejection table).

func TestVerdicts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		err           error
		rejection     bool
		contextLength bool
		page          bool // a proxy's or a WAF's page rather than the API's JSON (ProxyPage)
		retryable     bool
	}{
		{"400 on a parameter", upstreamAnswer(400, `{"error":{"message":"Invalid value for 'max_tokens'","type":"invalid_request_error","param":"max_tokens"}}`), true, false, false, false},
		{"400 context_length_exceeded by code", upstreamAnswer(400, `{"error":{"message":"too long","type":"invalid_request_error","code":"context_length_exceeded"}}`), true, true, false, false},
		{"400 context length by wording (vLLM)", upstreamAnswer(400, `{"error":{"message":"This model's maximum context length is 8192 tokens. However, you requested 9000 tokens.","type":"invalid_request_error","code":null}}`), true, true, false, false},
		{"400 prompt is too long (Anthropic wording)", upstreamAnswer(400, `{"error":{"message":"prompt is too long: 213456 tokens > 200000 maximum","type":"invalid_request_error"}}`), true, true, false, false},
		{"413", upstreamAnswer(413, `{"error":{"message":"Request body too large"}}`), true, false, false, false},
		{"415", upstreamAnswer(415, `{"error":{"message":"unsupported media type"}}`), true, false, false, false},
		{"422", upstreamAnswer(422, `{"error":{"message":"invalid"}}`), true, false, false, false},
		{"the same 413 wrapped, as the messages path hands it on", fmt.Errorf("all providers failed for model m: %w", upstreamAnswer(413, `{"error":{"message":"Request body too large"}}`)), true, false, false, false},
		{"400 whose JSON body starts with whitespace", upstreamAnswer(400, "  \n\t"+`{"error":{"message":"bad"}}`), true, false, false, false},
		{"404 for the model", upstreamAnswer(404, `{"error":{"message":"The model 'x' does not exist","type":"invalid_request_error","code":"model_not_found"}}`), false, false, false, false},
		{"404 for a response the request named", upstreamAnswer(404, `{"error":{"message":"Item not found","type":"invalid_request_error","code":"previous_response_not_found"}}`), true, false, false, false},
		{"the gateway's own parameter rejection", &ProviderError{StatusCode: 400, ErrorType: ErrorBadRequest, Param: "temperature", Message: "sampling parameter is not supported"}, true, false, false, false},
		{"a proxy's HTML page on a 400", upstreamAnswer(400, "<html><body>400 Bad Request</body></html>"), false, false, true, false},
		{"a WAF's HTML page on a 403", upstreamAnswer(403, "<html><body><h1>403 Forbidden</h1></body></html>"), false, false, true, false},
		{"a 403 in plain text", upstreamAnswer(403, "Forbidden"), false, false, true, false},
		{"a 413 page", upstreamAnswer(413, "<html><body><h1>413 Request Entity Too Large</h1><body></html>"), false, false, true, false},
		{"a 415 page", upstreamAnswer(415, "<html><body><h1>415 Unsupported Media Type</h1></body></html>"), false, false, true, false},
		{"a 422 page", upstreamAnswer(422, "Unprocessable Entity"), false, false, true, false},
		{"a 404 page is not one: it reads as the model's", upstreamAnswer(404, "<html><body><h1>Not Found</h1></body></html>"), false, false, false, false},
		// The weak wordings count as an over-long prompt only when the upstream
		// names no other parameter as the one at fault.
		{"max_tokens over the model's cap", upstreamAnswer(400, `{"error":{"message":"max_tokens exceeds the maximum allowed value of 8192 for this model","type":"invalid_request_error","param":"max_tokens"}}`), true, false, false, false},
		{"an image over a size limit", upstreamAnswer(400, `{"error":{"message":"The image exceeds the maximum allowed size of 20 MB","type":"invalid_request_error","param":"image"}}`), true, false, false, false},
		{"a token limit on the prompt", upstreamAnswer(400, `{"error":{"message":"Input exceeds the token limit of 4096","type":"invalid_request_error","param":"input"}}`), true, true, false, false},
		{"the maximum, with no parameter named", upstreamAnswer(400, `{"error":{"message":"request exceeds the maximum supported length"}}`), true, true, false, false},
		{"403 in JSON: the API's own refusal", upstreamAnswer(403, `{"error":{"message":"Country not supported","type":"invalid_request_error"}}`), false, false, false, false},
		{"401 as an HTML page is still a refused credential", upstreamAnswer(401, "<html><body>401</body></html>"), false, false, false, false},
		{"an empty body", upstreamAnswer(403, ""), false, false, false, false},
		{"a 5xx page", upstreamAnswer(502, "<html><body>502 Bad Gateway</body></html>"), false, false, false, true},
		{"401", upstreamAnswer(401, `{"error":{"message":"Incorrect API key provided."}}`), false, false, false, false},
		{"429", upstreamAnswer(429, `{"error":{"message":"slow down"}}`), false, false, false, true},
		{"500", upstreamAnswer(500, `{"error":{"message":"boom"}}`), false, false, false, true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RequestRejection(tc.err); got != tc.rejection {
				t.Errorf("RequestRejection = %v, want %v", got, tc.rejection)
			}
			if got := ContextLengthRejected(tc.err); got != tc.contextLength {
				t.Errorf("ContextLengthRejected = %v, want %v", got, tc.contextLength)
			}
			if got := ProxyPage(tc.err); got != tc.page {
				t.Errorf("ProxyPage = %v, want %v", got, tc.page)
			}
			if got := IsRetryableError(tc.err); got != tc.retryable {
				t.Errorf("IsRetryableError = %v, want %v", got, tc.retryable)
			}
		})
	}
}

// The type of a refused request is the 400 family, not "server": it was filed
// as the provider's failure and retried.
func TestErrorTypesOfRefusedRequests(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity} {
		if got := upstreamAnswer(status, `{"error":{"message":"no"}}`).ErrorType; got != ErrorBadRequest {
			t.Errorf("status %d typed %q, want %q", status, got, ErrorBadRequest)
		}
	}
	if got := upstreamAnswer(http.StatusInternalServerError, `{"error":{"message":"no"}}`).ErrorType; got != ErrorServer {
		t.Errorf("a 500 typed %q, want server", got)
	}
}

// A request the upstream turned down is not sent again, whatever the retry
// configuration says.
func TestWithRetry_DoesNotRepeatARejectedRequest(t *testing.T) {
	t.Parallel()
	calls := 0
	start := time.Now()
	result := WithRetry(context.Background(), RetryConfig{NumRetries: 2, BackoffType: "fixed", InitialMs: 20, MaxBackoffMs: 20}, nil, func(context.Context) error {
		calls++
		return upstreamAnswer(http.StatusRequestEntityTooLarge, `{"error":{"message":"Request body too large"}}`)
	})
	if calls != 1 || result.RetriesUsed != 0 {
		t.Fatalf("a rejected request was sent %d times (retries used %d), want once", calls, result.RetriesUsed)
	}
	if time.Since(start) > 15*time.Millisecond {
		t.Fatalf("it waited %v before giving up", time.Since(start))
	}
	if errors.Is(result.Err, context.Canceled) {
		t.Fatal("the upstream's error was replaced")
	}
}
