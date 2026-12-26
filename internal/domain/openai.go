package domain

import (
	"encoding/json"
	"fmt"
	"strings"
)

type OpenAIRequest struct {
	Model               string          `json:"model"`
	Messages            []OpenAIMessage `json:"messages"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	N                   *int            `json:"n,omitempty"`
	Stream              bool            `json:"stream,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	Stop                any             `json:"stop,omitempty"`
	User                string          `json:"user,omitempty"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitempty"`
	Tools               []OpenAITool    `json:"tools,omitempty"`
	ToolChoice          any             `json:"tool_choice,omitempty"`
	ReasoningEffort     string          `json:"reasoning_effort,omitempty"`
	Thinking            json.RawMessage `json:"thinking,omitempty"`
	// InboundSamplingMeta carries inbound Anthropic sampling state that the
	// internal representation cannot express (top_k) to the outbound adapter,
	// which enforces target-version rules at its serialization checkpoint
	// (M0). json:"-" keeps it out of every wire encoding — never sent
	// upstream, to clients, or accepted from client JSON.
	InboundSamplingMeta *InboundSamplingMeta `json:"-"`
	// InboundCacheMeta is the prompt-cache carry (system/tools half): original
	// Anthropic bytes that carry cache_control markers no structured rebuild
	// can preserve. Filled by AnthropicToOpenAI, consumed by
	// OpenAIToAnthropicRequest for same-protocol upstreams.
	InboundCacheMeta *InboundCacheMeta `json:"-"`

	// Generation params below are OPENAI-WIRE NATIVE: the openai_compatible
	// adapter marshals the struct straight to the upstream body, so these
	// fields pass through openai→openai verbatim. The anthropic reverse
	// translation simply does not map them (no protocol equivalent — dropped
	// cross-protocol, like n). Deliberately NOT included: service_tier
	// (priority processing = billing-coupled, stays observe-dropped at
	// admission until its pricing gate exists).
	ResponseFormat    json.RawMessage `json:"response_format,omitempty"` // structured outputs (json_object/json_schema), verbatim
	FrequencyPenalty  *float64        `json:"frequency_penalty,omitempty"`
	PresencePenalty   *float64        `json:"presence_penalty,omitempty"`
	Seed              *int            `json:"seed,omitempty"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls,omitempty"`
	Logprobs          *bool           `json:"logprobs,omitempty"`
	TopLogprobs       *int            `json:"top_logprobs,omitempty"`
	LogitBias         json.RawMessage `json:"logit_bias,omitempty"` // token-id → bias map, verbatim
	Store             *bool           `json:"store,omitempty"`
	// Extensions is the M3 admission envelope: protocol-level parameters and
	// headers the gateway has ADMITTED (identified + validated) at the inbound
	// handler, carried to the outbound adapter checkpoint. Handlers are the
	// only writers; json:"-" blocks client injection. See
	// docs/design/protocol-envelope-and-admission.md §1.
	Extensions *ProtocolExtensions `json:"-"`
}

type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// InboundSamplingMeta is the minimal M0 sampling carry: explicit presence and
// value of parameters the OpenAI-shaped internal request drops during
// AnthropicToOpenAI translation (top_k has no field there). Temperature/TopP
// already round-trip as first-class pointer fields and need no carry.
type InboundSamplingMeta struct {
	TopK *int `json:"-"`
}

// InboundCacheMeta is the request-level prompt-cache carry (the system/tools
// half; per-message markers ride on OpenAIMessage.CacheMarker). AnthropicToOpenAI
// captures the ORIGINAL system block-array and tools bytes — cache_control
// markers live inside them and no structured rebuild can preserve them — and
// OpenAIToAnthropicRequest re-emits them verbatim for same-protocol upstreams.
type InboundCacheMeta struct {
	// SystemRaw: the original system field when it was a block array (a plain
	// string system cannot carry markers and needs no carry).
	SystemRaw json.RawMessage
	// ToolsRaw: the original tools array bytes (per-tool cache_control).
	ToolsRaw json.RawMessage
}

