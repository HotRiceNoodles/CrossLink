package domain

import "encoding/json"

// AnthropicDefaultMaxTokens is the output limit a request that named none
// gets on the Anthropic wire, which requires one: the highest limit every
// Anthropic model takes. The ONE definition of that default — the reverse
// translation fills it in, and a provider whose models answer longer replaces
// it through extra_config.default_max_tokens.
const AnthropicDefaultMaxTokens = 4096

// AnthropicRequest corresponds to POST /v1/messages request body.
type AnthropicRequest struct {
	Model         string             `json:"model"`
	MaxTokens     int                `json:"max_tokens"`
	Messages      []AnthropicMessage `json:"messages"`
	System        json.RawMessage    `json:"system,omitempty"`
	Stream        bool               `json:"stream,omitempty"`
	Temperature   *float64           `json:"temperature,omitempty"`
	TopP          *float64           `json:"top_p,omitempty"`
	TopK          *int               `json:"top_k,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	Metadata      *AnthropicMetadata `json:"metadata,omitempty"`
	Tools         json.RawMessage    `json:"tools,omitempty"`
	ToolChoice    json.RawMessage    `json:"tool_choice,omitempty"`
	Thinking      json.RawMessage    `json:"thinking,omitempty"`
	// Extensions is the M3 admission envelope, set by the inbound handler
	// AFTER unmarshal — json:"-" means client JSON can never populate it.
	// AnthropicToOpenAI carries it onto the internal request verbatim.
	Extensions *ProtocolExtensions `json:"-"`
}

type AnthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// Thinking is the extended-thinking block's reasoning text — thinking
	// blocks key it as "thinking", NOT "text" (the pre-类二 mapping read Text
	// and was therefore always empty for real upstreams).
	Thinking string          `json:"thinking,omitempty"`
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Input    json.RawMessage `json:"input,omitempty"`

	// image fields
	Source json.RawMessage `json:"source,omitempty"`

	// Citations is a text block's citations, where the model gives them
	// (retrieval, web search): carried as they came. The struct had no room
	// for them, so a Messages client reading a Messages upstream — a text
	// block, a document, anything cited — got the sentence without its sources.
	Citations json.RawMessage `json:"citations,omitempty"`

	// CacheControl is the Anthropic prompt-cache marker ("cache_control"),
	// carried verbatim — RawMessage preserves the exact bytes (ephemeral and
	// the 1h TTL variant). Forward translation captures it per block; reverse
	// translation re-attaches it. Without this carry the marker dies at the
	// gateway and the upstream's explicit prompt caching never activates.
	CacheControl json.RawMessage `json:"cache_control,omitempty"`

	// Raw is the VERBATIM wire bytes of an unrecognized block type (Phase-2
	// block fidelity): UnmarshalJSON stashes them for types the struct cannot
	// represent losslessly (e.g. compaction blocks arriving under beta),
	// MarshalJSON re-emits them byte-for-byte. Recognized types leave it nil
	// and use the typed fields exactly as before.
	Raw json.RawMessage `json:"-"`

	// Thinking fidelity (类二): extended-thinking blocks carry a signature
	// that binds the block's content — clients MUST pass it back exactly, and
	// redacted_thinking carries an opaque data blob. Without these fields the
	// signature dies at the gateway and multi-turn tool-use-with-thinking
	// breaks (upstream 400s or silently degrades).
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"` // redacted_thinking: opaque encrypted payload

	// tool_result fields
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

// knownBlockTypes lists content-block types the typed struct above represents
// losslessly; anything else switches to verbatim Raw carry (Phase-2 fidelity).
// "document" is NOT listed: the struct has no title / context / citations
// fields, so a typed round trip would silently shrink a document block.
var knownBlockTypes = map[string]bool{
	"text": true, "thinking": true, "redacted_thinking": true,
	"tool_use": true, "tool_result": true, "image": true,
}

// UnmarshalJSON parses the typed fields; for a type the struct cannot
// represent it additionally stashes the original bytes in Raw so the block
// survives a gateway round trip byte-for-byte.
func (b *ContentBlock) UnmarshalJSON(data []byte) error {
	type alias ContentBlock
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*b = ContentBlock(a)
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &probe) == nil && !knownBlockTypes[probe.Type] {
		raw := make(json.RawMessage, len(data))
		copy(raw, data)
		b.Raw = raw
	}
	return nil
}

