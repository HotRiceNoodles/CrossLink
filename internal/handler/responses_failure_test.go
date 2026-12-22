package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// responsesFailingProvider is an upstream that refuses every call with the
// configured error, per lane.
type responsesFailingProvider struct {
	name         string
	chatErr      error
	streamErr    error
	responsesErr error
}

func (p *responsesFailingProvider) Chat(context.Context, *domain.OpenAIRequest, string) (*domain.OpenAIResponse, error) {
	return nil, p.chatErr
}

func (p *responsesFailingProvider) StreamChat(context.Context, *domain.OpenAIRequest, string) (<-chan domain.SSEChunk, error) {
	return nil, p.streamErr
}

func (p *responsesFailingProvider) Responses(context.Context, []byte, string) (io.ReadCloser, int, error) {
	return nil, 0, p.responsesErr
}

func (p *responsesFailingProvider) Name() string { return p.name }

var (
	_ provider.Provider          = (*responsesFailingProvider)(nil)
	_ provider.ResponsesProvider = (*responsesFailingProvider)(nil)
)

// postResponsesFailure drives one /v1/responses request, as an API-key holder
// calls it, through an upstream that refuses it, and returns the answer with
// the database the usage row lands in.
func postResponsesFailure(t *testing.T, extraCfg string, prov provider.Provider, stream bool) (*httptest.ResponseRecorder, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	h := NewResponsesHandler(newImageTestResolverFor(t, extraCfg, prov), svc, nil, nil, nil, nil, nil)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 7}) })
	r.POST("/v1/responses", h.HandleResponses)
	body := responsesIdemBody
	if stream {
		body = `{"model":"test-model","input":"hi","stream":true}`
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w, db
}

func responsesErrorOf(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out), "body=%s", w.Body.String())
	return out
}

// A dispatch no route could serve is answered the way chat answers it, and
// filed with what the upstream said. It used to be a blanket 502 carrying the
// raw error — the upstream's address included for a transport failure — and
// a row that said nothing about the cause.
func TestResponsesFailure_IsAnsweredAndFiledLikeChat(t *testing.T) {
	transport := errors.New(`Post "http://10.1.2.3:8080/v1/chat/completions": dial tcp 10.1.2.3:8080: connectex: No connection could be made`)
	long := strings.Repeat("x", 500)
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantMsg    string // "" = only the properties below are checked
		// properties of the message, when its exact text is not pinned
		omitAddress bool
		redacted    bool
		atMost      int
		wantRetry   string // Retry-After header
		// wantErrorType is the usage row's error_type; "" = provider_error.
		// A verdict on the request is typed as the client's doing instead.
		wantErrorType string
	}{
		{
			name: "the upstream's 400 is the client's 400, in the upstream's words", wantStatus: 400, wantCode: "invalid_request_error",
			wantMsg: "Unsupported parameter: foo.", wantErrorType: "invalid_request_error",
			err: &provider.ProviderError{StatusCode: 400, ErrorType: provider.ErrorBadRequest, Message: "provider bad request: Unsupported parameter: foo.",
				UpstreamMessage: "Unsupported parameter: foo.", Code: "unsupported_parameter", Type: "invalid_request_error", Param: "foo"},
		},
		{
			name: "422 likewise", wantStatus: 422, wantCode: "invalid_request_error", wantMsg: "invalid value", wantErrorType: "invalid_request_error",
			err: &provider.ProviderError{StatusCode: 422, Message: "provider error (422): invalid value", UpstreamMessage: "invalid value"},
		},
		{
			name: "429 keeps its status and back-off hint", wantStatus: 429, wantCode: "rate_limit_exceeded", wantRetry: "7",
			wantMsg: "provider rate limited: slow down",
			err:     &provider.ProviderError{StatusCode: 429, ErrorType: provider.ErrorRateLimit, Message: "provider rate limited: slow down", UpstreamMessage: "slow down", RetryAfter: 7 * time.Second},
		},
		{
			// The gateway's own label tells the client whose failure it is.
			name: "a 5xx is a gateway failure", wantStatus: 502, wantCode: "server_error", wantMsg: "provider error (503): upstream is down",
			err: &provider.ProviderError{StatusCode: 503, ErrorType: provider.ErrorServer, Message: "provider error (503): upstream is down", UpstreamMessage: "upstream is down"},
		},
		{
			name: "a dead upstream credential is never the client's 401", wantStatus: 502, wantCode: "server_error", wantMsg: "provider auth failed: bad key",
			err: &provider.ProviderError{StatusCode: 401, ErrorType: provider.ErrorAuth, Message: "provider auth failed: bad key", UpstreamMessage: "bad key"},
		},
		{
			name: "a transport failure names no address", wantStatus: 502, wantCode: "server_error", wantMsg: "upstream provider error", omitAddress: true,
			err: transport,
		},
		{
			name: "an account id in the upstream's words is redacted", wantStatus: 502, wantCode: "server_error", redacted: true,
			err: &provider.ProviderError{StatusCode: 500, ErrorType: provider.ErrorServer, Message: "provider error (500): quota for org-abc123xyz exhausted", UpstreamMessage: "quota for org-abc123xyz exhausted"},
		},
		{
			name: "a long upstream message is cut", wantStatus: 502, wantCode: "server_error", atMost: 200,
			err: &provider.ProviderError{StatusCode: 500, ErrorType: provider.ErrorServer, Message: "provider error (500): " + long, UpstreamMessage: long},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prov := &responsesFailingProvider{name: "resp-fails", chatErr: tt.err, streamErr: tt.err}

			w, db := postResponsesFailure(t, ``, prov, false)
			require.Equal(t, tt.wantStatus, w.Code, "body=%s", w.Body.String())
			body := responsesErrorOf(t, w)
			assert.Equal(t, "error", body["type"])
			assert.Equal(t, tt.wantCode, body["code"])
			msg, _ := body["message"].(string)
			switch {
			case tt.omitAddress:
				assert.NotContains(t, w.Body.String(), "10.1.2.3", "the upstream's address stays server-side")
				assert.NotContains(t, w.Body.String(), "http://", "so does its URL")
			case tt.redacted:
				assert.Contains(t, msg, "[REDACTED]")
				assert.NotContains(t, msg, "org-abc123xyz")
			case tt.atMost > 0:
				assert.LessOrEqual(t, len([]rune(msg)), tt.atMost)
			default:
				assert.Equal(t, tt.wantMsg, msg)
			}
			if tt.wantRetry != "" {
				assert.Equal(t, tt.wantRetry, w.Header().Get("Retry-After"))
			} else {
				assert.Empty(t, w.Header().Get("Retry-After"))
			}

			rows := waitForUsageRows(t, db, 1)
			require.Len(t, rows, 1)
			row := rows[0]
			assert.Equal(t, tt.wantStatus, row.StatusCode, "the row carries the status the client got")
			assert.Equal(t, "responses", row.RouteType)
			assert.Equal(t, "test-model", row.ModelRequested)
			wantType := tt.wantErrorType
			if wantType == "" {
				wantType = "provider_error"
			}
			assert.Equal(t, wantType, row.ErrorType)
			assert.Empty(t, row.ModelUsed, "nothing served the request")
			assert.Empty(t, row.SessionID)
			pe := &provider.ProviderError{}
			if errors.As(tt.err, &pe) {
				require.NotNil(t, row.UpstreamStatus, "the upstream's status is on the row")
				assert.Equal(t, pe.StatusCode, *row.UpstreamStatus)
				if pe.Code != "" {
					require.NotNil(t, row.UpstreamErrorCode)
					assert.Equal(t, pe.Code, *row.UpstreamErrorCode)
				}
				if pe.Param != "" {
					require.NotNil(t, row.UpstreamErrorParam)
					assert.Equal(t, pe.Param, *row.UpstreamErrorParam)
				}
				require.NotNil(t, row.ErrorStage)
				assert.Equal(t, "upstream", *row.ErrorStage)
			} else {
				assert.Nil(t, row.UpstreamStatus, "a transport failure has no upstream status")
			}
			if tt.omitAddress {
				require.NotNil(t, row.ErrorMessage, "the operator still gets the cause")
				assert.Contains(t, *row.ErrorMessage, "10.1.2.3", "in the ledger, which only admins read")
			}
		})
	}
}