// ProtocolExtensions is the M3 internal envelope (design §1): admitted
// protocol params and headers, written exclusively by the inbound handler
// after identification and validation, consumed at the outbound adapter
// checkpoint. Values are verbatim RawMessage.
type ProtocolExtensions struct {
	// SourceProtocol is the inbound protocol ("openai" | "anthropic"); it
	// decides which recovery rules apply at the outbound checkpoint.
	SourceProtocol string
	// Params holds admitted namespaced parameters (key convention:
	// "<namespace>.<param>", e.g. "sampling.top_k" once M0's carry merges in).
	Params map[string]json.RawMessage
	// Headers holds admitted protocol headers.
	Headers map[string]string
	// RawParams holds top-level request fields CrossLink does not model, by
	// their wire name, verbatim (gateway adaptation plan 2026-12-09: inbound
	// is an open list). They are forwarded as-is to an upstream speaking the
	// SAME protocol as the inbound and stripped with an audit record when the
	// request crosses protocols. Kept apart from Params so they are never
	// mistaken for registered, opt-in gated dialect params.
	RawParams map[string]json.RawMessage
	// NestedParams lists the RawParams keys that are unmodeled subfields of a
	// registered object param, written "<wire name>.<subfield>" — e.g.
	// "output_config.task_budget" when output_config is only partly modeled.
	// The dotted key alone would be ambiguous (a client may send a literal
	// top-level key containing a dot), so the nesting is marked here: on a
	// same-protocol hop these go back inside their parent object. Every other
	// consumer — audit, census, fingerprints — treats them like any other raw
	// param under the dotted name.
	NestedParams map[string]bool
	// ThinkingDialect is where this request's upstream reads the thinking
	// on/off switch: a mapping's thinking_dialect (one of
	// admission.ThinkingDialects), stamped onto the candidate's clone by
	// service.ApplyRouteRequestOverrides; "" = the mapping declared none. It
	// decides where dialect.enable_thinking is rendered on an OpenAI wire.
	ThinkingDialect string
}

// Clone returns a deep copy for the GatewayService attempt boundary — two
// candidates must never observe shared mutable state (design §1.3).
// RawMessage values are treated as immutable; only the maps are copied.
func (e *ProtocolExtensions) Clone() *ProtocolExtensions {
	if e == nil {
		return nil
	}
	cp := &ProtocolExtensions{SourceProtocol: e.SourceProtocol, ThinkingDialect: e.ThinkingDialect}
	if e.Params != nil {
		cp.Params = make(map[string]json.RawMessage, len(e.Params))
		for k, v := range e.Params {
			cp.Params[k] = append(json.RawMessage(nil), v...)
		}
	}
	if e.RawParams != nil {
		cp.RawParams = make(map[string]json.RawMessage, len(e.RawParams))
		for k, v := range e.RawParams {
			cp.RawParams[k] = append(json.RawMessage(nil), v...)
		}
	}
	if e.Headers != nil {
		cp.Headers = make(map[string]string, len(e.Headers))
		for k, v := range e.Headers {
			cp.Headers[k] = v
		}
	}
	if e.NestedParams != nil {
		cp.NestedParams = make(map[string]bool, len(e.NestedParams))
		for k := range e.NestedParams {
			cp.NestedParams[k] = true
		}
	}
	return cp
}

type OpenAIMessage struct {
	Role             string `json:"role"`
	Content          any    `json:"content"`
	ReasoningContent string `json:"reasoning_content,omitempty"`
	// Reasoning is the same text under its other wire name: newer vLLM builds
	// renamed reasoning_content to reasoning. See absorbReasoning.
	Reasoning string `json:"reasoning,omitempty"`
	// Refusal is the model's refusal as a field of its own (Chat Completions
	// puts it beside a null content): kept apart from Content so the chat
	// route passes it on as it came, and the translated routes can carry it.
	Refusal    string           `json:"refusal,omitempty"`
	ToolCalls  []OpenAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	// CacheMarker carries the Anthropic prompt-cache marker of the inbound
	// content block(s) this message was translated FROM (json:"-" keeps it
	// off the OpenAI wire — the protocol has no such field). The reverse
	// translation re-attaches it onto the last rebuilt block. See
	// InboundCacheMeta for the system/tools level of the same carry.
	CacheMarker json.RawMessage `json:"-"`
	// ThinkingBlocks carries assistant thinking/redacted_thinking blocks
	// (values: thinking text + signature, redacted data) translated FROM an
	// anthropic inbound message (类二 M-A). The reverse translation prepends
	// them verbatim onto the rebuilt assistant content; openai-inbound never
	// sets them.
	ThinkingBlocks []ContentBlock `json:"-"`
	// UnknownBlocks carries unrecognized-typed content blocks (Raw bytes
	// intact): on an assistant message e.g. compaction blocks a client
	// replays from a previous response (Phase-2 compact 前置), so the
	// upstream's replace-compacted-history protocol survives the gateway
	// round trip; on a user or tool message e.g. a server tool result or a
	// search_result citation the OpenAI shape has no room for. The reverse
	// translation re-emits them verbatim for a same-protocol upstream.
	// json:"-" keeps them off the openai wire.
	UnknownBlocks []ContentBlock `json:"-"`
	// DocumentBlocks carries document blocks (PDF…) translated FROM an
	// anthropic-inbound message as their ORIGINAL bytes (title, context,
	// citations, cache_control intact). An OpenAI upstream receives them as
	// file / text parts built on the forward pass; the reverse translation
	// re-emits the originals verbatim for same-protocol upstreams. They used
	// to be dropped, so the model never saw the document.
	DocumentBlocks []json.RawMessage `json:"-"`
	// ToolResultIsError carries the Anthropic tool_result.is_error flag of a
	// tool message translated FROM an anthropic-inbound block (OpenAI tool
	// messages have no such flag); the reverse translation restores it.
	ToolResultIsError bool `json:"-"`
}

