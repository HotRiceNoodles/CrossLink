package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	routerpkg "github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// The messages endpoint answers an upstream's verdict on the request with the
// upstream's own status code, as chat does — in a stream as much as in a
// plain request. The errors of this endpoint reach the handler wrapped by the
// gateway service, which is where a verdict used to go unrecognized: a 413
// came back as a 500, and any failure before the first byte came back as a
// 200 carrying an error event, with no status to act on and no Retry-After.

func newMessagesVerdictHandler(t *testing.T, p provider.Provider) (*AnthropicHandler, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	usageSvc, db := newUsageSvc(t)
	reg := provider.NewRegistry()
	reg.Register("fake", p)
	resolver := routerpkg.NewResolver(reg, &messagesVerdictModels{}, nil, map[routerpkg.StrategyName]routerpkg.RoutingStrategy{
		routerpkg.StrategyWeightedRandom: &routerpkg.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	return &AnthropicHandler{
		svc:      service.NewGatewayService(resolver, nil, nil, nil, nil),
		resolver: resolver,
		usageSvc: usageSvc,
	}, db
}

type messagesVerdictModels struct{}

func (*messagesVerdictModels) FindByModelName(_ context.Context, name string, _ int64) ([]model.ProviderModel, error) {
	if name != "test-model" {
		return nil, nil
	}
	return []model.ProviderModel{{
		ID: 1, ModelName: name, ProviderModel: "fake-model", Weight: 100, Status: 1,
		ExtraConfig: datatypes.JSON(`{}`),
		Provider:    model.Provider{Name: "fake", Status: 1},
	}}, nil
}

func postMessagesVerdict(h *AnthropicHandler, stream bool) *httptest.ResponseRecorder {
	body := `{"model":"test-model","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`
	if stream {
		body = `{"model":"test-model","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("api_key", &model.APIKey{ID: 42})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	h.HandleMessages(c)
	return w
}

func TestMessages_UpstreamVerdictKeepsItsStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		stream     bool
		want       int
		wantType   string
		retryAfter string
	}{
		{"413", http.StatusRequestEntityTooLarge, `{"error":{"message":"Request body too large","type":"invalid_request_error"}}`, false,
			http.StatusRequestEntityTooLarge, "invalid_request_error", ""},
		{"413, stream", http.StatusRequestEntityTooLarge, `{"error":{"message":"Request body too large","type":"invalid_request_error"}}`, true,
			http.StatusRequestEntityTooLarge, "invalid_request_error", ""},
		{"400, stream", http.StatusBadRequest, `{"error":{"message":"Invalid max_tokens","type":"invalid_request_error","param":"max_tokens"}}`, true,
			http.StatusBadRequest, "invalid_request_error", ""},
		{"a 404 for a resource the request named", http.StatusNotFound, `{"error":{"message":"Item not found","type":"invalid_request_error","code":"file_not_found"}}`, false,
			http.StatusNotFound, "invalid_request_error", ""},
		{"429, stream", http.StatusTooManyRequests, `{"error":{"message":"slow down","type":"rate_limit_error"}}`, true,
			http.StatusTooManyRequests, "rate_limit_error", "3"},
		{"500, stream", http.StatusInternalServerError, `{"error":{"message":"boom","type":"api_error"}}`, true,
			http.StatusInternalServerError, "api_error", ""},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			p := &verdictProvider{name: "fake"}
			p.refuseWith(provider.ErrorFromResponse(tc.status, []byte(tc.body), http.Header{"Retry-After": {"3"}}))
			h, db := newMessagesVerdictHandler(t, p)

			w := postMessagesVerdict(h, tc.stream)
			rows := waitForUsageRows(t, db, 1)
			assert.Equal(t, tc.want, w.Code, "body=%s", w.Body.String())
			assert.NotContains(t, w.Header().Get("Content-Type"), "text/event-stream", "a failure before the first byte is not a stream")
			assert.Contains(t, w.Body.String(), `"type":"`+tc.wantType+`"`, "body=%s", w.Body.String())
			if tc.retryAfter != "" {
				assert.Equal(t, tc.retryAfter, w.Header().Get("Retry-After"))
			}
			assert.Equal(t, tc.want, rows[0].StatusCode, "the ledger records the status the client got")
			if tc.status != http.StatusTooManyRequests && tc.want < 500 {
				// A verdict on the request is relayed in the upstream's own words.
				var got struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got), w.Body.String())
				assert.NotContains(t, got.Error.Message, "provider ", "the upstream's own words, without the gateway's label: %q", got.Error.Message)
			}
		})
	}
}

// A stream that connects is still a stream: its status and headers are
// written once the upstream has taken the request.
func TestMessages_StreamStartsOnceConnected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, db := newMessagesVerdictHandler(t, &verdictProvider{name: "fake"})

	w := postMessagesVerdict(h, true)
	waitForUsageRows(t, db, 1)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Header().Get("Content-Type"), "text/event-stream")
	assert.Contains(t, w.Body.String(), "event: message_start", "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "event: message_stop", "body=%s", w.Body.String())

	plain := postMessagesVerdict(h, false)
	waitForUsageRows(t, db, 2)
	require.Equal(t, http.StatusOK, plain.Code, "body=%s", plain.Body.String())
	assert.Contains(t, plain.Header().Get("Content-Type"), "application/json")
}
