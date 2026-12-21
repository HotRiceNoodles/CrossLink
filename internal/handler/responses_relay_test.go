package handler

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	routerpkg "github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// The raw passthrough relay copies the upstream's bytes itself, outside the
// engine and the provider's stream reader, so it has to carry their caps:
// one line at most responsesMaxSSELineBytes, an idle watchdog, a time cap on
// the whole stream — and once the first byte is out, a relay that stops is
// closed out, never retried on another route.

func TestResponsesSSEReader(t *testing.T) {
	t.Parallel()
	readAll := func(t *testing.T, in string) (string, error) {
		t.Helper()
		src := newResponsesSSEReader(strings.NewReader(in))
		var out strings.Builder
		for {
			line, err := src.readLine()
			out.Write(line)
			if err != nil {
				if err == io.EOF {
					return out.String(), nil // the stream ended cleanly
				}
				return out.String(), err
			}
		}
	}

	t.Run("lines come back as they were, with their newlines", func(t *testing.T) {
		t.Parallel()
		in := "event: a\ndata: {}\n\n" + "data:no-space\n" + "\n" + ": comment\n"
		out, err := readAll(t, in)
		require.NoError(t, err)
		assert.Equal(t, in, out)
	})

	t.Run("a trailing partial line is returned with io.EOF", func(t *testing.T) {
		t.Parallel()
		out, err := readAll(t, "data: {}\n\ndata: {par")
		require.NoError(t, err)
		assert.Equal(t, "data: {}\n\ndata: {par", out, "the partial line is not dropped")
	})

	t.Run("empty input", func(t *testing.T) {
		t.Parallel()
		src := newResponsesSSEReader(strings.NewReader(""))
		line, err := src.readLine()
		assert.ErrorIs(t, err, io.EOF)
		assert.Empty(t, line)
	})

	t.Run("a line longer than the reader's buffer is reassembled whole", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("字", 100000) // 300 KB, over three 64 KB buffers
		in := "data: " + long + "\n"
		out, err := readAll(t, in)
		require.NoError(t, err)
		assert.Equal(t, in, out)
	})

	t.Run("a line at the cap is kept, one over it is refused and not retained", func(t *testing.T) {
		t.Parallel()
		atCap := "data: " + strings.Repeat("a", responsesMaxSSELineBytes-len("data: ")-1) + "\n"
		out, err := readAll(t, atCap)
		require.NoError(t, err)
		assert.Len(t, out, responsesMaxSSELineBytes)

		src := newResponsesSSEReader(strings.NewReader("data: " + strings.Repeat("a", responsesMaxSSELineBytes) + "\n"))
		line, err := src.readLine()
		require.ErrorIs(t, err, errResponsesLineTooLong)
		assert.Empty(t, line, "nothing of the oversized line is handed out")
		assert.Nil(t, src.pending, "and nothing of it is kept")
	})

	t.Run("a read error is reported after the line it came with", func(t *testing.T) {
		t.Parallel()
		src := newResponsesSSEReader(io.MultiReader(
			strings.NewReader("data: {}\n"),
			&responsesFailingReader{err: errors.New("boom")}))
		line, err := src.readLine()
		require.NoError(t, err)
		assert.Equal(t, "data: {}\n", string(line))
		_, err = src.readLine()
		require.ErrorContains(t, err, "boom")
	})
}

type responsesFailingReader struct{ err error }

func (r *responsesFailingReader) Read([]byte) (int, error) { return 0, r.err }

// responsesStalledBody is an upstream body that sends a prefix and then
// never another byte until it is closed — or, with ctx set, until the
// context ends, which is what the real transport does to a request whose
// context is cancelled.
type responsesStalledBody struct {
	prefix []byte
	ctx    context.Context
	sent   bool
	closed chan struct{}
	once   sync.Once
}

func (b *responsesStalledBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, b.prefix), nil
	}
	if b.ctx != nil {
		select {
		case <-b.closed:
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		}
	} else {
		<-b.closed
	}
	return 0, io.ErrClosedPipe
}

