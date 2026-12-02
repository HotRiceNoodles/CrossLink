package translator

import (
	"encoding/json"
	"strings"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/pkg/token"
)

type streamState int

const (
	stateInit streamState = iota
	stateStarted
	stateBlockActive
	stateFinishing
	stateDone
)

type StreamTranslator struct {
	state                  streamState
	messageID              string
	requestedModel         string
	inputTokens            int
	outputTokens           int
	outputEstimate         int
	usageSeen              bool // upstream sent a real input usage number (not the seed estimate)
	finalOutputUsageSeen   bool // upstream sent a terminal/usage-only completion_tokens count
	reasoningTokens        int
	cacheReadTokens        int
	cacheCreationTokens    int
	anthropicCacheCreation *domain.AnthropicCacheCreation
	anthropicIterations    []domain.AnthropicUsageIteration
	anthropicTopLevelUsage *domain.AnthropicUsage
	pendingStopReason      string
	blockIndex             int

	// Block type tracking: "text", "thinking", or "" (no active block)
	activeBlockType string

	// Tool use tracking during streaming, keyed by the OpenAI tool_calls index.
	tools         map[int]*toolStreamState
	toolOrder     []int // first-seen order, used to flush blocks deterministically
	activeToolIdx int   // OpenAI index of the tool whose block is open; -1 = none
}

// toolStreamState tracks one in-flight tool call. Anthropic content blocks are
// strictly sequential (start → deltas → stop, never reopened), while OpenAI may
// interleave argument fragments across parallel tool calls (all headers first,
// then fragments by index). So only the currently open tool block streams its
// deltas inline; fragments for other tools buffer here and flush in order when
// the earlier blocks can be closed (at finish / provider disconnect).
type toolStreamState struct {
	id   string
	name string
	args strings.Builder

	blockIndex int // assigned when the block is opened
	opened     bool
	closed     bool
}

func NewStreamTranslator(messageID, requestedModel string, inputTokens int) *StreamTranslator {
	return &StreamTranslator{
		state:          stateInit,
		messageID:      messageID,
		requestedModel: requestedModel,
		inputTokens:    inputTokens,
		activeToolIdx:  -1,
	}
}

func (t *StreamTranslator) InputTokens() int { return t.inputTokens }
func (t *StreamTranslator) UsageSeen() bool  { return t.usageSeen }
func (t *StreamTranslator) OutputTokens() int {
	if t.finalOutputUsageSeen {
		return t.outputTokens
	}
	if t.outputEstimate > t.outputTokens {
		return t.outputEstimate
	}
	return t.outputTokens
}
func (t *StreamTranslator) ReasoningTokens() int     { return t.reasoningTokens }
func (t *StreamTranslator) CacheReadTokens() int     { return t.cacheReadTokens }
func (t *StreamTranslator) CacheCreationTokens() int { return t.cacheCreationTokens }

// CacheCreation1hTokens is the subset of the cache-write tokens that was
// written with Anthropic's 1-hour TTL (usage.cache_creation.
// ephemeral_1h_input_tokens); 0 when the upstream reports no TTL split.
func (t *StreamTranslator) CacheCreation1hTokens() int {
	if t.anthropicCacheCreation == nil {
		return 0
	}
	return t.anthropicCacheCreation.Ephemeral1hInputTokens
}

func GenerateMessageID() string { return generateMessageID() }

// applyUsage merges an upstream OpenAIChunkUsage into the translator state
// without allowing partial/zero fields in one frame to clobber non-zero counts
// captured from an earlier frame.
func (t *StreamTranslator) applyUsage(u *domain.OpenAIChunkUsage, isFinal bool) {
	if u == nil {
		return
	}
	if u.PromptTokens > 0 {
		t.inputTokens = u.PromptTokens
		t.usageSeen = true
	}
	if u.CompletionTokens > 0 {
		t.outputTokens = u.CompletionTokens
		if isFinal {
			t.finalOutputUsageSeen = true
		}
	}
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens > 0 {
		t.reasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}
	// 断点 E:方言归一(DeepSeek prompt_cache_hit_tokens fallback)。
	if cr := u.CacheReadTokens(); cr > 0 {
		t.cacheReadTokens = cr
	}
	if u.CacheCreationTokens > 0 {
		t.cacheCreationTokens = u.CacheCreationTokens
	}
	if u.AnthropicCacheCreation != nil {
		t.anthropicCacheCreation = u.AnthropicCacheCreation
	}
	if len(u.AnthropicIterations) > 0 {
		t.anthropicIterations = append([]domain.AnthropicUsageIteration(nil), u.AnthropicIterations...)
	}
	if u.AnthropicTopLevelUsage != nil {
		snap := *u.AnthropicTopLevelUsage
		snap.Iterations = append([]domain.AnthropicUsageIteration(nil), u.AnthropicTopLevelUsage.Iterations...)
		t.anthropicTopLevelUsage = &snap
	}
}

