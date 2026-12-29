package handler

// Unknown-param census end to end (gateway adaptation plan
// docs/plans/2026-12-09-claude-code-gateway-adaptation.md §8): the production
// admission and census middleware over the real handlers and real adapters.
//
// The tests share the plan-pool harness, which swaps a process-wide runtime,
// so they run sequentially.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/middleware"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/unknownparams"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// censusCollector captures each finished request's rows synchronously, so the
// assertions never race the Redis write.
type censusCollector struct {
	mu      sync.Mutex
	batches [][]unknownparams.Item
}

func (c *censusCollector) Collect(ctx context.Context, ext *domain.ProtocolExtensions) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.batches = append(c.batches, unknownparams.Report(ctx, ext))
}

// rows merges the captured batches by key.
func (c *censusCollector) rows() map[string]unknownparams.Item {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]unknownparams.Item{}
	for _, batch := range c.batches {
		for _, it := range batch {
			row := out[it.Key]
			row.Carried = it.Carried
			row.Seen += it.Seen
			row.Forwarded += it.Forwarded
			row.Stripped += it.Stripped
			row.Refused += it.Refused
			row.Rejected += it.Rejected
			row.RejectedBy = mergeRejections(row.RejectedBy, it.RejectedBy)
			out[it.Key] = row
		}
	}
	return out
}

// mergeRejections adds one request's per-upstream rejections to a row's.
func mergeRejections(total, add []unknownparams.Rejection) []unknownparams.Rejection {
	for _, a := range add {
		seen := false
		for i := range total {
			if total[i].Provider == a.Provider && total[i].Model == a.Model {
				total[i].Count += a.Count
				seen = true
			}
		}
		if !seen {
			total = append(total, a)
		}
	}
	return total
}

// censusRig is the census middleware chain over the harness handlers, in the
// production order: the census opens before admission so it also sees what
// admission refuses.
type censusRig struct {
	r  *gin.Engine
	hs *planHarness // the harness behind the handlers: usage rows, for audit assertions
}

func newCensusRig(t *testing.T, collector unknownparams.Collector, upstream provider.Provider) *censusRig {
	t.Helper()
	hs := newPlanHarnessWith(t, upstream, upstream)
	r := gin.New()
	r.Use(middleware.ReadBodyWithBudget(10<<20, middleware.NewInflightBodyBudget(0), 0))
	r.Use(middleware.UnknownParams(collector))
	r.Use(middleware.Admission())
	seed := func(c *gin.Context) {
		c.Set("api_key", &model.APIKey{ID: 42, PriceMultiplier: 1})
		c.Set("request_id", fmt.Sprintf("req-census-%d", time.Now().UnixNano()))
		c.Set("org_id", int64(1))
	}
	r.POST("/v1/messages", seed, hs.anthropic.HandleMessages)
	r.POST("/v1/chat/completions", seed, hs.h.HandleChatCompletions)
	return &censusRig{r: r, hs: hs}
}

func (rig *censusRig) post(t *testing.T, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	rig.r.ServeHTTP(w, req)
	return w
}

func anthropicUpstream(t *testing.T, url string) provider.Provider {
	t.Helper()
	p, err := provider.NewAnthropicProvider("an", url, "k", nil, 10*time.Second)
	require.NoError(t, err)
	return p
}

func openAIUpstream(_ *testing.T, url string) provider.Provider {
	return provider.NewOpenAICompatible("oa", url, 10*time.Second)
}

// fixedUpstream is an adapter over a server that answers every request with
// the same status and body.
func fixedUpstream(t *testing.T, status int, contentType, body string, newProvider func(*testing.T, string) provider.Provider) provider.Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return newProvider(t, srv.URL)
}

const (
	censusOpenAISSE = "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"}}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"model\":\"glm-5\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
		"data: [DONE]\n\n"
	censusAnthropicSSE = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"glm-5\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":2}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
)