func (b *responsesStalledBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// responsesBrokenBody is an upstream body that sends its bytes and then fails.
type responsesBrokenBody struct {
	data []byte
	off  int
}

func (b *responsesBrokenBody) Read(p []byte) (int, error) {
	if b.off >= len(b.data) {
		return 0, io.ErrUnexpectedEOF
	}
	n := copy(p, b.data[b.off:])
	b.off += n
	return n, nil
}

func (b *responsesBrokenBody) Close() error { return nil }

// responsesGoneWriter is a client that stopped reading: the context's real
// writer with every body write failing.
type responsesGoneWriter struct{ gin.ResponseWriter }

func (w *responsesGoneWriter) Write([]byte) (int, error) {
	return 0, errors.New("write: broken pipe")
}
func (w *responsesGoneWriter) WriteString(string) (int, error) {
	return 0, errors.New("write: broken pipe")
}

type responsesCountingReader struct {
	r     io.Reader
	reads atomic.Int64
}

func (r *responsesCountingReader) Read(p []byte) (int, error) {
	r.reads.Add(1)
	return r.r.Read(p)
}

const responsesSSECreated = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_s","object":"response","status":"in_progress"}}` + "\n\n"

func responsesSSEDelta(text string) string {
	return "event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":` + strconv.Quote(text) + "}\n\n"
}

// responsesStreamFixture serves a streaming /v1/responses over a chain, as an
// API-key holder calls it, with the usage rows landing in db.
type responsesStreamFixture struct {
	h      *ResponsesHandler
	db     *gorm.DB
	health *provider.HealthTracker
}

func newResponsesStreamFixture(t *testing.T, specs ...responsesRouteSpec) *responsesStreamFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc, db := newUsageSvc(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { _ = rdb.Close() })
	reg := provider.NewRegistry()
	rows := make([]model.ProviderModel, 0, len(specs))
	for i, s := range specs {
		reg.Register(s.name, s.prov)
		rows = append(rows, model.ProviderModel{
			ID: int64(i + 1), ProviderModel: s.name + "-model", Weight: s.weight, Status: 1,
			ExtraConfig: datatypes.JSON(s.extra), Provider: model.Provider{ID: int64(i + 1), Name: s.name, Status: 1},
		})
	}
	f := &responsesStreamFixture{db: db, health: provider.NewHealthTracker()}
	repo := &stubProviderModelRepo{data: map[string][]model.ProviderModel{"test-model": rows}}
	f.h = NewResponsesHandler(routerpkg.NewResolver(reg, repo, f.health,
		map[routerpkg.StrategyName]routerpkg.RoutingStrategy{routerpkg.StrategyWeightedRandom: &routerpkg.WeightedRandomStrategy{}},
		nil, nil, nil, nil), svc, nil, nil, nil, service.NewIdempotencyCache(rdb), nil)
	return f
}

func (f *responsesStreamFixture) post(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("api_key", &model.APIKey{ID: 7}) })
	r.POST("/v1/responses", f.h.HandleResponses)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"test-model","input":"hi","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// postInBackground posts on another goroutine, for relays that are expected
// to end by a timer rather than by the upstream.
func (f *responsesStreamFixture) postInBackground(t *testing.T) <-chan *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.post(t) }()
	return done
}

func awaitStream(t *testing.T, done <-chan *httptest.ResponseRecorder) string {
	t.Helper()
	select {
	case w := <-done:
		return w.Body.String()
	case <-time.After(5 * time.Second):
		t.Fatal("the relay did not end on its own")
		return ""
	}
}

// One upstream line past the cap used to be buffered whole, without bound.
func TestResponsesStream_LineOverTheCapEndsTheStream(t *testing.T) {
	var huge strings.Builder
	huge.WriteString(responsesSSECreated)
	huge.WriteString("data: ")
	for huge.Len() < responsesMaxSSELineBytes+64 {
		huge.WriteString(strings.Repeat("x", 64<<10))
	}
	huge.WriteString("\n\n")
	up := &responsesScriptedProvider{name: "raw-huge", answers: []responsesAnswer{{status: 200, body: huge.String()}}}
	backup := &responses3BCapturingProvider{}
	f := newResponsesStreamFixture(t,
		responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`},
		responsesRouteSpec{name: backup.Name(), prov: backup},
	)

	w := f.post(t)
	body := w.Body.String()
	assert.Equal(t, http.StatusOK, w.Code, "the stream had started")
	assert.Contains(t, body, responsesSSECreated, "what was relayed before the line is the client's")
	assert.Contains(t, body, "stream_interrupted")
	assert.Contains(t, body, "upstream stream line exceeds the size limit")
	assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"), "the stream is closed for the client")
	assert.NotContains(t, body, strings.Repeat("x", 1024), "nothing of the oversized line is relayed")
	assert.Nil(t, backup.got, "the response header is gone: the next route is never tried")

	rows := waitForUsageRows(t, f.db, 1)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].ProviderID)
	assert.NotZero(t, *rows[0].ProviderID, "the turn is on the ledger, attributed to the route that streamed")
}

