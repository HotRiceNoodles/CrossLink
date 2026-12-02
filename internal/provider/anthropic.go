package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/pool"
	"github.com/crosslink/internal/translator"
)

// maxAnthropicResponseSize caps the bytes read when decoding a non-streaming
// Anthropic response, preventing a malicious/buggy upstream from exhausting
// memory with an arbitrarily large JSON body (mirrors the OpenAI path's
// maxResponseRead). 50MB matches the rest of the provider layer.
const maxAnthropicResponseSize = 50 << 20

// supportedAnthropicAPIVersions is the single registry of API versions this
// adapter has verified behavior for (M0). Unknown versions are rejected at
// config validation (pre-persist) and again at construction — never inferred
// from a date comparison.
var supportedAnthropicAPIVersions = map[string]bool{
	"2023-06-01": true,
	"2026-10-21": true,
}

// anthropicAPIVersionsWithSamplingRules lists versions whose upstream rejects
// temperature/top_p/top_k outright (the 2026-10-21 breaking change). Explicit
// set, not a >= comparison, so future versions opt in only after verification.
var anthropicAPIVersionsWithSamplingRules = map[string]bool{
	"2026-10-21": true,
}

// anthropicVersionCapabilities formalizes per-version behavior (M2): the
// sampling defaults eligible for silent strip are REGISTERED here rather than
// scattered as literals in the checkpoint — a new version opts in by adding an
// entry alongside supportedAnthropicAPIVersions.
type anthropicVersionCapabilities struct {
	// SamplingDefaults maps a sampling parameter to its officially documented
	// default value. A present parameter equal to its registered default
	// strips losslessly (the upstream only accepts defaults anyway); a
	// parameter with NO registered default is always the non-default tier.
	SamplingDefaults map[string]float64
	// EffortSupport: the version accepts output_config.effort (Phase-1
	// admission, 2026-11-25 checklist §6.1). Absent = false: a route on such a
	// version never passes candidate eligibility, and the serialization
	// checkpoint strips the field defensively (audited) if it arrives anyway.
	EffortSupport bool
}

var anthropicVersionCaps = map[string]anthropicVersionCapabilities{
	"2026-10-21": {SamplingDefaults: map[string]float64{"temperature": 1.0}, EffortSupport: true},
}

// AnthropicVersionSupportsEffort reports whether an api_version accepts
// output_config.effort. Used by the candidate eligibility filter (service
// layer) — the same table gates serialization, so a version opted in here is
// forwarded, anything else is not.
func AnthropicVersionSupportsEffort(apiVersion string) bool {
	return anthropicVersionCaps[apiVersion].EffortSupport
}

