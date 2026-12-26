package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/pool"
)

const maxResponseRead = 50 << 20 // 50 MB cap on response body

const testTimeout = 10 * time.Second

type OpenAICompatibleProvider struct {
	name         string
	baseURL      string
	httpClient   *http.Client
	streamClient *http.Client
}

func NewOpenAICompatible(name, baseURL string, timeout time.Duration) *OpenAICompatibleProvider {
	return &OpenAICompatibleProvider{
		name:         name,
		baseURL:      strings.TrimRight(baseURL, "/"),
		httpClient:   newDefaultClient(timeout),
		streamClient: newStreamClient(),
	}
}

// NewOpenAICompatibleWithTransport is the dependency-injection seam of
// NewOpenAICompatible: it lets the caller supply the RoundTripper used for
// streaming requests (still wrapped with the standard otel/debug layers),
// while non-streaming requests keep the default SSRF-safe clients. Production
// callers use NewOpenAICompatible; tests use this to target httptest servers
// without touching global SSRF state.
func NewOpenAICompatibleWithTransport(name, baseURL string, timeout time.Duration, rt http.RoundTripper) *OpenAICompatibleProvider {
	p := NewOpenAICompatible(name, baseURL, timeout)
	if rt != nil {
		p.streamClient = &http.Client{
			CheckRedirect: guardrail.BlockInternalRedirect,
			Transport:     newWrappedTransport(rt),
		}
	}
	return p
}

func (p *OpenAICompatibleProvider) Name() string { return p.name }

// marshalChatBodyWithExtensions serializes the chat request and merges the
// envelope into the outgoing JSON body — the final hop of the envelope carry
// for openai-protocol upstreams. Bodies with nothing to carry marshal exactly
// as before (byte-for-byte unchanged path).
//
// Three kinds of carry ride through it:
//
//   - registered dialect params (envelope Params with a wire name, e.g.
//     dialect.enable_thinking → enable_thinking): merged verbatim;
//   - anthropic.output_config, the VALUE-TRANSLATING carry: {"effort":"high"}
//     becomes openai's reasoning_effort:"high" and a flat format becomes the
//     nested response_format. Its branch MUST precede the identity path — the
//     generic DialectWireName lookup would otherwise re-emit the raw object
//     under "output_config", which openai-protocol upstreams do not accept;
//   - the raw carry (unmodeled top-level fields, open inbound list): forwarded
//     as-is for an openai-inbound request, stripped with an audit record for
//     an anthropic-inbound one — see bridgeRawParams;
//   - the route's thinking switch (envelope ThinkingDialect): the client's
//     thinking parameter leaves the wire and dialect.enable_thinking takes its
//     place in the upstream's own form — see thinking_switch.go.
func marshalChatBodyWithExtensions(ctx context.Context, providerName string, req *domain.OpenAIRequest) []byte {
	// top_k rides the internal request only; the wire has no form for it
	// unless the route forwards it (auditUntranslatableKnown knows).
	auditUntranslatableKnown(ctx, req, providerName, false, true)
	// The wire takes four stop sequences; a Messages request may carry more.
	req = capStopSequences(ctx, req, providerName)
	body, _ := json.Marshal(req)
	ext := req.Extensions
	if ext == nil {
		return body
	}
	// Reports the carry's fate (forwarded or stripped) for the unknown-param
	// census and audits what cannot ride an openai wire; a no-op otherwise.
	bridgeCarry(ctx, ext, "openai", providerName, req.Model)
	needsRaw := ext.SourceProtocol == "openai" && len(ext.RawParams) > 0
	switchReplaced := thinkingSwitchReplaced(ext, req)
	if len(ext.Params) == 0 && !needsRaw && !switchReplaced {
		return body
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return body
	}
	merged := false
	for key, raw := range ext.Params {
		if key == "anthropic.output_config" {
			// Phase-2: format (structured outputs) shares openai's
			// response_format wire shape — the translation is a key rename.
			var oc struct {
				Effort string          `json:"effort"`
				Format json.RawMessage `json:"format"`
			}
			if json.Unmarshal(raw, &oc) == nil {
				if oc.Effort != "" {
					if effortJSON, err := json.Marshal(oc.Effort); err == nil {
						top["reasoning_effort"] = effortJSON
						merged = true
					}
				}
				if len(oc.Format) > 0 {
					// The envelope keeps format in the SOURCE protocol's
					// shape; an anthropic-inbound one is flat and has to be
					// nested for an openai-protocol upstream.
					top["response_format"] = admission.FormatForOpenAI(ext.SourceProtocol, oc.Format)
					merged = true
				}
			}
			continue
		}
		if key == admission.EnvelopeTopK {
			// The route forwards an Anthropic-inbound top_k (forward_top_k).
			top["top_k"] = raw
			merged = true
			continue
		}
		if key == admission.EnvelopeEnableThinking && ext.ThinkingDialect == admission.ThinkingEffortDialect {
			continue // rendered after the loop: it is the word on reasoning_effort
		}
		wire, ok := admission.DialectWireName(key)
		if !ok {
			continue
		}
		if wire == "enable_thinking" {
			if parent, name, nested := admission.ThinkingSwitchTarget(ext.ThinkingDialect); nested {
				// The route declared a chat-template kwarg as its thinking switch.
				mergeNestedParam(top, parent, name, raw)
				merged = true
				continue
			}
		}
		top[wire] = raw
		merged = true
	}
	if effort, ok := thinkingEffortOnWire(ext); ok {
		top["reasoning_effort"] = effort
		merged = true
	}
	if needsRaw {
		merged = bridgeRawParams(ext, "openai", top) || merged
	}
	if switchReplaced {
		replaceThinkingSwitch(ctx, req, providerName, top)
		merged = true
	}
	if !merged {
		return body
	}
	out, err := json.Marshal(top)
	if err != nil {
		return body
	}
	return out
}

