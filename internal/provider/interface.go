package provider

import (
	"context"
	"io"
	"net/http"
	"net/url"

	"github.com/crosslink/internal/domain"
)

type Provider interface {
	Chat(ctx context.Context, req *domain.OpenAIRequest, apiKey string) (*domain.OpenAIResponse, error)
	StreamChat(ctx context.Context, req *domain.OpenAIRequest, apiKey string) (<-chan domain.SSEChunk, error)
	Name() string
}

type EmbeddingsProvider interface {
	Provider
	Embeddings(ctx context.Context, req *domain.EmbeddingsRequest, apiKey string) (*domain.EmbeddingsResponse, error)
}

type ImageProvider interface {
	Provider
	GenerateImage(ctx context.Context, req *domain.ImageRequest, apiKey string) (*domain.ImageResponse, error)
}

// ImageEditorProvider serves /v1/images/edits (图片方案 P2, design §4.1 评审
// F1). OPTIONAL and deliberately separate from ImageProvider: adding the
// method there would break every existing implementation at once. Type-asserted
// at the dispatch site (same pattern as ResponsesProvider) — adapters whose
// upstream has no edit API simply don't serve the endpoint, and the handler
// rejects with a clear error naming the requirement.
type ImageEditorProvider interface {
	Provider
	EditImage(ctx context.Context, req *domain.ImageEditRequest, apiKey string) (*domain.ImageResponse, error)
}

type VideoProvider interface {
	Provider
	SubmitVideoTask(ctx context.Context, req *domain.VideoRequest, apiKey string) (*domain.VideoTask, error)
	GetVideoTaskStatus(ctx context.Context, taskID string, apiKey string) (*domain.VideoTask, error)
}

type AudioProvider interface {
	Provider
	CreateSpeech(ctx context.Context, req *domain.SpeechRequest, apiKey string) (io.ReadCloser, string, error)
	Transcribe(ctx context.Context, req *domain.TranscriptionRequest, apiKey string) (*domain.TranscriptionResponse, error)
	Translate(ctx context.Context, req *domain.TranscriptionRequest, apiKey string) (*domain.TranscriptionResponse, error)
}

type BatchProvider interface {
	Provider
	CreateBatch(ctx context.Context, req *domain.BatchRequest, apiKey string) (*domain.BatchResponse, error)
	GetBatch(ctx context.Context, batchID string, apiKey string) (*domain.BatchResponse, error)
	ListBatches(ctx context.Context, params url.Values, apiKey string) (*domain.BatchListResponse, error)
	CancelBatch(ctx context.Context, batchID string, apiKey string) (*domain.BatchResponse, error)
}

// ResponsesProvider serves the OpenAI Responses API (/v1/responses) via raw
// upstream passthrough (3A). Responses returns the upstream's raw HTTP body
// (non-streaming JSON or streaming SSE bytes) and its status code; the handler
// copies bytes through without deserializing, so no unknown fields are lost.
// A provider declares support via the model-level ExtraConfig flag
// "supports_responses": true (the interface alone does not imply upstream
// support — openai_compatible is a generic adapter).
type ResponsesProvider interface {
	Provider
	Responses(ctx context.Context, rawBody []byte, apiKey string) (io.ReadCloser, int, error)
}

// ResponsesHeaderProvider is ResponsesProvider for adapters that can also
// hand back the upstream's response header. The gateway reads Retry-After
// and x-should-retry off it when the upstream refuses, as it does on every
// other route; an adapter without it still works (the hints are just absent).
type ResponsesHeaderProvider interface {
	ResponsesWithHeader(ctx context.Context, rawBody []byte, apiKey string) (io.ReadCloser, int, http.Header, error)
}

// ModelsLister is implemented by adapters that can enumerate upstream models
// (e.g. OpenAI-compatible GET /v1/models). Adapters whose upstream exposes no
// such endpoint (Anthropic, Azure OpenAI via deployment) do NOT implement this;
// callers fall back to a connectivity-only probe and manual model entry.
type ModelsLister interface {
	Provider
	ListUpstreamModels(ctx context.Context, apiKey string) ([]UpstreamModel, error)
}

// PathModelsLister is the path-parameterized form of ModelsLister used by the
// circuit prober: upstreams expose the model list at different paths
// (/v1/models vs /models vs a private health route), so the probe path is a
// deployment decision, not an adapter constant.
type PathModelsLister interface {
	Provider
	ListUpstreamModelsAtPath(ctx context.Context, apiKey, path string) ([]UpstreamModel, error)
}

// UpstreamModel is a single entry returned by an adapter's ListUpstreamModels.
type UpstreamModel struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by,omitempty"`
}
