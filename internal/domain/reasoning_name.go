package domain

import "encoding/json"

// The model's reasoning reaches the gateway under two wire names:
// reasoning_content, and reasoning — the name newer vLLM builds renamed it
// to. The gateway speaks one name outward. A response (OpenAIResponse,
// OpenAIChunk) folds whichever arrived into ReasoningContent when it is
// decoded, so nothing downstream has to know both; a request message keeps
// both as the client sent them, so an assistant turn replayed in the history
// goes back to the upstream under the name it came with.

// ReasoningText is the reasoning text of a message under either name.
func (m *OpenAIMessage) ReasoningText() string {
	if m.ReasoningContent != "" {
		return m.ReasoningContent
	}
	return m.Reasoning
}

// ReasoningText is the reasoning text of a stream delta under either name.
func (d *OpenAIChunkDelta) ReasoningText() string {
	if d.ReasoningContent != "" {
		return d.ReasoningContent
	}
	return d.Reasoning
}

func (m *OpenAIMessage) absorbReasoning() {
	if m.ReasoningContent == "" {
		m.ReasoningContent = m.Reasoning
	}
	m.Reasoning = ""
}

func (d *OpenAIChunkDelta) absorbReasoning() {
	if d.ReasoningContent == "" {
		d.ReasoningContent = d.Reasoning
	}
	d.Reasoning = ""
}

func (r *OpenAIResponse) UnmarshalJSON(data []byte) error {
	type alias OpenAIResponse
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*r = OpenAIResponse(a)
	for i := range r.Choices {
		r.Choices[i].Message.absorbReasoning()
	}
	return nil
}

func (c *OpenAIChunk) UnmarshalJSON(data []byte) error {
	type alias OpenAIChunk
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*c = OpenAIChunk(a)
	for i := range c.Choices {
		c.Choices[i].Delta.absorbReasoning()
	}
	return nil
}