// MarshalJSON re-emits unrecognized-typed blocks verbatim (Raw); recognized
// types marshal through the typed fields exactly as before — with one
// exception: a text block always carries its text, empty included. The field
// is omitted when empty, so an upstream that answered with nothing came out as
// {"type":"text"}: not a text block to a typed client, which builds one from
// the field and found none.
func (b ContentBlock) MarshalJSON() ([]byte, error) {
	if len(b.Raw) > 0 {
		return b.Raw, nil
	}
	type alias ContentBlock
	out, err := json.Marshal(alias(b))
	if err != nil || b.Type != "text" || b.Text != "" {
		return out, err
	}
	// Spliced in before the closing brace, so every other field stays where
	// the typed marshaling put it.
	n := len(out)
	if n == 0 || out[n-1] != '}' {
		return out, nil
	}
	if out[n-2] == '{' {
		return append(out[:n-1], `"text":""}`...), nil
	}
	return append(out[:n-1], `,"text":""}`...), nil
}

type AnthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type AnthropicToolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use,omitempty"`
}

type AnthropicMetadata struct {
	UserID string `json:"user_id,omitempty"`
}

// AnthropicResponse corresponds to non-streaming response.
type AnthropicResponse struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Content      []ContentBlock `json:"content"`
	Model        string         `json:"model"`
	StopReason   string         `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	Usage        AnthropicUsage `json:"usage"`
}

type AnthropicCacheCreation struct {
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens,omitempty"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens,omitempty"`
}

// AnthropicOutputTokensDetails is the Messages API usage.output_tokens_details:
// a read-only breakdown of output_tokens by category.
type AnthropicOutputTokensDetails struct {
	ThinkingTokens int `json:"thinking_tokens"`
}

// AnthropicUsageIteration represents a single sampling/compaction iteration
// entry in Anthropic Messages API usage.iterations (compact-2026-01-12).
type AnthropicUsageIteration struct {
	Type                     string                  `json:"type"`
	InputTokens              int                     `json:"input_tokens"`
	OutputTokens             int                     `json:"output_tokens"`
	CacheReadInputTokens     int                     `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int                     `json:"cache_creation_input_tokens,omitempty"`
	CacheCreation            *AnthropicCacheCreation `json:"cache_creation,omitempty"`
}

type AnthropicUsage struct {
	InputTokens              int                     `json:"input_tokens"`
	OutputTokens             int                     `json:"output_tokens"`
	CacheReadInputTokens     int                     `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int                     `json:"cache_creation_input_tokens"`
	CacheCreation            *AnthropicCacheCreation `json:"cache_creation,omitempty"`
	ServiceTier              string                  `json:"service_tier,omitempty"`
	// OutputTokensDetails decomposes OutputTokens — the Messages API
	// usage.output_tokens_details: output_tokens stays the inclusive total,
	// thinking_tokens is the share spent on reasoning. The OpenAI-shaped
	// counterpart is completion_tokens_details.reasoning_tokens. Nil (omitted)
	// when the upstream reported no reasoning share.
	OutputTokensDetails *AnthropicOutputTokensDetails `json:"output_tokens_details,omitempty"`
	// Iterations: on-demand compaction reports per-iteration usage entries here
	// (e.g. [{"type":"compaction",...},{"type":"message",...}]). Top-level
	// input_tokens/output_tokens exclude compaction iterations; billing sums
	// across iterations while the anthropic-facing response preserves them.
	Iterations []AnthropicUsageIteration `json:"iterations,omitempty"`
}

// SSEEvent represents an Anthropic SSE output event.
type SSEEvent struct {
	Event string          `json:"-"`
	Data  json.RawMessage `json:"-"`
}