func (p *OpenAICompatibleProvider) Embeddings(ctx context.Context, req *domain.EmbeddingsRequest, apiKey string) (*domain.EmbeddingsResponse, error) {
	url := p.baseURL + "/embeddings"
	body, _ := json.Marshal(req)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}

	var embeddingsResp domain.EmbeddingsResponse
	if err := decodeResponse(resp, &embeddingsResp, maxResponseRead, "embeddings response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &embeddingsResp, nil
}

func (p *OpenAICompatibleProvider) Chat(ctx context.Context, req *domain.OpenAIRequest, apiKey string) (*domain.OpenAIResponse, error) {
	url := p.baseURL + "/chat/completions"
	body := marshalChatBodyWithExtensions(ctx, p.name, req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}

	var openaiResp domain.OpenAIResponse
	if err := decodeResponse(resp, &openaiResp, maxResponseRead, "chat response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &openaiResp, nil
}

// Responses serves the Responses API (/v1/responses) via raw upstream passthrough.
// rawBody is forwarded verbatim to <baseURL>/responses; the upstream's response
// body (JSON or SSE bytes) is returned unread so callers stream/copy it without
// field loss. Only invoked when the model's ExtraConfig sets supports_responses:true.
func (p *OpenAICompatibleProvider) Responses(ctx context.Context, rawBody []byte, apiKey string) (io.ReadCloser, int, error) {
	rc, status, _, err := p.ResponsesWithHeader(ctx, rawBody, apiKey)
	return rc, status, err
}

// ResponsesWithHeader is Responses with the upstream's response header
// alongside the body and status (ResponsesHeaderProvider).
func (p *OpenAICompatibleProvider) ResponsesWithHeader(ctx context.Context, rawBody []byte, apiKey string) (io.ReadCloser, int, http.Header, error) {
	url := p.baseURL + "/responses"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(rawBody))
	if err != nil {
		return nil, 0, nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := p.streamClient.Do(httpReq)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("send request: %w", err)
	}
	return resp.Body, resp.StatusCode, resp.Header, nil
}

