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
	state          streamState
	messageID      string
	requestedModel string
	inputTokens    int
	outputTokens   int
	// outputTally counts the characters of every text / thinking / tool-argument
	// delta; the estimate is taken over the whole stream at the end, never per
	// delta (a short ASCII delta rounds down to zero on its own).
	outputTally          token.Tally
	usageSeen            bool // upstream sent a real input usage number (not the seed estimate)
	finalOutputUsageSeen bool // upstream sent a terminal/usage-only completion_tokens count
	reasoningTokens      int
	cacheReadTokens      int
	cacheCreationTokens  int
	// createdCacheTokens is the engine KV prefix cache's write count the
	// upstream reported (vLLM created_cache_tokens); recorded, never priced.
	createdCacheTokens     int
	anthropicCacheCreation *domain.AnthropicCacheCreation
	anthropicIterations    []domain.AnthropicUsageIteration
	anthropicTopLevelUsage *domain.AnthropicUsage
	pendingStopReason      string
	pendingStopSequence    *string // the stop sequence that ended the turn, when one did
	blockIndex             int

	// Block type tracking: "text", "thinking", or "" (no active block)
	activeBlockType string

	// Tool use tracking during streaming. tools maps an OpenAI tool_calls index
	// to the call it currently names; toolOrder lists every call in first-seen
	// order and nextTool is the next of them to open a block. The index alone
	// does not identify a call — an upstream may reuse one index for several
	// calls — so order is kept by call, and a new ID on an index starts a new
	// call.
	tools     map[int]*toolStreamState
	toolOrder []*toolStreamState
	nextTool  int
	// activeTool is the call whose block is open; nil = none.
	activeTool *toolStreamState
	// pendingText is text that arrived while a tool block was open: it goes
	// out, as a text block of its own, once the tool blocks are closed.
	pendingText strings.Builder
}

// toolStreamState tracks one in-flight tool call. Anthropic content blocks are
// strictly sequential (start → deltas → stop, never reopened), while OpenAI may
// interleave argument fragments across parallel tool calls (all headers first,
// then fragments by index). So only the open tool block streams its deltas
// inline; fragments for the others buffer here and flush when their block
// opens (at finish / provider disconnect).
type toolStreamState struct {
	id   string
	name string
	// args holds the fragments received while the block was not open yet.
	args strings.Builder

	blockIndex int // assigned when the block is opened
}

func NewStreamTranslator(messageID, requestedModel string, inputTokens int) *StreamTranslator {
	return &StreamTranslator{
		state:          stateInit,
		messageID:      messageID,
		requestedModel: requestedModel,
		inputTokens:    inputTokens,
	}
}

func (t *StreamTranslator) InputTokens() int { return t.inputTokens }
func (t *StreamTranslator) UsageSeen() bool  { return t.usageSeen }
func (t *StreamTranslator) OutputTokens() int {
	if t.finalOutputUsageSeen {
		return t.outputTokens
	}
	if estimate := t.outputTally.Estimate(); estimate > t.outputTokens {
		return estimate
	}
	return t.outputTokens
}

// TokensEstimated reports whether the input or the output count is the
// gateway's estimate rather than a number the upstream reported: the input is,
// when no usage frame carried one; the output is, when the final frame's count
// is missing and the tally of what the stream wrote stands in for it.
func (t *StreamTranslator) TokensEstimated() bool {
	return !t.usageSeen || (!t.finalOutputUsageSeen && t.outputTally.Estimate() > t.outputTokens)
}

func (t *StreamTranslator) ReasoningTokens() int     { return t.reasoningTokens }
func (t *StreamTranslator) CacheReadTokens() int     { return t.cacheReadTokens }
func (t *StreamTranslator) CacheCreationTokens() int { return t.cacheCreationTokens }

// CreatedCacheTokens returns the engine KV prefix cache's write count the
// upstream reported (vLLM created_cache_tokens).
func (t *StreamTranslator) CreatedCacheTokens() int { return t.createdCacheTokens }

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
	if c := u.CreatedCacheTokens(); c > 0 {
		t.createdCacheTokens = c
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
		OutputTokensDetails:      outputTokensDetails(t.reasoningTokens, t.OutputTokens()),
		Iterations:               append([]domain.AnthropicUsageIteration(nil), t.anthropicIterations...),
	}
}