// ContentText extracts a text string from Content, which may be nil, a string,
// or an array of content parts like [{"type":"text","text":"hello"}].
func ContentText(v any) string {
	if v == nil {
		return ""
	}
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if m["type"] == "text" {
					if text, ok := m["text"].(string); ok && text != "" {
						parts = append(parts, text)
					}
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return fmt.Sprintf("%v", v)
	}
}

type OpenAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function OpenAIFunctionCall `json:"function"`
}

type OpenAIFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type OpenAITool struct {
	Type     string            `json:"type"`
	Function OpenAIFunctionDef `json:"function"`
}

type OpenAIFunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type OpenAIResponse struct {
	ID                string         `json:"id"`
	Object            string         `json:"object"`
	Created           int64          `json:"created"`
	Model             string         `json:"model"`
	Choices           []OpenAIChoice `json:"choices"`
	Usage             OpenAIUsage    `json:"usage"`
	SystemFingerprint string         `json:"system_fingerprint,omitempty"`
	ServiceTier       string         `json:"service_tier,omitempty"`
	// ThinkingBlocks: thinking/redacted_thinking blocks captured from an
	// anthropic upstream response (values incl. signature/data — 类二 M-B),
	// re-emitted verbatim to anthropic-inbound clients by OpenAIToAnthropic.
	// json:"-" keeps them off the OpenAI wire.
	ThinkingBlocks []ContentBlock `json:"-"`
	// AnthropicExtraBlocks: unrecognized-typed content blocks captured from an
	// anthropic upstream response with their Raw wire bytes intact (Phase-2
	// block fidelity — e.g. compaction blocks under beta): re-emitted verbatim
	// by OpenAIToAnthropic. json:"-" keeps them off the OpenAI wire.
	AnthropicExtraBlocks []ContentBlock `json:"-"`
	// AnthropicContent is the content array of the Messages response this one
	// was translated from, as it came: every block in its order — a text block
	// with its citations, a tool call with the input as it was written. A
	// Messages client gets exactly it back (OpenAIToAnthropic). Rebuilt from
	// the OpenAI-shaped fields, the answer lost the citations and ran the
	// text of several blocks together.
	AnthropicContent []ContentBlock `json:"-"`
	// AnthropicStopReason and AnthropicStopSequence are the Messages API's own
	// words for how the turn ended. A stop_reason names more endings than a
	// finish_reason does — stop_sequence and pause_turn both read as a plain
	// stop on the way in — and names the sequence that ended it.
	AnthropicStopReason   string  `json:"-"`
	AnthropicStopSequence *string `json:"-"`
}

type OpenAIChoice struct {
	Index        int           `json:"index"`
	Message      OpenAIMessage `json:"message"`
	FinishReason string        `json:"finish_reason"`
	// Logprobs rides verbatim when the client asked for it (request-side
	// Logprobs/TopLogprobs): passthrough keeps the pair functional
	// openai→openai; anthropic upstreams never populate it.
	Logprobs json.RawMessage `json:"logprobs,omitempty"`
}