func (p *OpenAICompatibleProvider) StreamChat(ctx context.Context, req *domain.OpenAIRequest, apiKey string) (<-chan domain.SSEChunk, error) {
	url := p.baseURL + "/chat/completions"
	reqCopy := *req
	reqCopy.Stream = true
	body := marshalChatBodyWithExtensions(ctx, p.name, &reqCopy)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := p.streamClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		// U-34: parse BEFORE closing — parseProviderError reads the body;
		// the old order lost the error detail and broke connection reuse.
		perr := parseProviderError(resp)
		resp.Body.Close()
		return nil, perr
	}

	ch := make(chan domain.SSEChunk, 64)
	done := make(chan struct{})
	expectedChoices := 1
	if req.N != nil && *req.N > 1 {
		expectedChoices = *req.N
	}
	// Idle watchdog: a connected-but-silent upstream must not pin this
	// goroutine and its connection forever. stopWatch fires on normal end.
	var streamBody io.ReadCloser // io.ReadCloser on purpose: reassigned to the watchdog wrapper below
	streamBody = resp.Body
	var stopWatch func()
	var act *atomic.Int64
	if idle := getStreamIdleTimeout(); idle > 0 {
		iw, stop := watchStreamIdle(resp.Body, idle)
		streamBody, stopWatch, act = iw, stop, iw.Activity()
	}
	go func() {
		if stopWatch != nil {
			defer stopWatch()
		}
		defer close(ch)
		defer close(done)
		defer resp.Body.Close()
		readSSEStream(ctx, streamBody, ch, expectedChoices, act)
	}()
	// Close the body when the context cancels to unblock a scanner blocked in
	// Read. Exits on done as well, so a stream that completes normally does
	// not leak this goroutine.
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		}
		resp.Body.Close()
	}()

	return ch, nil
}

// sendSSEChunk sends one chunk, aborting when the context is cancelled (the
// consumer stopped reading). Returns false when the caller should stop.
func sendSSEChunk(ctx context.Context, ch chan<- domain.SSEChunk, chunk domain.SSEChunk) bool {
	return sendSSEChunkActivity(ctx, ch, chunk, nil)
}

// sendSSEChunkActivity is sendSSEChunk with a stream-progress timestamp.
// While BLOCKED on a full channel (slow/stalled consumer, not upstream
// silence) it retries at idle/4 and refreshes activity — the idle watchdog
// must not cut backpressured streams; the total-duration cap and client
// disconnects bound them instead. A send blocked past a full idle window is
// counted (and logged rate-limited) as POSITIVE backpressure evidence — the
// acceptance criterion is "backpressure events > 0 while watchdog cuts stay
// unchanged", not the absence of cut logs.
func sendSSEChunkActivity(ctx context.Context, ch chan<- domain.SSEChunk, chunk domain.SSEChunk, activity *atomic.Int64) bool {
	if activity == nil {
		select {
		case ch <- chunk:
			return true
		case <-ctx.Done():
			return false
		}
	}
	// Retry interval must stay well below the idle window (idle/4): a
	// heartbeat gap longer than the window reads as a stall — exactly the
	// mis-cut the backpressure regression test catches.
	retry := time.Second
	idle := getStreamIdleTimeout()
	if idle > 0 {
		if q := idle / 4; q < retry {
			retry = q
		}
	}
	if retry < 100*time.Millisecond {
		retry = 100 * time.Millisecond
	}
	blockStart := time.Now()
	overIdle := false
	for {
		select {
		case ch <- chunk:
			if overIdle {
				streamBackpressureEventsTotal.Inc()
				if now := time.Now().UnixNano(); now-lastBackpressureLogNs.Load() > int64(5*time.Second) {
					lastBackpressureLogNs.Store(now)
					slog.Info("stream consumer backpressured: send blocked past idle window, watchdog held",
						"blocked", time.Since(blockStart).Round(time.Millisecond).String(),
						"idle_timeout", idle.String())
				}
			}
			return true
		case <-ctx.Done():
			return false
		case <-time.After(retry):
			activity.Store(time.Now().UnixNano())
			if idle > 0 && !overIdle && time.Since(blockStart) > idle {
				overIdle = true // count at most once per send attempt
			}
		}
	}
}

// upstreamStreamError probes a data payload for an OpenAI-style error object.
// The probe runs on EVERY payload — some upstreams attach the error alongside
// choices — and streams carrying an error frame must be classified as
// interrupted, never as clean completion. Only the error TYPE is retained and
// only after mapping to a fixed category: the upstream type string is
// untrusted content and must never reach logs verbatim.
type upstreamStreamError struct {
	Error *struct {
		Type string `json:"type"`
		Code any    `json:"code"`
	} `json:"error"`
}

// classifyUpstreamErrorType maps an untrusted upstream error type to a fixed
// log-safe category; anything outside the well-known set logs as "unknown".
func classifyUpstreamErrorType(raw string) string {
	switch raw {
	case "server_error", "overloaded_error", "rate_limit_error", "timeout",
		"authentication_error", "permission_error", "invalid_request_error",
		"not_found_error", "api_error", "billing_error", "quota_exceeded":
		return raw
	default:
		return "unknown"
	}
}

