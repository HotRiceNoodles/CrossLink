package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A route that answers 200 with an error in the body did not serve the request.
// Read as a response, it ended the chain right there: an empty answer for the
// client, booked as this route's success.

func overloaded200Upstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	hits := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"error":{"message":"The model is overloaded.","type":"server_error"}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

func TestGateway_ErrorInsideA200_FailsOverToTheNextRoute(t *testing.T) {
	t.Parallel()

	badSrv, badHits := overloaded200Upstream(t)
	anSrv, cr, _ := anthropicUpstream(t, http.StatusOK)

	reg := provider.NewRegistry()
	reg.Register("bad", provider.NewOpenAICompatible("bad", badSrv.URL, 5*time.Second))
	anth, err := provider.NewAnthropicProvider("fb", anSrv.URL, "k", []byte(`{"api_version":"2023-06-01"}`), 5*time.Second)
	require.NoError(t, err)
	reg.Register("fb", anth)
	resolver := matrixResolver(reg,
		model.ProviderModel{ID: 51, ModelName: "m200", ProviderModel: "p1", Weight: 5, Priority: 1, Status: 1, Provider: model.Provider{Name: "bad", Status: 1, ID: 5}},
		model.ProviderModel{ID: 52, ModelName: "m200", ProviderModel: "p2", Weight: 1, Priority: 2, Status: 1, Provider: model.Provider{Name: "fb", Status: 1, ID: 6}},
	)
	svc := NewGatewayService(resolver, reg, nil, nil, nil)

	res, err := svc.Chat(context.Background(), &domain.AnthropicRequest{
		Model: "m200", MaxTokens: 32, Messages: makeMessages("hi"),
	}, "", 0)
	require.NoError(t, err, "the chain must move past the route that answered with an error")
	assert.Equal(t, "fb", res.ProviderName)
	// The timeline says what the upstream really sent, not the status the
	// error is treated as.
	if badHits.Load() > 0 && len(res.Attempts) > 0 {
		assert.Equal(t, http.StatusOK, res.Attempts[0].UpstreamStatus, "the failed attempt's upstream status")
	}
	if badHits.Load() == 0 {
		t.Log("fb won the weighted primary pick; the lying primary was skipped")
	} else {
		assert.Greater(t, cr.count(), 0, "the failing route was tried first, then the next one")
	}
}

// Alone, the error is the upstream's — not an empty success with nothing in it.
func TestGateway_ErrorInsideA200_AloneIsTheUpstreamsError(t *testing.T) {
	t.Parallel()

	badSrv, _ := overloaded200Upstream(t)
	reg := provider.NewRegistry()
	reg.Register("bad", provider.NewOpenAICompatible("bad", badSrv.URL, 5*time.Second))
	resolver := matrixResolver(reg,
		model.ProviderModel{ID: 61, ModelName: "m200", ProviderModel: "p1", Weight: 1, Status: 1, Provider: model.Provider{Name: "bad", Status: 1, ID: 6}},
	)
	svc := NewGatewayService(resolver, reg, nil, nil, nil)

	res, err := svc.Chat(context.Background(), &domain.AnthropicRequest{
		Model: "m200", MaxTokens: 32, Messages: makeMessages("hi"),
	}, "", 0)
	require.Nil(t, res, "an error in a 200 is not a response")
	require.Error(t, err)

	var routeErr *RouteError
	require.ErrorAs(t, err, &routeErr)
	var pe *provider.ProviderError
	require.ErrorAs(t, routeErr.Inner, &pe)
	assert.True(t, pe.InSuccessBody)
	assert.Equal(t, provider.ErrorServer, provider.ClassifyError(routeErr.Inner))
	assert.False(t, provider.RequestRejection(err), "held against the route, as any failure of its own")
	assert.True(t, errors.Is(err, routeErr.Inner) || errors.As(err, &pe))
}