func TestUnknownParamCensus_EndToEnd(t *testing.T) {
	// A Claude Code style request: an unmodeled object, a former reject-list
	// scalar, and a beta value.
	const claudeCode = `{"model":"glm-5","max_tokens":32,"context_management":{"edits":[]},"speed":"fast","messages":[{"role":"user","content":"hi"}]}`
	beta := map[string]string{"anthropic-beta": "context-management-2025-06-27"}
	const openAIExtra = `{"model":"glm-5","messages":[{"role":"user","content":"hi"}],"service_tier":"priority","future_flag":{"a":1}}`
	const anthropicRejects = `{"type":"error","error":{"type":"invalid_request_error","message":"MESSAGE"}}`
	const openAIRejects = `{"error":{"message":"MESSAGE","type":"invalid_request_error"}}`

	okAnthropic := func(t *testing.T) provider.Provider {
		return fixedUpstream(t, http.StatusOK, "application/json", okAnthropicMessage, anthropicUpstream)
	}
	okOpenAI := func(t *testing.T) provider.Provider {
		return fixedUpstream(t, http.StatusOK, "application/json", okOpenAIChat, openAIUpstream)
	}
	sseAnthropic := func(t *testing.T) provider.Provider {
		return fixedUpstream(t, http.StatusOK, "text/event-stream", censusAnthropicSSE, anthropicUpstream)
	}
	sseOpenAI := func(t *testing.T) provider.Provider {
		return fixedUpstream(t, http.StatusOK, "text/event-stream", censusOpenAISSE, openAIUpstream)
	}
	anthropicSays := func(message string) func(*testing.T) provider.Provider {
		return func(t *testing.T) provider.Provider {
			return fixedUpstream(t, http.StatusBadRequest, "application/json",
				strings.Replace(anthropicRejects, "MESSAGE", message, 1), anthropicUpstream)
		}
	}
	openAISays := func(message string) func(*testing.T) provider.Provider {
		return func(t *testing.T) provider.Provider {
			return fixedUpstream(t, http.StatusBadRequest, "application/json",
				strings.Replace(openAIRejects, "MESSAGE", message, 1), openAIUpstream)
		}
	}

	type counts struct{ seen, forwarded, stripped, rejected int64 }
	forwardedAll := func(keys ...string) map[string]counts {
		out := map[string]counts{}
		for _, k := range keys {
			out[k] = counts{1, 1, 0, 0}
		}
		return out
	}
	strippedAll := func(keys ...string) map[string]counts {
		out := map[string]counts{}
		for _, k := range keys {
			out[k] = counts{1, 0, 1, 0}
		}
		return out
	}
	carried := []string{"beta:context-management-2025-06-27", "param:context_management", "param:speed"}
	openAICarried := []string{"param:future_flag", "param:service_tier"}

	cases := []struct {
		name     string
		path     string
		body     string
		headers  map[string]string
		upstream func(*testing.T) provider.Provider
		status   int
		want     map[string]counts
	}{
		{
			name: "anthropic inbound reaches an anthropic upstream",
			path: "/v1/messages", body: claudeCode, headers: beta, upstream: okAnthropic, status: http.StatusOK,
			want: forwardedAll(carried...),
		},
		{
			name: "the same, streaming",
			path: "/v1/messages", headers: beta, upstream: sseAnthropic, status: http.StatusOK,
			body: strings.Replace(claudeCode, `"max_tokens":32,`, `"max_tokens":32,"stream":true,`, 1),
			want: forwardedAll(carried...),
		},
		{
			name: "anthropic inbound crosses to an openai upstream",
			path: "/v1/messages", body: claudeCode, headers: beta, upstream: okOpenAI, status: http.StatusOK,
			want: strippedAll(carried...),
		},
		{
			name: "openai inbound reaches an openai upstream",
			path: "/v1/chat/completions", body: openAIExtra, upstream: okOpenAI, status: http.StatusOK,
			want: forwardedAll(openAICarried...),
		},
		{
			name: "the same, streaming",
			path: "/v1/chat/completions", upstream: sseOpenAI, status: http.StatusOK,
			body: strings.Replace(openAIExtra, `"service_tier"`, `"stream":true,"service_tier"`, 1),
			want: forwardedAll(openAICarried...),
		},
		{
			name: "openai inbound crosses to an anthropic upstream",
			path: "/v1/chat/completions", body: openAIExtra, upstream: okAnthropic, status: http.StatusOK,
			want: strippedAll(openAICarried...),
		},
		{
			name: "upstream rejects the field it names",
			path: "/v1/messages", body: claudeCode, headers: beta, status: http.StatusBadRequest,
			upstream: anthropicSays(`unsupported parameter "context_management"`),
			want: map[string]counts{
				"param:context_management":           {1, 1, 0, 1},
				"param:speed":                        {1, 1, 0, 0},
				"beta:context-management-2025-06-27": {1, 1, 0, 0},
			},
		},
		{
			name: "a rejected stream request counts too",
			path: "/v1/messages", headers: beta, status: http.StatusBadRequest,
			upstream: anthropicSays(`unsupported parameter "context_management"`),
			body:     strings.Replace(claudeCode, `"max_tokens":32,`, `"max_tokens":32,"stream":true,`, 1),
			want: map[string]counts{
				"param:context_management":           {1, 1, 0, 1},
				"param:speed":                        {1, 1, 0, 0},
				"beta:context-management-2025-06-27": {1, 1, 0, 0},
			},
		},
		{
			name: "openai upstream rejects the argument it names",
			path: "/v1/chat/completions", body: openAIExtra, status: http.StatusBadRequest,
			upstream: openAISays("Unrecognized request argument: service_tier"),
			want: map[string]counts{
				"param:service_tier": {1, 1, 0, 1},
				"param:future_flag":  {1, 1, 0, 0},
			},
		},
		{
			name: "a rejection that names nothing counts every forwarded name",
			path: "/v1/messages", body: claudeCode, headers: beta, status: http.StatusBadRequest,
			upstream: anthropicSays("请求参数不合法"),
			want: map[string]counts{
				"beta:context-management-2025-06-27": {1, 1, 0, 1},
				"param:context_management":           {1, 1, 0, 1},
				"param:speed":                        {1, 1, 0, 1},
			},
		},
		{
			name: "a too-long prompt is not a rejection of the carried names",
			path: "/v1/messages", body: claudeCode, headers: beta, status: http.StatusBadRequest,
			upstream: anthropicSays("prompt is too long: 213456 tokens > 200000 maximum"),
			want:     forwardedAll(carried...),
		},
		{
			name: "a request without unknown params reports nothing",
			path: "/v1/messages", body: planMessagesBody, upstream: okAnthropic, status: http.StatusOK,
			want: map[string]counts{},
		},
		{
			// The anthropic surface rejects nothing since 2026-12-10; the
			// openai surface still type-checks its scalar dialect params.
			name: "a request admission rejects reports nothing",
			path: "/v1/chat/completions", status: http.StatusBadRequest,
			body:     `{"model":"glm-5","messages":[{"role":"user","content":"hi"}],"future_flag":1,"enable_thinking":"yes"}`,
			upstream: okOpenAI,
			want:     map[string]counts{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			collector := &censusCollector{}
			rig := newCensusRig(t, collector, tc.upstream(t))
			w := rig.post(t, tc.path, tc.body, tc.headers)
			require.Equal(t, tc.status, w.Code, "body=%s", w.Body.String())

			got := collector.rows()
			require.Len(t, got, len(tc.want), "rows=%v", got)
			for key, want := range tc.want {
				row := got[key]
				assert.Equal(t, want, counts{row.Seen, row.Forwarded, row.Stripped, row.Rejected}, key)
			}
		})
	}
}

