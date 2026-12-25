package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/router"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An upstream's message used to reach the client as the upstream wrote it,
// cut to 200 characters: the operator's network ("connect ECONNREFUSED
// 10.1.2.3:8000", "http://llm.internal:11434/…") and a key a gateway echoed
// back included.

func TestRedactForClient_TakesOutAddressesAndCredentials(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"connect ECONNREFUSED 10.1.2.3:8000":                               "connect ECONNREFUSED [REDACTED_IP]:8000",
		"no route to host 172.16.0.9":                                      "no route to host [REDACTED_IP]",
		"upstream http://llm.internal:11434/v1/chat/completions timed out": "upstream [REDACTED_URL] timed out",
		"POST \"https://api.example.com/v1/x?a=b\" failed":                 "POST \"[REDACTED_URL]\" failed",
		"dial tcp [::1]:8080: connect: connection refused":                 "dial tcp [[REDACTED_IP]]:8080: connect: connection refused",
		"dial tcp 2001:db8::1:443: connect: connection refused":            "dial tcp [REDACTED_IP]:443: connect: connection refused",
		"ollama at localhost:11434 is down":                                "ollama at [REDACTED_HOST] is down",
		"llm.example.com:8000 did not answer":                              "[REDACTED_HOST] did not answer",
		" Incorrect API key provided: sk-abc123DEF456ghi789":               " Incorrect API key provided: [REDACTED]",
		"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk": "Authorization: Bearer [REDACTED]",
		"api_key=AKIAIOSFODNN7EXAMPLE is not allowed":          "api_key=[REDACTED] is not allowed",
		`"password": "hunter2hunter2hunter2"`:                  `"password": "[REDACTED]"`,
		"key AIzaSyA-1234567890abcdefghijklmnopqrstu rejected": "key [REDACTED] rejected",
		"token: 9hK2pQ7rT4xW8zL3vB6nM1cD5fG0jH2kPqRsTuVw":      "token: [REDACTED]",
	} {
		if got := redactForClient(in); got != want {
			t.Errorf("%q:\n  got  %q\n  want %q", in, got, want)
		}
	}
}

// What a client needs to act on stays: the parameter the upstream rejected,
// the model it names, ids to quote to support, words with a colon in them.
func TestRedactForClient_LeavesWhatTheClientNeeds(t *testing.T) {
	t.Parallel()

	for _, keep := range []string{
		"Invalid 'max_tokens': integer below minimum value. Expected a value >= 1",
		"max_tokens: 4096 is too large for this model",
		"Invalid value for 'messages[0].content.role': does not match any allowed value",
		"The model `gpt-9-mini` does not exist or you do not have access to it.",
		"request id: req_011CSHoEeqs5C35K2pkKxlb6 (trace 01HXYZ3Q2R4T6W8Y0A1B2C3D4E)",
		"Request-Id: 4f0c3c1a-8d8e-4b3a-9c2f-1a2b3c4d5e6f",
		"content hash sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"error:500 from the engine; code 1301; status 429",
		"status=503 retry in 30s",
		"rate limit exceeded, plan:free, tier:2",
	} {
		if got := redactForClient(keep); got != keep {
			t.Errorf("%q was changed:\n  got  %q", keep, got)
		}
	}
}

// A cut never splits what it redacts: redaction runs before the cut, so a key
// straddling the limit is gone whole.
func TestRedactForClient_BeforeTheCut(t *testing.T) {
	t.Parallel()

	msg := strings.Repeat("x", clientMessageLimit-20) + " key sk-abcdefghijklmnopqrstuvwx continues past the limit"
	got := sanitizeProviderMessage(msg)
	assert.NotContains(t, got, "sk-")
	assert.Contains(t, got, "[REDACTED]")
	assert.LessOrEqual(t, len([]rune(got)), clientMessageLimit)
}

// Through the real path: the client's copy of an upstream failure has the
// addresses and the key taken out; the operator's copy in the ledger keeps
// them — that is what it is for.
func TestUpstreamFailure_TheClientCopyHasNoNetworkOrKey(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprint(w, `{"error":{"message":"request to http://llm.internal:11434/v1/chat/completions failed: dial 10.1.2.3:8000: connection refused (key sk-live-abcdefghijklmnop rejected)","type":"server_error"}}`)
	}))
	t.Cleanup(up.Close)

	usageSvc, db := newUsageSvc(t)
	reg := provider.NewRegistry()
	reg.Register("fake", provider.NewOpenAICompatible("fake", up.URL, 5*time.Second))
	resolver := router.NewResolver(reg, &retestModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	h := NewOpenAIHandler(resolver, usageSvc, nil, nil, nil, nil, nil, nil)

	w := postGateway(t, h, `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusBadGateway, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, "[REDACTED_URL]", "body=%s", body)
	assert.Contains(t, body, "[REDACTED_IP]", "body=%s", body)
	assert.NotContains(t, body, "llm.internal")
	assert.NotContains(t, body, "10.1.2.3")
	assert.NotContains(t, body, "sk-live")

	row := waitForUsageRows(t, db, 1)[0]
	require.NotNil(t, row.ErrorMessage)
	assert.Contains(t, *row.ErrorMessage, "llm.internal", "the operator's copy says where it failed")
	assert.Contains(t, *row.ErrorMessage, "sk-live-abcdefghijklmnop", "the operator's copy says which key the upstream rejected")
}