type OpenAIUsage struct {
	PromptTokens            int                      `json:"prompt_tokens"`
	CompletionTokens        int                      `json:"completion_tokens"`
	TotalTokens             int                      `json:"total_tokens"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	// PromptCacheHitTokens is the DeepSeek DIALECT field (usage top level,
	// prompt_cache_hit_tokens) — same semantic as
	// prompt_tokens_details.cached_tokens, normalized at the read sites via
	// cacheReadTokensOf. Harmless zero elsewhere.
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens,omitempty"`
	// CacheCreationTokens carries Anthropic cache_creation_input_tokens through
	// the internal pipeline (billing); never serialized to clients (json:"-").
	CacheCreationTokens int `json:"-"`
	// AnthropicCacheCreation carries Anthropic usage.cache_creation TTL split
	// (ephemeral_5m / ephemeral_1h) for anthropic-facing fidelity; off OpenAI wire.
	AnthropicCacheCreation *AnthropicCacheCreation `json:"-"`
	// AnthropicIterations carries Anthropic usage.iterations (compaction
	// per-iteration usage entries) for anthropic-facing assembly; off OpenAI wire.
	AnthropicIterations []AnthropicUsageIteration `json:"-"`
	// AnthropicTopLevelUsage preserves the original top-level Anthropic usage
	// when usage.iterations is present, because billing folds all iterations
	// into PromptTokens/CompletionTokens while Anthropic clients expect the
	// un-folded top-level fields alongside iterations.
	AnthropicTopLevelUsage *AnthropicUsage `json:"-"`
}

type CompletionTokensDetails struct {
	ReasoningTokens          int `json:"reasoning_tokens"`
	AudioTokens              int `json:"audio_tokens,omitempty"`
	AcceptedPredictionTokens int `json:"accepted_prediction_tokens,omitempty"`
	RejectedPredictionTokens int `json:"rejected_prediction_tokens,omitempty"`
}

type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
	AudioTokens  int `json:"audio_tokens,omitempty"`
	// CreatedCacheTokens is vLLM's prompt_tokens_details.created_cache_tokens:
	// the tokens the engine's KV prefix cache wrote for this request. It is
	// recorded for observability and never priced — it is not the Anthropic
	// cache write CacheCreationTokens stands for — and it is not re-emitted
	// to clients (json:"-" plus the unmarshaler below), so the OpenAI-facing
	// usage stays what the standard fields make of it.
	CreatedCacheTokens int `json:"-"`
}

func (d *PromptTokensDetails) UnmarshalJSON(data []byte) error {
	type alias PromptTokensDetails
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*d = PromptTokensDetails(a)
	var vllm struct {
		CreatedCacheTokens int `json:"created_cache_tokens"`
	}
	_ = json.Unmarshal(data, &vllm) // an optional extension: absent, or not a number, is 0
	d.CreatedCacheTokens = vllm.CreatedCacheTokens
	return nil
}

// CacheReadTokensOf normalizes the upstream prompt-cache HIT tokens: the
// standard prompt_tokens_details.cached_tokens wins; absent/zero falls back
// to the DeepSeek dialect top-level prompt_cache_hit_tokens (断点 E).
func CacheReadTokensOf(details *PromptTokensDetails, dialectHit int) int {
	if details != nil && details.CachedTokens > 0 {
		return details.CachedTokens
	}
	return dialectHit
}

// CacheReadTokens returns the normalized prompt-cache read count of an
// internal OpenAI-shaped usage block.
func (u OpenAIUsage) CacheReadTokens() int {
	return CacheReadTokensOf(u.PromptTokensDetails, u.PromptCacheHitTokens)
}

// CacheReadTokens returns the normalized prompt-cache read count of an
// upstream OpenAI-shaped stream chunk usage block.
func (u OpenAIChunkUsage) CacheReadTokens() int {
	return CacheReadTokensOf(u.PromptTokensDetails, u.PromptCacheHitTokens)
}

// CreatedCacheTokens returns the engine KV prefix cache's write count
// (PromptTokensDetails.CreatedCacheTokens); 0 when the upstream reported none.
func (u OpenAIUsage) CreatedCacheTokens() int {
	return createdCacheTokensOf(u.PromptTokensDetails)
}

// CreatedCacheTokens returns the engine KV prefix cache's write count of an
// upstream OpenAI-shaped stream chunk usage block.
func (u OpenAIChunkUsage) CreatedCacheTokens() int {
	return createdCacheTokensOf(u.PromptTokensDetails)
}

func createdCacheTokensOf(details *PromptTokensDetails) int {
	if details == nil {
		return 0
	}
	return details.CreatedCacheTokens
}

