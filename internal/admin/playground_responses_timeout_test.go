package admin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"gorm.io/gorm"
)

// Audit #19: the native Responses relay read the upstream with no bound of
// its own. A connected-but-silent upstream parked it forever, a line without
// newlines was buffered whole before the size check, and nothing applied the
// gateway's whole-stream cap. Not parallel: the stream settings are
// package state that app.go wires from config.

// withStreamSettings runs the test with the given package-level stream
// settings and restores the previous ones after.
func withStreamSettings(t *testing.T, set func()) {
	t.Helper()
	idle, max := provider.StreamIdleTimeout(), service.StreamMaxDuration()
	set()
	t.Cleanup(func() {
		provider.SetStreamIdleTimeout(idle)
		service.SetStreamMaxDuration(max)
	})
}

// pgStallBody delivers a prefix, then stays silent until closed.
type pgStallBody struct {
	prefix io.Reader
	closed chan struct{}
	once   sync.Once
}

func (b *pgStallBody) Read(p []byte) (int, error) {
	if b.prefix != nil {
		n, err := b.prefix.Read(p)
		if err == io.EOF {
			b.prefix, err = nil, nil
		}
		if n > 0 {
			return n, nil
		}
	}
	<-b.closed
	return 0, errors.New("upstream body closed")
}

func (b *pgStallBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func (b *pgStallBody) isClosed() bool {
	select {
	case <-b.closed:
		return true
	default:
		return false
	}
}

// relayReturns runs the relay and fails the test if it has not returned
// within a few seconds — the pre-fix behavior was to wait forever.
func relayReturns(t *testing.T, run func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		run()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay is still waiting on its upstream")
	}
}

func TestPgCopySSEGuarded_SilentUpstreamEndsTheRelay(t *testing.T) {
	withStreamSettings(t, func() { provider.SetStreamIdleTimeout(150 * time.Millisecond) })
	const first = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"

	for _, tc := range []struct {
		mode     string
		released bool
	}{
		{"window", true}, // what arrived was passed through as it came
		{"strict", true}, // held until the end check, then released
		{"strict-fail-closed", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			var svc = guardrailSvcForRelay(t, tc.mode)
			body := &pgStallBody{prefix: strings.NewReader(first), closed: make(chan struct{})}
			c, w := newTestContext(t, http.MethodPost, "/admin/api/playground/responses", nil)
			relayReturns(t, func() { pgCopySSEGuarded(c, body, svc, "native-model") })

			out := w.Body.String()
			assert.True(t, body.isClosed(), "the silent upstream must be closed")
			if tc.released {
				assert.Contains(t, out, `"delta":"hello"`)
				assert.Contains(t, out, `"type":"stream_error"`)
				assert.Contains(t, out, "upstream stream stalled")
			} else {
				assert.NotContains(t, out, `"delta":"hello"`, "an unverifiable stream releases nothing")
			}
		})
	}
}

// guardrailSvcForRelay builds the guardrail service the relay runs under.
func guardrailSvcForRelay(t *testing.T, mode string) *guardrail.GuardrailService {
	t.Helper()
	switch mode {
	case "window":
		_, gs := pgRespGuardSetup(t, "window")
		return gs
	case "strict":
		_, gs := pgRespGuardSetup(t, "strict")
		return gs
	default:
		return pgFailingGuardrailSvc(t, false)
	}
}

// pgEndlessReader yields the same byte forever and counts what was consumed.
type pgEndlessReader struct{ consumed atomic.Int64 }

func (r *pgEndlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	r.consumed.Add(int64(len(p)))
	return len(p), nil
}

func TestPgCopySSEGuarded_UnterminatedLineIsCutOffAsItArrives(t *testing.T) {
	upstream := &pgEndlessReader{}
	c, w := newTestContext(t, http.MethodPost, "/admin/api/playground/responses", nil)
	relayReturns(t, func() {
		// 8 MiB with no newline.
		pgCopySSEGuarded(c, io.NopCloser(io.LimitReader(upstream, 8<<20)), nil, "m")
	})

	assert.Contains(t, w.Body.String(), "upstream stream line exceeds size limit")
	// Read in slices and dropped at the cap: the relay stops pulling long
	// before the whole line would have arrived.
	assert.LessOrEqual(t, upstream.consumed.Load(), int64(pgMaxSSELineBytes+(128<<10)),
		"bytes pulled from the upstream before giving up")
}

// pgHangingBody never returns from Read until its context ends or it is closed.
type pgHangingBody struct {
	ctx    context.Context
	closed chan struct{}
	once   sync.Once
}

func (b *pgHangingBody) Read([]byte) (int, error) {
	select {
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	case <-b.closed:
		return 0, errors.New("upstream body closed")
	}
}

func (b *pgHangingBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

type pgHangingProvider struct {
	pgRespNativeProvider
	body func(ctx context.Context) io.ReadCloser
}

func (p *pgHangingProvider) Responses(ctx context.Context, _ []byte, _ string) (io.ReadCloser, int, error) {
	return p.body(ctx), 200, nil
}

// pgHangingHandler wires a provider whose Responses body never ends.
func pgHangingHandler(t *testing.T, db *gorm.DB, gs *guardrail.GuardrailService, p *pgHangingProvider) *PlaygroundHandler {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register("native", p)
	resolver := router.NewResolver(reg, &pgNativeModelRepo{}, nil, map[router.StrategyName]router.RoutingStrategy{
		router.StrategyWeightedRandom: &router.WeightedRandomStrategy{},
	}, nil, nil, nil, nil)
	return NewPlaygroundHandler(resolver, service.NewUsageService(repository.NewUsageLogRepo(db)), nil, nil, nil, gs, nil)
}

func TestPlaygroundResponsesNativeStream_CarriesTheGatewayCaps(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name string
		set  func()
		want string
	}{
		{"idle timeout closes a silent upstream", func() { provider.SetStreamIdleTimeout(150 * time.Millisecond) }, "upstream stream stalled"},
		{"max duration ends a stream that never ends", func() { service.SetStreamMaxDuration(200 * time.Millisecond) }, "stream exceeded maximum duration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withStreamSettings(t, tc.set)
			db, gs := pgRespGuardSetup(t, "window")
			p := &pgHangingProvider{
				pgRespNativeProvider: pgRespNativeProvider{name: "native"},
				body: func(ctx context.Context) io.ReadCloser {
					return &pgHangingBody{ctx: ctx, closed: make(chan struct{})}
				},
			}
			h := pgHangingHandler(t, db, gs, p)

			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- pgNativeRequest(t, h, true, nil) }()
			var w *httptest.ResponseRecorder
			select {
			case w = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler is still relaying a stream that should have been ended")
			}
			assert.Contains(t, w.Body.String(), tc.want)
		})
	}
}