// readSSEStream relays upstream SSE lines as chunks. activity (optional,
// from the idle watchdog) is refreshed while sends block on a full channel so
// consumer backpressure is not misread as upstream silence. body is the
// upstream's response body: the tail closes it once the stream's last word
// arrived and the upstream holds it past the window.
func readSSEStream(ctx context.Context, body io.ReadCloser, ch chan<- domain.SSEChunk, expectedChoices int, activity *atomic.Int64) {
	buf := pool.GetScannerBuffer()
	defer pool.PutScannerBuffer(buf)

	scanner := bufio.NewScanner(body)
	scanner.Buffer(*buf, 4*1024*1024)

	// Some OpenAI-compatible upstreams (e.g. MiniMax) close the SSE stream
	// after the final finish_reason chunk without the `data: [DONE]` sentinel.
	// A clean EOF is only reclassified as normal completion when EVERY choice
	// the request expected (n, default 1) reported an explicit finish_reason,
	// and no cancellation, read error, or upstream error frame was seen;
	// anything else stays a mid-stream interruption for the caller's graceful
	// degradation. An upstream error frame poisons the stream even when a
	// later [DONE] arrives — a sentinel must not launder a stream the upstream
	// itself reported as failed into success. A malformed chunk does not: it
	// is skipped and the stream ends as the upstream ended it — one unparseable
	// frame used to turn a stream that went on to [DONE] into an interruption,
	// and a complete answer into an error for the client.
	//
	// Once every expected choice reported finish_reason the stream has said
	// its last word; what may still follow is a usage chunk and the sentinel.
	// The tail window (StreamTail) bounds that wait for an upstream that sends
	// neither and holds the connection open. Usage-tail chunks are still
	// forwarded: the synthesized terminal is emitted only once the stream
	// ended — by the upstream, or by the tail.
	choiceSeen := make(map[int]bool)
	choiceFinished := make(map[int]bool)
	sawUpstreamError := false
	// sent: something has reached the consumer already. Until then the stream
	// is still waiting to show what it is, and an error frame is the stream's
	// failure — handed on as SSEChunk.Err for the fallback engine to act on,
	// not as a chunk with nothing in it.
	sent := false
	// allFinished: every choice the request expected reported an explicit
	// finish_reason. An upstream that only served choice 0 of an n=2 request
	// did NOT complete the stream.
	allFinished := func() bool {
		if len(choiceFinished) != len(choiceSeen) {
			return false
		}
		for i := 0; i < expectedChoices; i++ {
			if !choiceFinished[i] {
				return false
			}
		}
		return true
	}
	tail := NewStreamTail(body)
	defer tail.Stop()

	for scanner.Scan() {
		line := scanner.Text()

		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}

		// SSE makes the space after the field colon optional ("data:{…}" is
		// the same line as "data: {…}"); demanding it read such upstreams as
		// an empty stream.
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))

			if data == "[DONE]" {
				if sawUpstreamError {
					// A sentinel must not launder a stream that already showed
					// an upstream error frame into a clean completion — stay
					// interrupted.
					slog.Warn("terminal [DONE] ignored after an upstream error frame in stream")
					return
				}
				sendSSEChunkActivity(ctx, ch, domain.SSEChunk{Done: true}, activity)
				return
			}

			var chunk domain.OpenAIChunk
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				// Log the failure and the payload SIZE only — the raw payload
				// is untrusted content and must never reach logs.
				slog.Debug("skipped malformed SSE chunk", "error", err, "payload_bytes", len(data))
				continue
			}
			// Some upstreams attach the error alongside choices; such a frame
			// carries content and is passed on, and still poisons the stream.
			// An error with nothing beside it is the stream failing: nothing
			// follows it that a client should read.
			var probe upstreamStreamError
			if json.Unmarshal([]byte(data), &probe) == nil && probe.Error != nil {
				slog.Warn("upstream error frame in stream",
					"type", classifyUpstreamErrorType(probe.Error.Type), "payload_bytes", len(data))
				sawUpstreamError = true
				if len(chunk.Choices) == 0 {
					if !sent {
						sendSSEChunkActivity(ctx, ch, domain.SSEChunk{Err: streamFrameError([]byte(data))}, activity)
					}
					return
				}
			}
			for _, c := range chunk.Choices {
				choiceSeen[c.Index] = true
				if c.FinishReason != nil && *c.FinishReason != "" {
					choiceFinished[c.Index] = true
				}
			}

			if !sendSSEChunkActivity(ctx, ch, domain.SSEChunk{Chunk: &chunk}, activity) {
				return
			}
			sent = true
			if allFinished() {
				tail.Arm()
			}
		}
	}

	// A read error is the stream's, unless the tail closed the body itself.
	if err := scanner.Err(); err != nil && !tail.Lapsed() {
		slog.Warn("SSE stream read error", "error", err)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if sawUpstreamError || expectedChoices < 1 || !allFinished() {
		return
	}
	slog.Info("upstream stream ended without [DONE] after all choices reported finish_reason; synthesizing terminal")
	sendSSEChunkActivity(ctx, ch, domain.SSEChunk{Done: true}, activity)
}