func (t *StreamTranslator) anthropicUncachedInput() int {
	if t.anthropicTopLevelUsage != nil {
		return t.anthropicTopLevelUsage.InputTokens
	}
	u := t.inputTokens - t.cacheReadTokens - t.cacheCreationTokens
	if u < 0 {
		return 0
	}
	return u
}

func (t *StreamTranslator) startUsage() domain.AnthropicUsage {
	return domain.AnthropicUsage{
		InputTokens:              t.anthropicUncachedInput(),
		OutputTokens:             t.outputTokens,
		CacheReadInputTokens:     t.cacheReadTokens,
		CacheCreationInputTokens: t.cacheCreationTokens,
		CacheCreation:            t.anthropicCacheCreation,
	}
}

func (t *StreamTranslator) deltaUsage() domain.AnthropicUsage {
	if t.anthropicTopLevelUsage != nil {
		out := *t.anthropicTopLevelUsage
		if len(t.anthropicIterations) > 0 {
			out.Iterations = append([]domain.AnthropicUsageIteration(nil), t.anthropicIterations...)
		}
		return out
	}
	return domain.AnthropicUsage{
		InputTokens:              t.anthropicUncachedInput(),
		OutputTokens:             t.OutputTokens(),
		CacheReadInputTokens:     t.cacheReadTokens,
		CacheCreationInputTokens: t.cacheCreationTokens,
		CacheCreation:            t.anthropicCacheCreation,
		Iterations:               append([]domain.AnthropicUsageIteration(nil), t.anthropicIterations...),
	}
}

func (t *StreamTranslator) finishStream(stopReason string) []domain.SSEEvent {
	if stopReason == "" {
		stopReason = "end_turn"
	}
	t.state = stateDone
	return []domain.SSEEvent{
		messageDelta(stopReason, t.deltaUsage(), t.usageSeen),
		messageStop(),
	}
}