// AnthropicEffortVersions lists the api_versions with EffortSupport — the
// read-only admin view (Phase-2 frontend capability card).
func AnthropicEffortVersions() []string {
	var out []string
	for v, caps := range anthropicVersionCaps {
		if caps.EffortSupport {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

type AnthropicProvider struct {
	name                string
	baseURL             string
	apiKey              string
	apiVersion          string
	samplingRules       bool // apiVersion is in anthropicAPIVersionsWithSamplingRules
	samplingPassThrough bool // sampling_policy=pass: compatible endpoint, official semantics do NOT apply
	samplingCompatStrip bool // extra_config.sampling_compat_strip
	httpClient          *http.Client
	streamClient        *http.Client
}

type anthropicExtraConfig struct {
	APIVersion string `json:"api_version"`
	// SamplingPolicy decouples OFFICIAL SEMANTICS from the wire version
	// (DeepSeek-anthropic incident 2026-11-23): "official" (default) applies
	// the version's official sampling policy — correct for the real
	// Anthropic API; "pass" disables it for Anthropic-COMPATIBLE endpoints
	// (DeepSeek /anthropic, cloud shells) that never adopted the removal.
	SamplingPolicy      string `json:"sampling_policy"`
	SamplingCompatStrip bool   `json:"sampling_compat_strip"`
}

// ValidateAnthropicAPIVersion checks the api_version field of an extra_config
// JSON against the supported list. It applies to any provider config carrying
// api_version (the anthropic adapter and the cloud shells that reuse it via
// api_protocol=anthropic) and is meant to run BEFORE persisting provider rows
// (admin CRUD, onboarding, import/seed), so an invalid value fails the write
// instead of surfacing at request time or being skipped at startup.
func ValidateAnthropicAPIVersion(extraConfig []byte) error {
	if len(extraConfig) == 0 {
		return nil
	}
	var cfg anthropicExtraConfig
	if err := json.Unmarshal(extraConfig, &cfg); err != nil || cfg.APIVersion == "" {
		return nil
	}
	if !supportedAnthropicAPIVersions[cfg.APIVersion] {
		return fmt.Errorf("unsupported anthropic api_version %q (supported: 2023-06-01, 2026-10-21)", cfg.APIVersion)
	}
	return nil
}

func NewAnthropicProvider(name, baseURL, apiKey string, extraConfig []byte, timeout time.Duration) (*AnthropicProvider, error) {
	p := &AnthropicProvider{
		name:         name,
		baseURL:      strings.TrimRight(baseURL, "/"),
		apiKey:       apiKey,
		apiVersion:   "2023-06-01",
		httpClient:   newDefaultClient(timeout),
		streamClient: newStreamClient(),
	}

	if len(extraConfig) > 0 {
		var cfg anthropicExtraConfig
		if err := json.Unmarshal(extraConfig, &cfg); err == nil {
			if cfg.APIVersion != "" {
				if !supportedAnthropicAPIVersions[cfg.APIVersion] {
					return nil, fmt.Errorf("unsupported anthropic api_version %q (supported: 2023-06-01, 2026-10-21)", cfg.APIVersion)
				}
				p.apiVersion = cfg.APIVersion
			}
			if cfg.SamplingPolicy == "" || cfg.SamplingPolicy == "official" {
				p.samplingPassThrough = false
			} else if cfg.SamplingPolicy == "pass" {
				p.samplingPassThrough = true
			} else {
				return nil, fmt.Errorf("unsupported sampling_policy %q (supported: official, pass)", cfg.SamplingPolicy)
			}
			p.samplingCompatStrip = cfg.SamplingCompatStrip
		}
	}
	p.samplingRules = anthropicAPIVersionsWithSamplingRules[p.apiVersion]

	return p, nil
}

func (p *AnthropicProvider) Name() string { return p.name }

// ListUpstreamModels enumerates models from Anthropic's GET /v1/models endpoint.
// 该适配器此前未实现 ModelsLister，接入向导的 probe 对 Anthropic 一律降级为
// 1-token 聊天探测（models_supported=false，无法列出模型目录）——2026-11-10 补齐，
// probe 侧按接口断言自动生效（onboarding.go Probe → ModelsLister）。
// 与 Chat 同一 base_url 约定（不含 /v1，路径内拼接）；单页 limit=1000（API 上限，
// 实际可见模型数远低于此，未实现 has_more 游标翻页）。
func (p *AnthropicProvider) ListUpstreamModels(ctx context.Context, apiKey string) ([]UpstreamModel, error) {
	key := apiKey
	if key == "" {
		key = p.apiKey
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/v1/models?limit=1000", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	p.setHeaders(httpReq, key)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}

	// Anthropic 信封：{"data":[{"id":"claude-...","display_name":"...","type":"model",...}]}
	// type 原样映射 OwnedBy（上游真实字段，不编造归属）。
	var envelope struct {
		Data []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"data"`
	}
	if err := decodeBoundedJSON(resp, &envelope, maxAnthropicResponseSize, "anthropic models response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	out := make([]UpstreamModel, 0, len(envelope.Data))
	for _, m := range envelope.Data {
		if m.ID == "" {
			continue
		}
		out = append(out, UpstreamModel{ID: m.ID, OwnedBy: m.Type})
	}
	return out, nil
}

func (p *AnthropicProvider) Chat(ctx context.Context, req *domain.OpenAIRequest, apiKey string) (*domain.OpenAIResponse, error) {
	anthropicReq, err := translator.OpenAIToAnthropicRequest(req)
	if err != nil {
		return nil, fmt.Errorf("translate request: %w", err)
	}
	if err := p.applyVersionSamplingRules(ctx, anthropicReq, req.InboundSamplingMeta); err != nil {
		return nil, err
	}
	anthropicReq.Stream = false

	key := apiKey
	if key == "" {
		key = p.apiKey
	}

	body, _ := json.Marshal(anthropicReq)
	body = p.mergeOutputConfig(ctx, req.Extensions, body)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	p.setHeaders(httpReq, key)
	p.setBetaHeader(httpReq, req.Extensions)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}

	var anthropicResp domain.AnthropicResponse
	if err := decodeBoundedJSON(resp, &anthropicResp, maxAnthropicResponseSize, "anthropic response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return translator.AnthropicToOpenAIResponse(&anthropicResp)
}

func (p *AnthropicProvider) StreamChat(ctx context.Context, req *domain.OpenAIRequest, apiKey string) (<-chan domain.SSEChunk, error) {
	anthropicReq, err := translator.OpenAIToAnthropicRequest(req)
	if err != nil {
		return nil, fmt.Errorf("translate request: %w", err)
	}
	if err := p.applyVersionSamplingRules(ctx, anthropicReq, req.InboundSamplingMeta); err != nil {
		return nil, err
	}
	anthropicReq.Stream = true

	key := apiKey
	if key == "" {
		key = p.apiKey
	}

	body, _ := json.Marshal(anthropicReq)
	body = p.mergeOutputConfig(ctx, req.Extensions, body)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	p.setHeaders(httpReq, key)
	p.setBetaHeader(httpReq, req.Extensions)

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
	// Idle watchdog: a connected-but-silent upstream must not pin this
	// goroutine and its connection forever. stopWatch fires on normal end.
	var streamBody io.Reader = resp.Body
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
		p.readAnthropicSSE(ctx, streamBody, ch, act)
	}()
	// Close the body when the context cancels to unblock a scanner blocked in
	// Read; exits on done so normal completion does not leak the goroutine.
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
		}
		resp.Body.Close()
	}()

	return ch, nil
}

func (p *AnthropicProvider) setHeaders(req *http.Request, apiKey string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", p.apiVersion)
}

// setBetaHeader forwards the admission-whitelisted anthropic-beta header
// (Phase-2 checklist §4: the envelope carries it only when EVERY token is on
// the code-level whitelist — admission's reject-early contract). This was the
// missing outbound half: the envelope stored the header but the adapter never
// set it, so no whitelisted token could ever reach the upstream.
func (p *AnthropicProvider) setBetaHeader(req *http.Request, ext *domain.ProtocolExtensions) {
	if ext == nil || len(ext.Headers) == 0 {
		return
	}
	if v := ext.Headers["anthropic-beta"]; v != "" {
		req.Header.Set("anthropic-beta", v)
	}
}

// mergeOutputConfig merges the envelope-carried output_config (Phase-1 effort
// admission, 2026-11-25 checklist §6) into the outbound anthropic body — the
// final hop of the envelope carry for native anthropic upstreams. A version
// without EffortSupport strips the field and records a ParamStrip (audited):
// eligible routes never reach this branch with an unsupported version, so the
// strip is defense-in-depth (stale route row, direct provider call).
func (p *AnthropicProvider) mergeOutputConfig(ctx context.Context, ext *domain.ProtocolExtensions, body []byte) []byte {
	if ext == nil || len(ext.Params) == 0 {
		return body
	}
	raw, ok := ext.Params["anthropic.output_config"]
	if !ok || len(raw) == 0 {
		return body
	}
	// An openai-inbound request carries its response_format shape; rewrite it
	// into Anthropic's flat format (and drop what Anthropic cannot express).
	raw = admission.OutputConfigForAnthropic(ext.SourceProtocol, raw)
	if len(raw) == 0 {
		return body
	}
	if !anthropicVersionCaps[p.apiVersion].EffortSupport {
		upstream.RecordParamStrip(ctx, upstream.ParamStrip{
			Provider:   p.name,
			APIVersion: p.apiVersion,
			Param:      "output_config",
			Reason:     "version_without_effort_support",
		})
		return body
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return body
	}
	top["output_config"] = raw
	if out, err := json.Marshal(top); err == nil {
		return out
	}
	return body
}

// applyVersionSamplingRules enforces the 2026-10-21 sampling-parameter removal
// at the outbound serialization checkpoint (M0, three tiers):
//   - temperature=1.0 (the officially documented default): stripped silently,
//     audited — official semantics say new models only accept defaults, so
//     stripping a default value is lossless;
//   - non-default values: rejected with a client-facing 400-class error unless
//     the provider sets extra_config.sampling_compat_strip (then stripped and
//     audited);
//   - top_p/top_k: no published defaults are registered in the capability
//     table, so they are always the non-default tier.
//
// top_k reaches this checkpoint via req.InboundSamplingMeta — the internal
// OpenAI representation cannot express it and AnthropicToOpenAI would
// otherwise drop it before the check. Old versions are a strict no-op:
// existing translation behavior is unchanged, including the pre-existing
// top_k drop for 2023-06-01 upstreams.
//
// Every strip is recorded to the context's audit sink (upstream.ParamStrip →
// usage-log attempts timeline); rejections surface via the typed error.
func (p *AnthropicProvider) applyVersionSamplingRules(ctx context.Context, ar *domain.AnthropicRequest, meta *domain.InboundSamplingMeta) error {
	// sampling_policy=pass: this upstream is an Anthropic-COMPATIBLE endpoint
	// (not the official API) that never adopted the version's official
	// sampling policy — the gateway must not be stricter than the upstream.
	if !p.samplingRules || p.samplingPassThrough {
		return nil
	}
	var stripped []string
	record := func(param, reason string) {
		stripped = append(stripped, param+":"+reason)
		upstream.RecordParamStrip(ctx, upstream.ParamStrip{
			Provider: p.name, APIVersion: p.apiVersion, Param: param, Reason: reason,
		})
	}
	reject := func(param string) error {
		return &ProviderError{
			StatusCode: http.StatusBadRequest,
			ErrorType:  ErrorBadRequest,
			Param:      param,
			Message: fmt.Sprintf("sampling parameter %q is not supported by Anthropic API version %s on provider %q; remove it, enable sampling_compat_strip, or set sampling_policy=pass if this upstream is an Anthropic-compatible endpoint rather than the official API",
				param, p.apiVersion, p.name),
		}
	}
	caps := anthropicVersionCaps[p.apiVersion]
	if ar.Temperature != nil {
		if def, hasDefault := caps.SamplingDefaults["temperature"]; hasDefault && *ar.Temperature == def {
			record("temperature", "default")
			ar.Temperature = nil
		} else if p.samplingCompatStrip {
			record("temperature", "compat_strip")
			ar.Temperature = nil
		} else {
			return reject("temperature")
		}
	}
	if ar.TopP != nil {
		if p.samplingCompatStrip {
			record("top_p", "compat_strip")
			ar.TopP = nil
		} else {
			return reject("top_p")
		}
	}
	if ar.TopK != nil || (meta != nil && meta.TopK != nil) {
		if p.samplingCompatStrip {
			record("top_k", "compat_strip")
			ar.TopK = nil
		} else {
			return reject("top_k")
		}
	}
	if len(stripped) > 0 {
		// Structured log line mirrors the audit sink for operators tailing
		// logs; the usage-log attempts row is the durable audit record.
		slog.Warn("anthropic sampling parameters stripped for api_version",
			"provider", p.name, "api_version", p.apiVersion, "params", strings.Join(stripped, ","))
	}
	return nil
}

// activity refreshes while sends block on a full channel (consumer
// backpressure) so the idle watchdog only cuts genuinely silent upstreams.
func (p *AnthropicProvider) readAnthropicSSE(ctx context.Context, body io.Reader, ch chan<- domain.SSEChunk, activity *atomic.Int64) {
	buf := pool.GetScannerBuffer()
	defer pool.PutScannerBuffer(buf)

	t := translator.NewReverseStreamTranslator()
	scanner := bufio.NewScanner(body)
	scanner.Buffer(*buf, 4*1024*1024)

	var eventType string
	// An upstream `event: error` frame poisons the stream: the terminal
	// message_stop must not launder it into a clean completion — the same rule
	// readSSEStream applies to a post-error [DONE] sentinel.
	sawUpstreamError := false

	for scanner.Scan() {
		line := scanner.Text()

		if line == "" {
			continue
		}

		// SSE makes the space after the field colon optional ("data:{…}" is
		// the same line as "data: {…}").
		if strings.HasPrefix(line, "event:") {
			eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}

		if strings.HasPrefix(line, "data:") {
			data := []byte(strings.TrimSpace(strings.TrimPrefix(line, "data:")))

			if eventType == "error" {
				// Log only the mapped type and payload size — the frame is
				// untrusted content and must not reach logs verbatim.
				typ := "unknown"
				var probe struct {
					Error *struct {
						Type string `json:"type"`
					} `json:"error"`
				}
				if json.Unmarshal(data, &probe) == nil && probe.Error != nil {
					typ = classifyUpstreamErrorType(probe.Error.Type)
				}
				slog.Warn("anthropic upstream error frame in stream", "type", typ, "payload_bytes", len(data))
				sawUpstreamError = true
				eventType = ""
				continue
			}
			if eventType == "message_stop" && sawUpstreamError {
				eventType = ""
				continue
			}

			chunks := t.TranslateEvent(eventType, data)
			for _, chunk := range chunks {
				if !sendSSEChunkActivity(ctx, ch, chunk, activity) {
					return
				}
			}
			eventType = ""
		}
	}

	if err := scanner.Err(); err != nil {
		slog.Warn("SSE stream read error", "error", err)
	}
}

func init() {
	RegisterAdapter("anthropic", func(p *model.Provider, timeout time.Duration) (Provider, error) {
		return NewAnthropicProvider(p.Name, p.BaseURL, p.APIKey, p.ExtraConfig, timeout)
	}, &AdapterMeta{
		DisplayName:    "Anthropic",
		Description:    "Anthropic Claude API (native)",
		AdapterVersion: "1",
		NeedsBaseURL:   true,
		NeedsAPIKey:    true,
		Capabilities:   []string{"chat", "stream"},
		ExtraFields: []AdapterField{
			{
				Name: "api_version", Type: "select", Label: "API Version", DefaultValue: "2023-06-01",
				Options: []FieldOption{
					{Label: "2023-06-01（兼容端点请用此版）", Value: "2023-06-01"},
					{Label: "2026-10-21（仅官方 API；sampling 已移除）", Value: "2026-10-21"},
				},
			},
			{
				Name: "sampling_policy", Type: "select", Label: "Sampling 策略", DefaultValue: "official",
				ShowWhen: "api_version=2026-10-21",
				Options: []FieldOption{
					{Label: "official（官方 API：默认值剥离/非默认拒绝）", Value: "official"},
					{Label: "pass（兼容端点：透传，不执行官方政策）", Value: "pass"},
				},
			},
			{Name: "http_timeout_seconds", Type: "number", Label: "HTTP 超时（秒，非流式，5–600）", Placeholder: "300", DefaultValue: "300"},
			{Name: "record", Label: "录制响应（Mock 回放）", Type: "switch", DefaultValue: "false"},
		},
	})
}
