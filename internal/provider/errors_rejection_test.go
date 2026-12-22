package provider

import (
	"errors"
	"testing"
)

// The line between an upstream blaming the request and blaming the route:
// the first is the client's to act on, the second the chain's to fail over on.

func upstreamAnswer(status int, body string) *ProviderError {
	return ErrorFromResponse(status, []byte(body), nil)
}

func TestRequestRejection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"not a provider error", errors.New("boom"), false},
		{"400 on a parameter", upstreamAnswer(400, `{"error":{"message":"Invalid value for 'max_tokens': must be at least 16.","type":"invalid_request_error","param":"max_tokens","code":null}}`), true},
		{"400 on the prompt's length", upstreamAnswer(400, `{"error":{"message":"This model's maximum context length is 8192 tokens","type":"invalid_request_error","code":"context_length_exceeded"}}`), true},
		{"400 the gateway wrote itself", &ProviderError{StatusCode: 400, ErrorType: ErrorBadRequest, Param: "temperature", Message: `sampling parameter "temperature" is not supported`}, true},
		{"400 that is a proxy's page", upstreamAnswer(400, "<html><body>400 Bad Request</body></html>"), false},
		{"400 blaming the model (Zhipu 2013)", upstreamAnswer(400, `{"error":{"code":"2013","message":"invalid params, unknown model 'x' (2013)"}}`), false},
		{"413", upstreamAnswer(413, `{"error":{"message":"request body too large","type":"invalid_request_error"}}`), true},
		{"415", upstreamAnswer(415, `{"error":{"message":"unsupported media type","type":"invalid_request_error"}}`), true},
		{"422", upstreamAnswer(422, `{"error":{"message":"invalid input","type":"invalid_request_error"}}`), true},
		{"404 for the model", upstreamAnswer(404, `{"error":{"message":"The model 'x' does not exist","type":"invalid_request_error","code":"model_not_found"}}`), false},
		{"404 that names nothing", upstreamAnswer(404, `{"error":{"message":"Not Found"}}`), false},
		{"404 for a response the request named", upstreamAnswer(404, `{"error":{"message":"Item with id 'resp_1' not found.","type":"invalid_request_error","code":"previous_response_not_found"}}`), true},
		{"401", upstreamAnswer(401, `{"error":{"message":"invalid api key","type":"invalid_request_error","code":"invalid_api_key"}}`), false},
		{"429", upstreamAnswer(429, `{"error":{"message":"rate limit reached","type":"requests","code":"rate_limit_exceeded"}}`), false},
		{"500", upstreamAnswer(500, `{"error":{"message":"boom"}}`), false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := RequestRejection(tc.err); got != tc.want {
				t.Fatalf("RequestRejection = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestModelMissing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		code, typ      string
		param, message string
		want           bool
	}{
		{"code model_not_found", "model_not_found", "invalid_request_error", "", "The model 'x' does not exist", true},
		{"type model_deprecated", "", "model_deprecated", "", "", true},
		{"code unknown_model", "unknown_model", "", "", "", true},
		{"the rejected parameter is the model", "", "", "model", "", true},
		{"Zhipu 1211", "1211", "", "", "", true},
		{"Zhipu 2013 with the model in the wording", "2013", "", "", "invalid params, unknown model 'x' (2013)", true},
		{"Zhipu 2013 with any other parameter message", "2013", "", "", "invalid params, temperature must be between 0 and 1", false},
		{"Zhipu 2013 naming the model before saying it is gone", "2013", "", "", "模型 glm-x 不存在", true},
		{"Zhipu 2013 with a comma between", "2013", "", "", "模型 glm-4.7，不存在或您无权访问", true},
		{"DeepSeek's wording, no code to match", "invalid_request_error", "invalid_request_error", "", "Model Not Exist", true},
		{"OpenAI's wording", "", "", "", "The model 'gpt-x' does not exist or you do not have access to it.", true},
		{"Moonshot's wording", "", "resource_not_found_error", "", "Not found the model moonshot-v1-x", true},
		{"Zhipu's Chinese wording", "", "", "", "模型不存在，请检查模型代码", true},
		{"a parameter's value", "invalid_request_error", "invalid_request_error", "max_tokens", "Invalid value for 'max_tokens'", false},
		{"a capability, not an existence", "", "invalid_request_error", "", "This model does not support image input", false},
		{"the context window", "context_length_exceeded", "invalid_request_error", "", "This model's maximum context length is 8192 tokens", false},
		{"code model_not_supported", "model_not_supported", "", "", "", false},
		{"nothing to go on", "", "", "", "", false},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pe := &ProviderError{Code: tc.code, Type: tc.typ, Param: tc.param, UpstreamMessage: tc.message}
			if got := ModelMissing(pe); got != tc.want {
				t.Fatalf("ModelMissing = %v, want %v", got, tc.want)
			}
			// An error built by hand may carry the wording only under Message.
			handBuilt := &ProviderError{Code: tc.code, Type: tc.typ, Param: tc.param, Message: "provider bad request: " + tc.message}
			if got := ModelMissing(handBuilt); got != tc.want {
				t.Fatalf("ModelMissing(hand-built) = %v, want %v", got, tc.want)
			}
		})
	}
}
