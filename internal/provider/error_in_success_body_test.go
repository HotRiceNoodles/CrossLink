package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An upstream that answers 200 with an error in the body used to be read as a
// response: an empty success, zero tokens, the route healthy and never failed
// over. The error is now typed as if the upstream had sent the status its type
// and code name.

const overloadedIn200 = `{"error":{"message":"The model is overloaded.","type":"server_error"}}`

func TestErrorInSuccessBody_TypedAsTheStatusItNames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		body   string
		status int
		kind   ErrorType
	}{
		{"OpenAI server error", `{"error":{"message":"The server had an error.","type":"server_error","code":null}}`, http.StatusBadGateway, ErrorServer},
		{"Anthropic overload", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, http.StatusBadGateway, ErrorServer},
		{"a bare text", `{"error":"something broke"}`, http.StatusBadGateway, ErrorServer},
		{"a verdict on the request", `{"error":{"message":"Invalid 'max_tokens'.","type":"invalid_request_error","param":"max_tokens"}}`, http.StatusBadRequest, ErrorBadRequest},
		{"prompt does not fit", `{"error":{"message":"This model's maximum context length is 4096 tokens.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`, http.StatusBadRequest, ErrorBadRequest},
		{"content filter", `{"error":{"message":"Filtered.","type":"content_filter","code":"content_filter"}}`, http.StatusBadRequest, ErrorBadRequest},
		{"unknown model", `{"error":{"message":"The model 'x' does not exist","type":"invalid_request_error","param":"model","code":"model_not_found"}}`, http.StatusNotFound, ErrorNotFound},
		{"dead key", `{"error":{"message":"Incorrect API key provided.","type":"invalid_request_error","code":"invalid_api_key"}}`, http.StatusUnauthorized, ErrorAuth},
		{"suspended organization", `{"error":{"message":"Your organization has been disabled.","type":"permission_error","code":"organization_account_disabled"}}`, http.StatusForbidden, ErrorAuth},
		{"out of quota", `{"error":{"message":"You exceeded your current quota.","type":"insufficient_quota","code":"insufficient_quota"}}`, http.StatusTooManyRequests, ErrorRateLimit},
		{"rate limited", `{"error":{"message":"Rate limit reached.","type":"requests","code":"rate_limit_exceeded"}}`, http.StatusTooManyRequests, ErrorRateLimit},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pe := ErrorInSuccessBody([]byte(tc.body), nil)
			require.NotNil(t, pe)
			assert.Equal(t, tc.status, pe.StatusCode, "the status the error is treated as")
			assert.Equal(t, tc.kind, ClassifyError(pe))
			assert.True(t, pe.InSuccessBody)
			assert.Contains(t, pe.Message, "HTTP 200", "the message says how the error really arrived")
			assert.NotEmpty(t, pe.UpstreamMessage)
		})
	}
}

// The classifications that decide between "the client's to act on" and "this
// route's failure" read a 200-borne verdict exactly as a real one.
func TestErrorInSuccessBody_VerdictsStayVerdicts(t *testing.T) {
	t.Parallel()

	verdict := ErrorInSuccessBody([]byte(`{"error":{"message":"Invalid 'max_tokens'.","type":"invalid_request_error","param":"max_tokens"}}`), nil)
	require.NotNil(t, verdict)
	assert.True(t, RequestRejection(verdict), "nobody's route failed: no circuit, no failover")

	tooLong := ErrorInSuccessBody([]byte(`{"error":{"message":"This model's maximum context length is 4096 tokens.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`), nil)
	require.NotNil(t, tooLong)
	assert.True(t, ContextLengthRejected(tooLong))

	missing := ErrorInSuccessBody([]byte(`{"error":{"message":"The model 'x' does not exist","type":"invalid_request_error","param":"model","code":"model_not_found"}}`), nil)
	require.NotNil(t, missing)
	assert.True(t, ModelMissing(missing))
	assert.False(t, RequestRejection(missing), "a missing model is a fact about this route: the chain must move on")

	server := ErrorInSuccessBody([]byte(overloadedIn200), nil)
	require.NotNil(t, server)
	assert.False(t, RequestRejection(server), "the upstream's own failure is held against the route")
	assert.True(t, IsRetryableError(server))
}