func (p *OpenAICompatibleProvider) GenerateImage(ctx context.Context, req *domain.ImageRequest, apiKey string) (*domain.ImageResponse, error) {
	u := p.baseURL + "/images/generations"
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}
	var result domain.ImageResponse
	if err := decodeBoundedJSON(resp, &result, maxResponseRead, "provider response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &result, nil
}

// EditImage forwards /v1/images/edits (图片方案 P2): the inbound multipart is
// rebuilt part-for-part — image and mask as file parts, everything else as form
// fields — because the domain model carries bytes, not a re-parseable request.
// Part Content-Type is the multipart writer's default (octet-stream); upstreams
// sniff image content, as they do for hand-rolled SDK clients.
func (p *OpenAICompatibleProvider) EditImage(ctx context.Context, req *domain.ImageEditRequest, apiKey string) (*domain.ImageResponse, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	imageName := req.ImageFilename
	if imageName == "" {
		imageName = "image.png"
	}
	if err := writeMultipartFile(w, "image", imageName, req.Image); err != nil {
		return nil, fmt.Errorf("build image part: %w", err)
	}
	if len(req.Mask) > 0 {
		maskName := req.MaskFilename
		if maskName == "" {
			maskName = "mask.png"
		}
		if err := writeMultipartFile(w, "mask", maskName, req.Mask); err != nil {
			return nil, fmt.Errorf("build mask part: %w", err)
		}
	}
	for k, v := range map[string]string{
		"prompt":          req.Prompt,
		"model":           req.Model,
		"n":               strconv.Itoa(req.N),
		"size":            req.Size,
		"quality":         req.Quality,
		"response_format": req.ResponseFormat,
		"user":            req.User,
	} {
		if v == "" || (k == "n" && req.N <= 0) {
			continue // absent on our side = absent on the wire
		}
		if err := w.WriteField(k, v); err != nil {
			return nil, fmt.Errorf("build field %s: %w", k, err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("close multipart: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/images/edits", &buf)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", w.FormDataContentType())
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}
	var result domain.ImageResponse
	if err := decodeBoundedJSON(resp, &result, maxResponseRead, "provider response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &result, nil
}

// writeMultipartFile appends one file part to a multipart writer.
func writeMultipartFile(w *multipart.Writer, field, filename string, data []byte) error {
	fw, err := w.CreateFormFile(field, filename)
	if err != nil {
		return err
	}
	_, err = fw.Write(data)
	return err
}

// Compile-time assertions: the OpenAI-compatible adapter serves every image
// modality surface (generation and editing).
var (
	_ ImageProvider       = (*OpenAICompatibleProvider)(nil)
	_ ImageEditorProvider = (*OpenAICompatibleProvider)(nil)
)

func (p *OpenAICompatibleProvider) SubmitVideoTask(ctx context.Context, req *domain.VideoRequest, apiKey string) (*domain.VideoTask, error) {
	u := p.baseURL + "/videos"

	// Build OpenAI-format request body (field names: size, seconds — not aspect_ratio, duration)
	upstreamBody := map[string]any{
		"prompt": req.Prompt,
		"model":  req.Model,
	}
	if req.AspectRatio != "" {
		upstreamBody["size"] = aspectRatioToSize(req.AspectRatio)
	}
	if req.Duration > 0 {
		upstreamBody["seconds"] = strconv.Itoa(req.Duration)
	}
	body, _ := json.Marshal(upstreamBody)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}
	// The OpenAI Videos format names the task "id"; an upstream that follows MiniMax names it
	// "task_id" (the tag on domain.VideoTask.TaskID). Both are read: with only the tag, an
	// OpenAI-style upstream left TaskID empty, every status query went out for task "" and the
	// task never completed or was billed.
	var result struct {
		domain.VideoTask
		ID string `json:"id"`
	}
	if err := decodeBoundedJSON(resp, &result, maxResponseRead, "provider response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	task := result.VideoTask
	if task.TaskID == "" {
		task.TaskID = result.ID
	}
	task.Status = mapOpenAIStatus(task.Status)
	return &task, nil
}

func (p *OpenAICompatibleProvider) GetVideoTaskStatus(ctx context.Context, taskID string, apiKey string) (*domain.VideoTask, error) {
	u := p.baseURL + "/videos/" + url.PathEscape(taskID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}
	var result domain.VideoTask
	if err := decodeBoundedJSON(resp, &result, maxResponseRead, "provider response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	result.Status = mapOpenAIStatus(result.Status)
	return &result, nil
}

// mapOpenAIStatus converts OpenAI status strings to internal status values.
func mapOpenAIStatus(status string) string {
	switch status {
	case "queued":
		return "pending"
	case "in_progress":
		return "processing"
	default:
		return status // "completed", "failed" are the same
	}
}

// aspectRatioToSize converts aspect ratio (e.g. "16:9") to size string (e.g. "1280x720").
func aspectRatioToSize(ratio string) string {
	switch ratio {
	case "16:9":
		return "1280x720"
	case "9:16":
		return "720x1280"
	case "1:1":
		return "1024x1024"
	default:
		return ""
	}
}

func (p *OpenAICompatibleProvider) CreateSpeech(ctx context.Context, req *domain.SpeechRequest, apiKey string) (io.ReadCloser, string, error) {
	u := p.baseURL + "/audio/speech"
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, "", fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.streamClient.Do(httpReq)
	if err != nil {
		return nil, "", fmt.Errorf("send request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// U-34: parse BEFORE closing (parseProviderError reads the body).
		perr := parseProviderError(resp)
		resp.Body.Close()
		return nil, "", perr
	}
	return resp.Body, resp.Header.Get("Content-Type"), nil
}

func (p *OpenAICompatibleProvider) Transcribe(ctx context.Context, req *domain.TranscriptionRequest, apiKey string) (*domain.TranscriptionResponse, error) {
	return p.transcribeOrTranslate(ctx, req, apiKey, "/audio/transcriptions")
}

func (p *OpenAICompatibleProvider) Translate(ctx context.Context, req *domain.TranscriptionRequest, apiKey string) (*domain.TranscriptionResponse, error) {
	return p.transcribeOrTranslate(ctx, req, apiKey, "/audio/translations")
}

func (p *OpenAICompatibleProvider) transcribeOrTranslate(ctx context.Context, req *domain.TranscriptionRequest, apiKey string, path string) (*domain.TranscriptionResponse, error) {
	u := p.baseURL + path
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	part, err := writer.CreateFormFile("file", req.FileName)
	if err != nil {
		return nil, fmt.Errorf("create form file: %w", err)
	}
	if _, err := part.Write(req.FileData); err != nil {
		return nil, fmt.Errorf("write file data: %w", err)
	}
	if err := writer.WriteField("model", req.Model); err != nil {
		return nil, fmt.Errorf("write model field: %w", err)
	}
	if req.Language != "" {
		writer.WriteField("language", req.Language)
	}
	if req.Prompt != "" {
		writer.WriteField("prompt", req.Prompt)
	}
	if req.ResponseFormat != "" {
		writer.WriteField("response_format", req.ResponseFormat)
	}
	if req.Temperature > 0 {
		writer.WriteField("temperature", strconv.FormatFloat(req.Temperature, 'f', -1, 64))
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close multipart writer: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, &buf)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", writer.FormDataContentType())
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}
	// Handle non-JSON response formats (text, srt, vtt)
	if req.ResponseFormat != "" && req.ResponseFormat != "json" && req.ResponseFormat != "verbose_json" {
		// Text formats: same bounded-total-length contract — read max+1 and
		// reject over-cap instead of silently truncating the transcript.
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseRead+1))
		if err != nil {
			return nil, fmt.Errorf("read response: %w", err)
		}
		if int64(len(data)) > maxResponseRead {
			return nil, fmt.Errorf("transcription response exceeds %d byte cap", maxResponseRead)
		}
		return &domain.TranscriptionResponse{Text: string(data)}, nil
	}
	var result domain.TranscriptionResponse
	if err := decodeBoundedJSON(resp, &result, maxResponseRead, "provider response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &result, nil
}

func (p *OpenAICompatibleProvider) CreateBatch(ctx context.Context, req *domain.BatchRequest, apiKey string) (*domain.BatchResponse, error) {
	u := p.baseURL + "/batches"
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}
	var result domain.BatchResponse
	if err := decodeBoundedJSON(resp, &result, maxResponseRead, "provider response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &result, nil
}

func (p *OpenAICompatibleProvider) GetBatch(ctx context.Context, batchID string, apiKey string) (*domain.BatchResponse, error) {
	u := p.baseURL + "/batches/" + url.PathEscape(batchID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}
	var result domain.BatchResponse
	if err := decodeBoundedJSON(resp, &result, maxResponseRead, "provider response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &result, nil
}

func (p *OpenAICompatibleProvider) ListBatches(ctx context.Context, params url.Values, apiKey string) (*domain.BatchListResponse, error) {
	u := p.baseURL + "/batches"
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}
	var result domain.BatchListResponse
	if err := decodeBoundedJSON(resp, &result, maxResponseRead, "provider response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &result, nil
}

// GetFileContent downloads a Files API file (e.g. a batch output/error file)
// so callers can extract per-request usage. The caller must Close the stream.
func (p *OpenAICompatibleProvider) GetFileContent(ctx context.Context, fileID, apiKey string) (io.ReadCloser, error) {
	u := p.baseURL + "/files/" + fileID + "/content"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		// U-34: parse BEFORE closing (parseProviderError reads the body).
		perr := parseProviderError(resp)
		resp.Body.Close()
		return nil, perr
	}
	return resp.Body, nil
}

func (p *OpenAICompatibleProvider) CancelBatch(ctx context.Context, batchID string, apiKey string) (*domain.BatchResponse, error) {
	u := p.baseURL + "/batches/" + url.PathEscape(batchID) + "/cancel"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}
	var result domain.BatchResponse
	if err := decodeBoundedJSON(resp, &result, maxResponseRead, "provider response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &result, nil
}

func init() {
	RegisterAdapter("openai_compatible", func(p *model.Provider, timeout time.Duration) (Provider, error) {
		return NewOpenAICompatible(p.Name, p.BaseURL, timeout), nil
	}, &AdapterMeta{
		DisplayName:    "OpenAI Compatible",
		Description:    "OpenAI API compatible provider (DeepSeek, Qwen, Moonshot, etc.)",
		AdapterVersion: "1",
		NeedsBaseURL:   true,
		NeedsAPIKey:    true,
		Capabilities:   []string{"chat", "stream", "embeddings", "images", "video", "audio_speech", "audio_transcription", "audio_translation", "batch", "responses"},
		ExtraFields: []AdapterField{
			{Name: "http_timeout_seconds", Type: "number", Label: "HTTP 超时（秒，非流式，5–600）", Placeholder: "300", DefaultValue: "300"},
			{Name: "record", Label: "录制响应（Mock 回放）", Type: "switch", DefaultValue: "false"},
		},
	})

	RegisterAdapter("ollama", func(p *model.Provider, timeout time.Duration) (Provider, error) {
		return NewOpenAICompatible(p.Name, p.BaseURL, timeout), nil
	}, &AdapterMeta{
		DisplayName:    "Ollama",
		Description:    "Local LLM inference server",
		AdapterVersion: "1",
		NeedsBaseURL:   true,
		NeedsAPIKey:    false,
		Capabilities:   []string{"chat", "stream", "responses"}, // ollama dispatches to NewOpenAICompatible → ResponsesProvider
		ExtraFields: []AdapterField{
			{Name: "http_timeout_seconds", Type: "number", Label: "HTTP 超时（秒，非流式，5–600）", Placeholder: "300", DefaultValue: "300"},
			{Name: "record", Label: "录制响应（Mock 回放）", Type: "switch", DefaultValue: "false"},
		},
	})
}