// The streaming lanes used to end a failed dispatch with the blanket 502 and
// no row of their own: the middleware's fallback row has neither the model,
// nor the provider, nor the cause.
func TestResponsesFailure_StreamingLanesAreAnsweredAndFiledToo(t *testing.T) {
	t.Run("translation refused at connect", func(t *testing.T) {
		refused := &provider.ProviderError{StatusCode: 400, ErrorType: provider.ErrorBadRequest,
			Message: "provider bad request: too many tokens", UpstreamMessage: "too many tokens", Code: "context_length_exceeded"}
		w, db := postResponsesFailure(t, ``, &responsesFailingProvider{name: "resp-fails", streamErr: refused}, true)

		require.Equal(t, http.StatusBadRequest, w.Code, "the client's own 400, not a 502 to retry against; body=%s", w.Body.String())
		body := responsesErrorOf(t, w)
		assert.Equal(t, "invalid_request_error", body["code"])
		assert.Equal(t, "too many tokens", body["message"])
		rows := waitForUsageRows(t, db, 1)
		require.Len(t, rows, 1)
		assert.Equal(t, 400, rows[0].StatusCode)
		assert.Equal(t, "test-model", rows[0].ModelRequested)
		require.NotNil(t, rows[0].ProviderID)
		assert.NotZero(t, *rows[0].ProviderID)
		require.NotNil(t, rows[0].UpstreamErrorCode)
		assert.Equal(t, "context_length_exceeded", *rows[0].UpstreamErrorCode)
	})

	t.Run("no passthrough route reachable and nothing to translate to", func(t *testing.T) {
		w, db := postResponsesFailure(t, `{"supports_responses":true}`,
			&responsesFailingProvider{name: "resp-fails", responsesErr: errors.New("dial tcp 10.1.2.3:8080: connection refused")}, true)

		require.Equal(t, http.StatusBadGateway, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, "upstream provider error", responsesErrorOf(t, w)["message"])
		rows := waitForUsageRows(t, db, 1)
		require.Len(t, rows, 1)
		assert.Equal(t, 502, rows[0].StatusCode)
		assert.Equal(t, "test-model", rows[0].ModelRequested, "the model is on the row")
		require.NotNil(t, rows[0].ProviderID)
		assert.NotZero(t, *rows[0].ProviderID, "and so is the route that was tried")
	})
}