func TestErrorInSuccessBody_LeavesResponsesAlone(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"a chat completion":        `{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
		"a tool call with no text": `{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
		"an Anthropic message":     `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"m","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
		"an embeddings list":       `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"model":"m"}`,
		"an empty error member":    `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}],"error":null}`,
		"an empty error object":    `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}],"error":{}}`,
		"an empty error text":      `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}],"error":""}`,
		"a vendor's success code":  `{"code":200,"message":"","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`,
		"not JSON":                 `VENDORWORD not json at all`,
		"an array":                 `[{"error":"x"}]`,
		"empty":                    ``,
	} {
		if pe := ErrorInSuccessBody([]byte(body), nil); pe != nil {
			t.Errorf("%s: taken for an error: %+v (body=%s)", name, pe, body)
		}
	}
}

// A Responses answer carries errors two ways: an error object is this route's
// failure; a response object with status "failed" is a response, carrying its
// error for the client to read.
func TestResponsesErrorInSuccessBody_ErrorObjectOnly(t *testing.T) {
	t.Parallel()

	errObject := ResponsesErrorInSuccessBody([]byte(`{"type":"error","code":"server_error","message":"Internal server error"}`), nil)
	require.NotNil(t, errObject)
	assert.Equal(t, http.StatusBadGateway, errObject.StatusCode)
	assert.Equal(t, ErrorServer, ClassifyError(errObject))
	assert.True(t, errObject.InSuccessBody)

	failed := `{"id":"resp_1","object":"response","status":"failed","output":[],"error":{"code":"server_error","message":"the model failed"}}`
	assert.Nil(t, ResponsesErrorInSuccessBody([]byte(failed), nil), "a failed response is relayed as it came")
	assert.Nil(t, ResponsesErrorInSuccessBody([]byte(`{"id":"resp_1","object":"response","status":"completed","output":[],"error":null}`), nil))
}

// Through the real adapters: a 2xx whose body is an error is the upstream's
// error, not an empty response.
func TestAdapters_ErrorInsideA200IsTheUpstreamsError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, overloadedIn200)
	}))
	t.Cleanup(srv.Close)

	openai := NewOpenAICompatible("ok", srv.URL, 5*time.Second)
	azure, err := NewAzureOpenAIProvider("az", srv.URL, "k", []byte(`{"deployment_name":"x","api_version":"2024-06-01"}`), 5*time.Second)
	require.NoError(t, err)
	anthropic, err := NewAnthropicProvider("an", srv.URL, "k", []byte(`{"api_version":"2023-06-01"}`), 5*time.Second)
	require.NoError(t, err)

	calls := map[string]func() error{
		"openai chat": func() error {
			_, err := openai.Chat(context.Background(), &domain.OpenAIRequest{Model: "m"}, "k")
			return err
		},
		"openai embeddings": func() error {
			_, err := openai.Embeddings(context.Background(), &domain.EmbeddingsRequest{Model: "m"}, "k")
			return err
		},
		"azure chat": func() error {
			_, err := azure.Chat(context.Background(), &domain.OpenAIRequest{Model: "m"}, "k")
			return err
		},
		"azure embeddings": func() error {
			_, err := azure.Embeddings(context.Background(), &domain.EmbeddingsRequest{Model: "m"}, "k")
			return err
		},
		"anthropic chat": func() error {
			_, err := anthropic.Chat(context.Background(), &domain.OpenAIRequest{Model: "m"}, "k")
			return err
		},
	}
	for name, call := range calls {
		err := call()
		require.Error(t, err, "%s: an error in a 200 must not come back as a response", name)
		assert.Equal(t, ErrorServer, ClassifyError(err), name)
		var pe *ProviderError
		require.ErrorAs(t, err, &pe, name)
		assert.True(t, pe.InSuccessBody, name)
		assert.Equal(t, "The model is overloaded.", pe.UpstreamMessage, name)
	}
}

// Control: the same adapters read a real response off a 200 as before.
func TestAdapters_AResponseInsideA200IsAResponse(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/messages":
			_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"m","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
		case "/embeddings", "/openai/deployments/x/embeddings":
			_, _ = io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"model":"m"}`)
		default:
			_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		}
	}))
	t.Cleanup(srv.Close)

	openai := NewOpenAICompatible("ok", srv.URL, 5*time.Second)
	resp, err := openai.Chat(context.Background(), &domain.OpenAIRequest{Model: "m"}, "k")
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)

	anthropic, err := NewAnthropicProvider("an", srv.URL, "k", []byte(`{"api_version":"2023-06-01"}`), 5*time.Second)
	require.NoError(t, err)
	resp, err = anthropic.Chat(context.Background(), &domain.OpenAIRequest{Model: "m"}, "k")
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
}
