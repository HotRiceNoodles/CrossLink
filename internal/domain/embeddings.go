package domain

import "encoding/json"

type EmbeddingsRequest struct {
	Model          string `json:"model"`
	Input          any    `json:"input"`
	EncodingFormat string `json:"encoding_format,omitempty"`
	Dimensions     int    `json:"dimensions,omitempty"`
	User           string `json:"user,omitempty"`
}

type EmbeddingsResponse struct {
	Object string          `json:"object"`
	Data   []EmbeddingData `json:"data"`
	Model  string          `json:"model"`
	Usage  EmbeddingsUsage `json:"usage"`
}

type EmbeddingData struct {
	Object    string          `json:"object"`
	Index     int             `json:"index"`
	Embedding json.RawMessage `json:"embedding"`
}

type EmbeddingsUsage struct {
	PromptTokens int `json:"prompt_tokens"`
	TotalTokens  int `json:"total_tokens"`
	// PromptTokensDetails carries the prompt-cache share of the input where
	// the upstream reports one (prompt_tokens_details.cached_tokens), as the
	// chat usage does: parts of PromptTokens, priced by the mapping's
	// prompt-cache pricing.
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
}
