package domain

import "encoding/json"

// ResponsesRequest models the OpenAI Responses API request body (/v1/responses).
// Input is kept as RawMessage because it is polymorphic (string or []ResponsesInputItem);
// 3A passthrough forwards the raw bytes untouched, 3B translation parses it.
type ResponsesRequest struct {
	Model              string          `json:"model"`
	Input              json.RawMessage `json:"input"`
	Instructions       string          `json:"instructions,omitempty"`
	MaxOutputTokens    *int            `json:"max_output_tokens,omitempty"`
	PreviousResponseID string          `json:"previous_response_id,omitempty"`
	Store              *bool           `json:"store,omitempty"`
	Stream             bool            `json:"stream,omitempty"`
	Tools              []ResponsesTool `json:"tools,omitempty"`
	ToolChoice         any             `json:"tool_choice,omitempty"`
	Temperature        *float64        `json:"temperature,omitempty"`
	TopP               *float64        `json:"top_p,omitempty"`
	Reasoning          json.RawMessage `json:"reasoning,omitempty"`
	User               string          `json:"user,omitempty"`
	Metadata           json.RawMessage `json:"metadata,omitempty"`
	// Text is the response's text configuration: its format (a JSON schema or
	// object the answer must fit) is the chat wire's response_format.
	Text json.RawMessage `json:"text,omitempty"`
}

// ResponsesTool is a function tool definition in the Responses API. Unlike
// Chat Completions the definition is FLAT on the wire —
// {"type":"function","name":…,"description":…,"parameters":{…},"strict":true}:
// there is no nested "function" object. Decoding it through the chat shape
// left every name and schema empty. The nested chat shape is still accepted on
// decode (clients that copy chat tool payloads), so a definition is never
// silently reduced to an empty name.
type ResponsesTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

func (t *ResponsesTool) UnmarshalJSON(data []byte) error {
	var wire struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      *bool           `json:"strict"`
		Function    *struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
			Strict      *bool           `json:"strict"`
		} `json:"function"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	t.Type, t.Name, t.Description, t.Parameters, t.Strict = wire.Type, wire.Name, wire.Description, wire.Parameters, wire.Strict
	if fn := wire.Function; fn != nil {
		if t.Name == "" {
			t.Name = fn.Name
		}
		if t.Description == "" {
			t.Description = fn.Description
		}
		if len(t.Parameters) == 0 {
			t.Parameters = fn.Parameters
		}
		if t.Strict == nil {
			t.Strict = fn.Strict
		}
	}
	return nil
}

// ResponsesInputItem covers the item types that may appear when Input is an array.
// Only the fields relevant to 3B translation are modeled.
type ResponsesInputItem struct {
	Type      string          `json:"type"`                // message | function_call | function_call_output | reasoning; empty = easy input message
	Role      string          `json:"role,omitempty"`      // message
	Content   json.RawMessage `json:"content,omitempty"`   // message: string or []part
	CallID    string          `json:"call_id,omitempty"`   // function_call / function_call_output
	Name      string          `json:"name,omitempty"`      // function_call
	Arguments string          `json:"arguments,omitempty"` // function_call
	Output    json.RawMessage `json:"output,omitempty"`    // function_call_output: string or []part
	ID        string          `json:"id,omitempty"`        // function_call (carried id)
}

// ResponsesOutputItem models an item in the Responses response Output array.
type ResponsesOutputItem struct {
	Type      string                 `json:"type"` // message | function_call | reasoning
	ID        string                 `json:"id,omitempty"`
	Role      string                 `json:"role,omitempty"` // message
	Status    string                 `json:"status,omitempty"`
	Content   []ResponsesContentPart `json:"content,omitempty"`   // message
	CallID    string                 `json:"call_id,omitempty"`   // function_call
	Name      string                 `json:"name,omitempty"`      // function_call
	Arguments string                 `json:"arguments,omitempty"` // function_call
	// Summary is a reasoning item's summary parts (summary_text). A chat
	// upstream's reasoning, which it streams in the open, is carried here: the
	// Responses wire has no field for raw reasoning text of a chat model.
	Summary []ResponsesContentPart `json:"summary,omitempty"`
}

type ResponsesContentPart struct {
	Type string `json:"type"` // output_text | refusal
	Text string `json:"text,omitempty"`
	// Refusal carries a refusal part's text: the Responses wire keys it
	// "refusal", not "text".
	Refusal string `json:"refusal,omitempty"`
}

// ResponsesResponse models the OpenAI Responses API non-streaming response.
// 3B reverse-translation produces this from an internal OpenAIResponse.
type ResponsesResponse struct {
	ID                 string                `json:"id"`
	Object             string                `json:"object"` // "response"
	Status             string                `json:"status"` // completed | incomplete | failed
	Model              string                `json:"model,omitempty"`
	Output             []ResponsesOutputItem `json:"output"`
	Usage              ResponsesUsage        `json:"usage"`
	PreviousResponseID string                `json:"previous_response_id,omitempty"`
	// IncompleteDetails says why a response ended incomplete (Status
	// "incomplete"): max_output_tokens or content_filter.
	IncompleteDetails *ResponsesIncompleteDetails `json:"incomplete_details,omitempty"`
}

type ResponsesIncompleteDetails struct {
	Reason string `json:"reason"`
}

type ResponsesUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
	// CacheCreationTokens carries the Anthropic prompt-cache write count from
	// the upstream chat usage (3B translated path) — internal observability
	// only, never serialized to the client (the Responses wire format has no
	// such field). Mirrors the domain.OpenAIUsage.CacheCreationTokens
	// precedent (json:"-").
	CacheCreationTokens int `json:"-"`
	// CacheCreation1hTokens carries the 1-hour TTL subset of CacheCreationTokens
	// on the 3B translated path so cache pricing applies the 1h write premium.
	CacheCreation1hTokens int `json:"-"`
	// EngineCacheCreatedTokens carries the engine KV prefix cache's write
	// count (vLLM created_cache_tokens) from the upstream chat usage on the
	// 3B translated path — observability only, never serialized (json:"-").
	EngineCacheCreatedTokens int                           `json:"-"`
	InputTokensDetails       *ResponsesInputTokensDetails  `json:"input_tokens_details,omitempty"`
	OutputTokensDetails      *ResponsesOutputTokensDetails `json:"output_tokens_details,omitempty"`
}

type ResponsesInputTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

type ResponsesOutputTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// ResponsesEvent models a single Responses streaming event written as SSE.
// Wire format: "event: <Type>\ndata: <json payload>\n\n".
type ResponsesEvent struct {
	Type    string `json:"type"`
	Payload any    `json:"-"` // marshaled inline into the SSE data line
}