// finishStopReason is the Anthropic stop_reason of this stream's turn for an
// OpenAI finish_reason: a stream that carried tool calls ends with tool_use
// unless the finish_reason says otherwise (stopReasonFor). An empty
// finishReason is a stream that ended without one.
func (t *StreamTranslator) finishStopReason(finishReason string) string {
	return stopReasonFor(finishReason, len(t.toolOrder) > 0)
}

func (t *StreamTranslator) finishStream(stopReason string, stopSequence *string) []domain.SSEEvent {
	if stopReason == "" {
		stopReason = "end_turn"
	}
	t.state = stateDone
	return []domain.SSEEvent{
		messageDelta(stopReason, stopSequence, t.deltaUsage(), t.usageSeen),
		messageStop(),
	}
}

func (t *StreamTranslator) TranslateChunk(sseChunk domain.SSEChunk) []domain.SSEEvent {
	if sseChunk.Done {
		if t.state == stateFinishing {
			return t.finishStream(t.pendingStopReason, t.pendingStopSequence)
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
			events = append(events, t.finishStream(t.pendingStopReason, t.pendingStopSequence)...)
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
			t.outputTally.Add(delta.Delta.ReasoningContent)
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

	// Handle text content — and a refusal, which is the model's writing as
	// well: the chat wire carries it as a field of its own beside a null
	// content, and it used to be dropped with the empty answer.
	text := delta.Delta.Content
	if delta.Delta.Refusal != "" {
		text += delta.Delta.Refusal
	}
	if text != "" && t.activeTool != nil {
		// Text after a tool call. A tool_use block cannot be paused to let text
		// through — its argument fragments may still be coming, and an Anthropic
		// block cannot be reopened once stopped — so the text waits behind the
		// tool blocks and goes out when they close. It used to be dropped: the
		// three branches below only knew a thinking block and a fresh start, and
		// with a tool block open none of them fired. Bounded like a tool's
		// buffered arguments.
		if t.pendingText.Len() <= 1<<20 {
			t.pendingText.WriteString(text)
		}
		t.outputTally.Add(text)
	} else if text != "" || (len(delta.Delta.Citations) > 0 && t.state == stateBlockActive && t.activeBlockType == "text") {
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
			if len(delta.Delta.Citations) > 0 {
				// A Messages upstream's cited sentence keeps its sources.
				events = append(events, contentBlockDeltaCited(t.blockIndex, text, delta.Delta.Citations))
			} else {
				events = append(events, contentBlockDelta(t.blockIndex, text))
			}
			t.outputTally.Add(text)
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

		stopReason := t.finishStopReason(*delta.FinishReason)
		// The upstream's own words for how the turn ended (a Messages upstream,
		// see OpenAIChunkChoice.StopReason): stop_sequence is not end_turn.
		if delta.StopReason != "" {
			stopReason = delta.StopReason
		}
		if chunk.Usage != nil {
			t.applyUsage(chunk.Usage, true)
			events = append(events, t.finishStream(stopReason, delta.StopSequence)...)
		} else {
			// Standard OpenAI stream_options.include_usage sends the real usage
			// in a trailing choices:[] chunk AFTER finish_reason. Defer
			// message_delta + message_stop until that chunk or [DONE] arrives so
			// Anthropic clients receive authoritative usage instead of estimates.
			t.pendingStopReason, t.pendingStopSequence = stopReason, delta.StopSequence
			t.state = stateFinishing
		}
	}

	return events
}

func (t *StreamTranslator) translateToolCallDelta(toolCalls []domain.OpenAIChunkToolCall) []domain.SSEEvent {
	var events []domain.SSEEvent

	for _, tc := range toolCalls {
		tool := t.tools[tc.Index]
		// A previously unseen ID for this index starts a new call; the first
		// delta of one carries it. Upstreams that repeat the ID on the argument
		// deltas that follow name the same call.
		if tc.ID != "" && (tool == nil || tool.id != tc.ID) {
			if t.tools == nil {
				t.tools = make(map[int]*toolStreamState)
			}
			tool = &toolStreamState{id: tc.ID}
			t.tools[tc.Index] = tool
			t.toolOrder = append(t.toolOrder, tool)
		}
		if tool == nil {
			continue // fragments before any header: nothing to attach them to
		}
		if tool.name == "" {
			tool.name = tc.Function.Name
		}
		// Open the block as soon as it is next in order and its name is known.
		events = append(events, t.openNextTool()...)

		// Arguments delta: streamed while the block is open, buffered until then.
		if tc.Function.Arguments != "" {
			if t.activeTool == tool {
				events = append(events, toolUseArgumentsDelta(tool.blockIndex, tc.Function.Arguments))
			} else if tool.args.Len() <= 1<<20 { // 1MB max per tool
				tool.args.WriteString(tc.Function.Arguments)
			}
			t.outputTally.Add(tc.Function.Arguments)
		}
	}

	return events
}

// openNextTool opens the block of the next call in order when it can: no tool
// block is open — an open tool_use block's fragments may still arrive, and
// Anthropic blocks cannot be reopened once stopped — and the call's name has
// arrived. The name goes on the content_block_start, so a header that came
// without one waits for the delta that brings it, its argument fragments
// buffering until then.
func (t *StreamTranslator) openNextTool() []domain.SSEEvent {
	if t.activeTool != nil || t.nextTool >= len(t.toolOrder) || t.toolOrder[t.nextTool].name == "" {
		return nil
	}
	return t.openToolBlock(t.toolOrder[t.nextTool])
}

// openToolBlock emits content_block_start for the call, marks its block open
// and flushes the argument fragments that buffered while it was not.
func (t *StreamTranslator) openToolBlock(tool *toolStreamState) []domain.SSEEvent {
	var events []domain.SSEEvent
	// Anthropic blocks never nest: a text or thinking block still open ends
	// here.
	if t.state == stateBlockActive && t.activeBlockType != "" {
		events = append(events, contentBlockStop(t.blockIndex))
		t.blockIndex++
		t.activeBlockType = ""
	}
	t.nextTool++
	tool.blockIndex = t.blockIndex
	t.activeTool = tool
	t.state = stateBlockActive
	events = append(events, toolUseBlockStart(tool.blockIndex, tool.id, tool.name))
	if args := tool.args.String(); args != "" {
		events = append(events, toolUseArgumentsDelta(tool.blockIndex, args))
		tool.args.Reset()
	}
	return events
}

// closeActiveToolBlock closes the open tool block and flushes the calls still
// waiting — block, buffered arguments, stop — in first-seen order — and then
// the text that arrived behind a tool block, as a text block of its own.
func (t *StreamTranslator) closeActiveToolBlock() []domain.SSEEvent {
	var events []domain.SSEEvent
	if t.activeTool != nil {
		events = append(events, contentBlockStop(t.activeTool.blockIndex))
		t.blockIndex++
		t.activeTool = nil
	}
	for t.nextTool < len(t.toolOrder) {
		tool := t.toolOrder[t.nextTool]
		events = append(events, t.openToolBlock(tool)...)
		events = append(events, contentBlockStop(tool.blockIndex))
		t.blockIndex++
		t.activeTool = nil
	}
	if len(t.toolOrder) > 0 {
		t.state = stateStarted
	}
	if t.pendingText.Len() > 0 {
		text := t.pendingText.String()
		t.pendingText.Reset()
		events = append(events,
			contentBlockStart(t.blockIndex),
			contentBlockDelta(t.blockIndex, text),
			contentBlockStop(t.blockIndex),
		)
		t.blockIndex++
		t.activeBlockType = ""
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
			if t.activeBlockType != "" {
				events = append(events, contentBlockStop(t.blockIndex))
				t.blockIndex++
				t.activeBlockType = ""
			}
			if t.activeTool != nil {
				events = append(events, t.closeActiveToolBlock()...)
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
		if t.activeBlockType != "" {
			events = append(events, contentBlockStop(t.blockIndex))
			t.blockIndex++
			t.activeBlockType = ""
		}
		if t.activeTool != nil {
			events = append(events, t.closeActiveToolBlock()...)
		}
		fallthrough
	case stateStarted:
		events = append(events, t.finishStream(t.finishStopReason(""), nil)...)
	case stateFinishing:
		events = append(events, t.finishStream(t.pendingStopReason, t.pendingStopSequence)...)
	case stateInit:
		events = append(events, buildMessageStart(t.messageID, t.requestedModel, domain.AnthropicUsage{}))
		events = append(events, messageDelta("end_turn", nil, domain.AnthropicUsage{}, false))
		events = append(events, messageStop())
		t.state = stateDone
	}

	t.state = stateDone
	return events
}