// A connected-but-silent upstream used to hold the relay — and its
// goroutine, its connection and its concurrency slot — for as long as the
// client stayed. (Sequential, and it restores the global it sets: the idle
// timeout is package state.)
func TestResponsesStream_SilentUpstreamIsCut(t *testing.T) {
	prevIdle := provider.StreamIdleTimeout()
	t.Cleanup(func() { provider.SetStreamIdleTimeout(prevIdle) })
	provider.SetStreamIdleTimeout(80 * time.Millisecond)

	up := &responsesScriptedProvider{name: "raw-silent", respond: func(context.Context) (io.ReadCloser, int, http.Header, error) {
		return &responsesStalledBody{prefix: []byte(responsesSSECreated + responsesSSEDelta("first")), closed: make(chan struct{})}, 200, nil, nil
	}}
	f := newResponsesStreamFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	body := awaitStream(t, f.postInBackground(t))
	assert.Contains(t, body, responsesSSEDelta("first"))
	assert.Contains(t, body, "stream_interrupted")
	assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))
}

// The whole stream runs under one time cap, as a translated stream does.
// (Sequential, and it restores the global it sets.)
func TestResponsesStream_TimeCapEndsTheStream(t *testing.T) {
	prevCap := service.StreamMaxDuration()
	t.Cleanup(func() { service.SetStreamMaxDuration(prevCap) })
	service.SetStreamMaxDuration(120 * time.Millisecond)

	up := &responsesScriptedProvider{name: "raw-slow", respond: func(ctx context.Context) (io.ReadCloser, int, http.Header, error) {
		return &responsesStalledBody{prefix: []byte(responsesSSECreated + responsesSSEDelta("first")), ctx: ctx, closed: make(chan struct{})}, 200, nil, nil
	}}
	f := newResponsesStreamFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	body := awaitStream(t, f.postInBackground(t))
	assert.Contains(t, body, responsesSSEDelta("first"))
	assert.Contains(t, body, "stream exceeded the maximum duration")
	assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))
}

// A client that stops reading ends the relay: the upstream is not pulled
// until it runs dry.
func TestResponsesRelay_ClientGoneStopsPullingTheUpstream(t *testing.T) {
	t.Parallel()
	var stream strings.Builder
	stream.WriteString(responsesSSECreated)
	for i := 0; i < 2000; i++ {
		stream.WriteString(responsesSSEDelta("more text"))
	}
	upstream := &responsesCountingReader{r: strings.NewReader(stream.String())}

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Writer = &responsesGoneWriter{ResponseWriter: c.Writer}

	err := streamRawWithPeek(c, upstream, nil, "raw")
	require.ErrorIs(t, err, errResponsesClientGone)
	assert.Less(t, upstream.reads.Load(), int64(8), "reads so far: %d", upstream.reads.Load())
}