func (t *StreamTranslator) TranslateChunk(sseChunk domain.SSEChunk) []domain.SSEEvent {
	if sseChunk.Done {
		if t.state == stateFinishing {
			return t.finishStream(t.pendingStopReason)
		}
		return nil
	}

	chunk := sseChunk.Chunk
	if chunk == nil {
		return nil
	}

	var events []domain.SSEEvent

	if t.state == stateInit {
		if chunk.Usage != nil {
			t.applyUsage(chunk.Usage, false)
		}
		events = append(events, buildMessageStart(t.messageID, t.requestedModel, t.startUsage()))
		t.state = stateStarted
	}

	if len(chunk.Choices) == 0 {
		if chunk.Usage != nil {
			t.applyUsage(chunk.Usage, true)
		}
		if t.state == stateFinishing {
			events = append(events, t.finishStream(t.pendingStopReason)...)
		}
		return events
	}

	delta := chunk.Choices[0]

	// Phase-2 compact 前置: unrecognized-typed block events re-emit VERBATIM
	// (event type + original bytes, upstream block index intact). Starts close
	// any locally-active block first (anthropic streams never nest blocks);
	// stops sync the local index counter to the upstream sequence so later
	// locally-generated blocks cannot collide with an index already seen.
	if delta.Delta.PassthroughEvent != "" {
		var probe struct {
			Index int `json:"index"`
		}
		_ = json.Unmarshal(delta.Delta.PassthroughData, &probe)
		switch delta.Delta.PassthroughEvent {
		case "content_block_start":
			if t.state == stateBlockActive {
				events = append(events, contentBlockStop(t.blockIndex))
				t.blockIndex++
				t.activeBlockType = ""
				t.state = stateStarted
			}
			if probe.Index > t.blockIndex {
				t.blockIndex = probe.Index
			}
		case "content_block_stop":
			t.blockIndex = probe.Index + 1
			t.activeBlockType = ""
			t.state = stateStarted
		}
		events = append(events, domain.SSEEvent{Event: delta.Delta.PassthroughEvent, Data: delta.Delta.PassthroughData})
		return events
	}

	// Handle reasoning content (thinking blocks)
	if delta.Delta.ReasoningContent != "" {
		if t.state == stateStarted {
			events = append(events, thinkingBlockStart(t.blockIndex))
			t.activeBlockType = "thinking"
			t.state = stateBlockActive
		}
		if t.state == stateBlockActive && t.activeBlockType == "thinking" {
			events = append(events, thinkingBlockDelta(t.blockIndex, delta.Delta.ReasoningContent))
			t.outputEstimate += token.Estimate(delta.Delta.ReasoningContent)
		}
	}

	// 类二 M-C: thinking signature — re-emit the signature_delta verbatim so
	// anthropic clients can echo the block back with its signature intact.
	if delta.Delta.SignatureDelta != "" && t.state == stateBlockActive && t.activeBlockType == "thinking" {
		events = append(events, signatureBlockDelta(t.blockIndex, delta.Delta.SignatureDelta))
	}

	// 类二 M-C: redacted_thinking block — the carried content_block object is
	// re-emitted verbatim (open+implied close; redacted blocks emit no deltas).
	if len(delta.Delta.RedactedThinking) > 0 {
		if t.state == stateBlockActive {
			events = append(events, contentBlockStop(t.blockIndex))
			t.blockIndex++
		}
		events = append(events, redactedBlockStart(t.blockIndex, delta.Delta.RedactedThinking))
		events = append(events, contentBlockStop(t.blockIndex))
		t.blockIndex++
		t.activeBlockType = ""
		t.state = stateStarted
	}

	// Handle tool_calls in delta
	if len(delta.Delta.ToolCalls) > 0 {
		events = append(events, t.translateToolCallDelta(delta.Delta.ToolCalls)...)
	}

	// Handle text content
	if delta.Delta.Content != "" {
		// Close thinking block if active, transition to text
		if t.state == stateBlockActive && t.activeBlockType == "thinking" {
			events = append(events, contentBlockStop(t.blockIndex))
			t.blockIndex++
			t.activeBlockType = ""
			t.state = stateStarted
		}
		if t.state == stateStarted {
			events = append(events, contentBlockStart(t.blockIndex))
			t.activeBlockType = "text"
			t.state = stateBlockActive
		}
		if t.state == stateBlockActive && t.activeBlockType == "text" {
			events = append(events, contentBlockDelta(t.blockIndex, delta.Delta.Content))
			t.outputEstimate += token.Estimate(delta.Delta.Content)
		}
	}

	if delta.FinishReason != nil && *delta.FinishReason != "" {
		// Close any active tool_use block
		toolEvents := t.closeActiveToolBlock()
		events = append(events, toolEvents...)
		// If still blockActive, close the thinking or text block.
		if t.state == stateBlockActive {
			events = append(events, contentBlockStop(t.blockIndex))
			t.activeBlockType = ""
		}

		stopReason := finishReasonToStopReason(*delta.FinishReason)
		if chunk.Usage != nil {
			t.applyUsage(chunk.Usage, true)
			events = append(events, t.finishStream(stopReason)...)
		} else {
			// Standard OpenAI stream_options.include_usage sends the real usage
			// in a trailing choices:[] chunk AFTER finish_reason. Defer
			// message_delta + message_stop until that chunk or [DONE] arrives so
			// Anthropic clients receive authoritative usage instead of estimates.
			t.pendingStopReason = stopReason
			t.state = stateFinishing
		}
	}

	return events
}

func (t *StreamTranslator) translateToolCallDelta(toolCalls []domain.OpenAIChunkToolCall) []domain.SSEEvent {
	var events []domain.SSEEvent

	for _, tc := range toolCalls {
		// New tool call starts when ID is present
		if tc.ID != "" {
			if prev := t.tools[tc.Index]; prev != nil && prev.id == tc.ID {
				continue // duplicate header for an already-tracked call
			}

			// Close any active text/thinking block. An open tool_use block is
			// NOT closed here: its argument fragments may still arrive, and
			// Anthropic blocks cannot be reopened once stopped.
			if t.state == stateBlockActive && t.activeBlockType != "" {
				events = append(events, contentBlockStop(t.blockIndex))
				t.blockIndex++
				t.activeBlockType = ""
				t.state = stateStarted
			}

			if t.tools == nil {
				t.tools = make(map[int]*toolStreamState)
			}
			t.tools[tc.Index] = &toolStreamState{id: tc.ID, name: tc.Function.Name}
			t.toolOrder = append(t.toolOrder, tc.Index)
			t.state = stateBlockActive

			// Open the block immediately only when no other tool block is
			// open; otherwise defer until closeActiveToolBlock flushes in order.
			if t.activeToolIdx < 0 {
				events = append(events, t.openToolBlock(tc.Index)...)
			}
		}

		// Arguments delta
		if tc.Function.Arguments != "" {
			tool, ok := t.tools[tc.Index]
			if !ok {
				continue
			}
			if t.activeToolIdx == tc.Index {
				events = append(events, toolUseArgumentsDelta(tool.blockIndex, tc.Function.Arguments))
			}
			if tool.args.Len() <= 1<<20 { // 1MB max per tool
				tool.args.WriteString(tc.Function.Arguments)
			}
			t.outputEstimate += token.Estimate(tc.Function.Arguments)
		}
	}

	return events
}