// CacheCreation1hTokens returns the subset of cache-creation tokens written
// with Anthropic's 1-hour TTL (0 when no TTL split was reported).
func (u OpenAIUsage) CacheCreation1hTokens() int {
	if u.AnthropicCacheCreation == nil {
		return 0
	}
	return u.AnthropicCacheCreation.Ephemeral1hInputTokens
}

// CacheCreation1hTokens returns the subset of cache-creation tokens written
// with Anthropic's 1-hour TTL on a stream chunk usage block.
func (u OpenAIChunkUsage) CacheCreation1hTokens() int {
	if u.AnthropicCacheCreation == nil {
		return 0
	}
	return u.AnthropicCacheCreation.Ephemeral1hInputTokens
}

// ToUsage promotes a stream chunk usage block to the response-shaped usage so
// a stream settles on exactly the fields a non-stream response would carry
// (prompt cache, reasoning and the anthropic fidelity carries included).
func (u *OpenAIChunkUsage) ToUsage() OpenAIUsage {
	if u == nil {
		return OpenAIUsage{}
	}
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	return OpenAIUsage{
		PromptTokens:            u.PromptTokens,
		CompletionTokens:        u.CompletionTokens,
		TotalTokens:             total,
		CompletionTokensDetails: u.CompletionTokensDetails,
		PromptTokensDetails:     u.PromptTokensDetails,
		PromptCacheHitTokens:    u.PromptCacheHitTokens,
		CacheCreationTokens:     u.CacheCreationTokens,
		AnthropicCacheCreation:  u.AnthropicCacheCreation,
		AnthropicIterations:     u.AnthropicIterations,
		AnthropicTopLevelUsage:  u.AnthropicTopLevelUsage,
	}
}

// MergeChunkUsage folds a later stream frame's usage into the accumulated one.
// A frame only overrides a field it actually reports (non-zero / non-nil), so
// a trailing frame that carries only completion_tokens can never erase the
// prompt and cache counts captured by an earlier frame. Neither input is
// mutated; nil accumulates as identity.
func MergeChunkUsage(acc, inc *OpenAIChunkUsage) *OpenAIChunkUsage {
	if acc == nil {
		return inc
	}
	if inc == nil {
		return acc
	}
	out := *acc
	if inc.PromptTokens > 0 {
		out.PromptTokens = inc.PromptTokens
	}
	if inc.CompletionTokens > 0 {
		out.CompletionTokens = inc.CompletionTokens
	}
	if inc.PromptTokensDetails != nil {
		// A frame that reports cache reads is the cumulative one and replaces
		// the block — unless it leaves out the engine's cache-write count the
		// block already held. A frame that reports only that count adds it.
		switch {
		case out.PromptTokensDetails == nil:
			details := *inc.PromptTokensDetails
			out.PromptTokensDetails = &details
		case inc.PromptTokensDetails.CachedTokens > 0:
			details := *inc.PromptTokensDetails
			if details.CreatedCacheTokens == 0 {
				details.CreatedCacheTokens = out.PromptTokensDetails.CreatedCacheTokens
			}
			out.PromptTokensDetails = &details
		case inc.PromptTokensDetails.CreatedCacheTokens > 0:
			details := *out.PromptTokensDetails
			details.CreatedCacheTokens = inc.PromptTokensDetails.CreatedCacheTokens
			out.PromptTokensDetails = &details
		}
	}
	if inc.CompletionTokensDetails != nil && (out.CompletionTokensDetails == nil || inc.CompletionTokensDetails.ReasoningTokens > 0) {
		out.CompletionTokensDetails = inc.CompletionTokensDetails
	}
	if inc.PromptCacheHitTokens > 0 {
		out.PromptCacheHitTokens = inc.PromptCacheHitTokens
	}
	if inc.CacheCreationTokens > 0 {
		out.CacheCreationTokens = inc.CacheCreationTokens
	}
	if inc.AnthropicCacheCreation != nil {
		out.AnthropicCacheCreation = inc.AnthropicCacheCreation
	}
	if len(inc.AnthropicIterations) > 0 {
		out.AnthropicIterations = inc.AnthropicIterations
	}
	if inc.AnthropicTopLevelUsage != nil {
		out.AnthropicTopLevelUsage = inc.AnthropicTopLevelUsage
	}
	out.TotalTokens = out.PromptTokens + out.CompletionTokens
	return &out
}