// A relay that fails after its first byte used to fall through to the next
// route with the response header already sent, appending a second stream to
// the same response.
func TestResponsesStream_MidStreamFailureDoesNotFallThrough(t *testing.T) {
	broken := responsesSSECreated + responsesSSEDelta("partial answer") + responsesSSEDelta(" cut")
	up := &responsesScriptedProvider{name: "raw-breaks", respond: func(context.Context) (io.ReadCloser, int, http.Header, error) {
		return &responsesBrokenBody{data: []byte(broken)}, 200, nil, nil
	}}
	backup := &responses3BCapturingProvider{}
	f := newResponsesStreamFixture(t,
		responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`},
		responsesRouteSpec{name: backup.Name(), prov: backup},
	)

	w := f.post(t)
	body := w.Body.String()
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, strings.Count(body, "event: response.created"), "one stream in the response")
	assert.Contains(t, body, responsesSSEDelta("partial answer"))
	assert.Contains(t, body, "stream_interrupted")
	assert.Contains(t, body, "upstream stream ended prematurely")
	assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))
	assert.Nil(t, backup.got, "the next route is never tried")

	rows := waitForUsageRows(t, f.db, 1)
	require.Len(t, rows, 1)
	assert.Equal(t, 200, rows[0].StatusCode)
	require.NotNil(t, rows[0].ProviderID)
	assert.Equal(t, int64(1), *rows[0].ProviderID, "attributed to the route that streamed")
}

// A passthrough route refusing a stream at connect used to leave no trace:
// the client got a bare "no streaming responses provider available" and the
// route's health never heard of it.
func TestResponsesStream_RouteRefusalIsFiledAndCounted(t *testing.T) {
	up := &responsesScriptedProvider{name: "raw-refuses", answers: []responsesAnswer{{status: 503, body: responsesVendorError}}}
	f := newResponsesStreamFixture(t, responsesRouteSpec{name: up.name, prov: up, weight: 1, extra: `{"supports_responses":true}`})

	w := f.post(t)
	require.Equal(t, http.StatusBadGateway, w.Code)
	err := responsesErrorOf(t, w)
	assert.Equal(t, "server_error", err["code"])
	assert.Equal(t, "provider error (503): deployment internal-xyz: quota state exhausted", err["message"],
		"the same sanitized message the non-stream path answers")

	rows := waitForUsageRows(t, f.db, 1)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].UpstreamStatus)
	assert.Equal(t, 503, *rows[0].UpstreamStatus)

	opened := false
	for i := 0; i < 12 && !opened; i++ {
		f.post(t)
		opened = !f.health.IsHealthyModel(up.name, up.name+"-model")
	}
	assert.True(t, opened, "refused connects count toward the route's circuit, as on the non-stream path")
}

// A relay that stopped tells the client why — unless the client left or the
// relay already did — and the cause itself stays in the server log.
func TestResponsesRelayEnd_TellsOnlyAClientThatIsStillThere(t *testing.T) {
	t.Parallel()
	told := func(err error, streamCtx context.Context, clientGone bool) string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		if clientGone {
			ctx, cancel := context.WithCancel(context.Background())
			c.Request = c.Request.WithContext(ctx)
			cancel()
		}
		responsesRelayEnd(c, err, streamCtx)
		return w.Body.String()
	}
	streamCtx, cancelStream := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancelStream()
	<-streamCtx.Done()

	assert.Empty(t, told(errors.New("not a relay error"), context.Background(), false), "an error that is not the relay's is none of its business")
	assert.Empty(t, told(&responsesRelayError{cause: errResponsesLineTooLong, told: true}, context.Background(), false), "already told by the relay")
	assert.Empty(t, told(responsesRelayStopped(errors.New("read failed")), context.Background(), true), "the client is gone")

	byCap := told(responsesRelayStopped(streamCtx.Err()), streamCtx, false)
	assert.Contains(t, byCap, "stream exceeded the maximum duration")
	assert.True(t, strings.HasSuffix(byCap, "data: [DONE]\n\n"))

	cut := told(responsesRelayStopped(errors.New(`Post "http://10.1.2.3:8080/v1/responses": read: connection reset`)), context.Background(), false)
	assert.Contains(t, cut, "upstream stream ended prematurely")
	assert.NotContains(t, cut, "10.1.2.3", "the cause stays in the server log")
	assert.True(t, strings.HasSuffix(cut, "data: [DONE]\n\n"))
}