// openToolBlock emits content_block_start for the tool and marks it active.
func (t *StreamTranslator) openToolBlock(idx int) []domain.SSEEvent {
	tool := t.tools[idx]
	tool.blockIndex = t.blockIndex
	tool.opened = true
	t.activeToolIdx = idx
	return []domain.SSEEvent{toolUseBlockStart(tool.blockIndex, tool.id, tool.name)}
}

// closeActiveToolBlock closes the open tool block and flushes any deferred
// tool blocks (with their buffered arguments) in first-seen order.
func (t *StreamTranslator) closeActiveToolBlock() []domain.SSEEvent {
	var events []domain.SSEEvent
	for _, idx := range t.toolOrder {
		tool := t.tools[idx]
		if tool.closed {
			continue
		}
		if !tool.opened {
			events = append(events, t.openToolBlock(idx)...)
			if args := tool.args.String(); args != "" {
				events = append(events, toolUseArgumentsDelta(tool.blockIndex, args))
			}
		}
		events = append(events, contentBlockStop(tool.blockIndex))
		tool.closed = true
		t.blockIndex++
	}
	t.activeToolIdx = -1
	if len(t.toolOrder) > 0 {
		t.state = stateStarted
	}
	return events
}

// OnProviderDisconnect closes out the message when the upstream channel ended
// without an in-band terminal. cleanTerminal reports whether the provider
// signaled a clean stream completion (SSEChunk.Done — [DONE] sentinel, or a
// synthesized clean terminal from the read loops). A mid-stream truncation
// (cleanTerminal=false) must surface as a structured stream_interrupted error
// event followed by message_stop — never be laundered into a normal end_turn
// completion, which would hand agent loops silently truncated tool arguments.
func (t *StreamTranslator) OnProviderDisconnect(cleanTerminal bool) []domain.SSEEvent {
	if t.state == stateDone {
		return nil // in-band terminal already emitted
	}

	var events []domain.SSEEvent

	if !cleanTerminal {
		// Close any dangling block so the event sequence stays parseable, then
		// emit the same wire shape writeStreamInterruptedAnthropic produces:
		// error(stream_interrupted) + message_stop.
		switch t.state {
		case stateBlockActive:
			if len(t.toolOrder) > 0 {
				events = append(events, t.closeActiveToolBlock()...)
			} else {
				events = append(events, contentBlockStop(t.blockIndex))
				t.activeBlockType = ""
			}
		case stateInit:
			events = append(events, buildMessageStart(t.messageID, t.requestedModel, domain.AnthropicUsage{}))
		case stateStarted, stateFinishing:
		}
		events = append(events, streamInterruptedError())
		events = append(events, messageStop())
		t.state = stateDone
		return events
	}

	switch t.state {
	case stateBlockActive:
		if len(t.toolOrder) > 0 {
			events = append(events, t.closeActiveToolBlock()...)
		} else {
			events = append(events, contentBlockStop(t.blockIndex))
			t.activeBlockType = ""
		}
		fallthrough
	case stateStarted:
		events = append(events, t.finishStream("end_turn")...)
	case stateFinishing:
		events = append(events, t.finishStream(t.pendingStopReason)...)
	case stateInit:
		events = append(events, buildMessageStart(t.messageID, t.requestedModel, domain.AnthropicUsage{}))
		events = append(events, messageDelta("end_turn", domain.AnthropicUsage{}, false))
		events = append(events, messageStop())
		t.state = stateDone
	}

	t.state = stateDone
	return events
}