// The production collector: the rows reach Redis through the asynchronous
// write and the summary the settings card reads adds up across upstreams.
func TestUnknownParamCensus_LandsInRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	rec := unknownparams.NewRecorder(rdb)

	const claudeCode = `{"model":"glm-5","max_tokens":32,"context_management":{"edits":[]},"messages":[{"role":"user","content":"hi"}]}`
	anthropicWire := fixedUpstream(t, http.StatusOK, "application/json", okAnthropicMessage, anthropicUpstream)
	openaiWire := fixedUpstream(t, http.StatusOK, "application/json", okOpenAIChat, openAIUpstream)

	require.Equal(t, http.StatusOK, newCensusRig(t, rec, anthropicWire).post(t, "/v1/messages", claudeCode, nil).Code)
	require.Equal(t, http.StatusOK, newCensusRig(t, rec, openaiWire).post(t, "/v1/messages", claudeCode, nil).Code)

	// The two rows land through asynchronous writes that do not wait for each
	// other: wait for both before reading the summary, or the forwarded one
	// may not be there yet.
	var got *unknownparams.Summary
	require.Eventually(t, func() bool {
		s, err := rec.Summary(t.Context(), 7)
		got = s
		return err == nil && len(s.Params) == 1 && s.Params[0].Stripped == 1 && s.Params[0].Forwarded == 1
	}, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, 1, got.Total)
	lastSeen := got.Params[0].LastSeen
	got.Params[0].LastSeen = 0
	assert.Equal(t, unknownparams.Item{
		Carried:   unknownparams.Carried{Key: "param:context_management", Name: "context_management", Kind: unknownparams.KindParam, Shape: unknownparams.ShapeObject},
		Seen:      2,
		Forwarded: 1,
		Stripped:  1,
	}, got.Params[0])
	assert.Positive(t, lastSeen)
}

// A streaming request rejected before any SSE byte went out carries the
// upstream's x-should-retry, like the non-stream path does.
func TestAnthropicRoute_StreamRejectionForwardsShouldRetry(t *testing.T) {
	no := false
	p := &rejectingProvider{err: &provider.ProviderError{
		StatusCode: http.StatusBadRequest, ErrorType: provider.ErrorBadRequest,
		UpstreamMessage: upstreamWording, ShouldRetry: &no,
	}}
	hs := newPlanHarnessWith(t, p, p)
	w := hs.messages(t, nil, strings.Replace(claudeCodeStyleBody, "STREAM", "true", 1), false, 0)
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.Equal(t, "false", w.Header().Get("x-should-retry"))
}