// OpenAIChunk is a single SSE chunk from the streaming response.
type OpenAIChunk struct {
	ID                string              `json:"id"`
	Object            string              `json:"object"`
	Created           int64               `json:"created"`
	Model             string              `json:"model"`
	Choices           []OpenAIChunkChoice `json:"choices"`
	Usage             *OpenAIChunkUsage   `json:"usage,omitempty"`
	SystemFingerprint string              `json:"system_fingerprint,omitempty"`
	// ServiceTier is the tier the upstream says it served the answer at —
	// on the wire it rides every chunk of a chat stream.
	ServiceTier string `json:"service_tier,omitempty"`
}

type OpenAIChunkChoice struct {
	Index        int              `json:"index"`
	Delta        OpenAIChunkDelta `json:"delta"`
	FinishReason *string          `json:"finish_reason"`
	// StopReason and StopSequence are the Messages API's own words for how the
	// turn ended, on the frame that carries FinishReason, when the upstream
	// spoke Messages (OpenAIResponse.AnthropicStopReason).
	StopReason   string  `json:"-"`
	StopSequence *string `json:"-"`
}

type OpenAIChunkDelta struct {
	Role             string `json:"role,omitempty"`
	Content          string `json:"content,omitempty"`
	ReasoningContent string `json:"reasoning_content,omitempty"`
	// Reasoning is the same text under its other wire name: newer vLLM builds
	// renamed reasoning_content to reasoning. See absorbReasoning.
	Reasoning string `json:"reasoning,omitempty"`
	// Refusal is one piece of the model's refusal (OpenAIMessage.Refusal).
	Refusal   string                `json:"refusal,omitempty"`
	ToolCalls []OpenAIChunkToolCall `json:"tool_calls,omitempty"`
	// Citations is what a Messages upstream cites on a text delta (retrieval,
	// web search). The chat wire has no field for them; they ride beside the
	// text so a Messages client gets the sentence with its sources.
	Citations json.RawMessage `json:"-"`
	// 类二 M-C stream carries (json:"-" — OpenAI wire has no such concepts):
	// SignatureDelta rides an anthropic signature_delta event through the
	// double translation so the client stream keeps the thinking signature;
	// RedactedThinking carries a redacted_thinking content_block_start's raw
	// content_block object to re-emit verbatim.
	SignatureDelta   string          `json:"-"`
	RedactedThinking json.RawMessage `json:"-"`
	// Phase-2 compact 前置: unrecognized-typed content-block events (e.g.
	// compaction blocks under beta) ride VERBATIM through the double
	// translation — PassthroughEvent is the anthropic SSE event type,
	// PassthroughData its original bytes (upstream block index intact).
	PassthroughEvent string          `json:"-"`
	PassthroughData  json.RawMessage `json:"-"`
}

type OpenAIChunkToolCall struct {
	Index    int                     `json:"index"`
	ID       string                  `json:"id,omitempty"`
	Type     string                  `json:"type,omitempty"`
	Function OpenAIChunkFunctionCall `json:"function"`
}

type OpenAIChunkFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type OpenAIChunkUsage struct {
	PromptTokens            int                      `json:"prompt_tokens"`
	CompletionTokens        int                      `json:"completion_tokens"`
	TotalTokens             int                      `json:"total_tokens"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	// PromptCacheHitTokens: DeepSeek dialect (see OpenAIUsage).
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens,omitempty"`
	// CacheCreationTokens carries Anthropic cache_creation_input_tokens through
	// the internal pipeline (billing); never serialized to clients (json:"-").
	CacheCreationTokens int `json:"-"`
	// AnthropicCacheCreation / AnthropicIterations / AnthropicTopLevelUsage:
	// stream-side mirrors of OpenAIUsage's anthropic fidelity carries.
	AnthropicCacheCreation *AnthropicCacheCreation   `json:"-"`
	AnthropicIterations    []AnthropicUsageIteration `json:"-"`
	AnthropicTopLevelUsage *AnthropicUsage           `json:"-"`
}

// SSEChunk wraps a parsed OpenAIChunk or a [DONE] signal.
type SSEChunk struct {
	Chunk *OpenAIChunk
	Done  bool
	// Err is the upstream's error frame when it is the stream's very first
	// frame — a 200 that opened a stream only to fail the request in it. The
	// adapters send it first and nothing after it; the fallback engine reads it
	// before the stream is handed on and fails the route on it, so a consumer
	// that gets the stream from the engine never sees it.
	Err error
}
