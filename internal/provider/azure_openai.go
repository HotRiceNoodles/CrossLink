package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
)

type AzureOpenAIProvider struct {
	name         string
	endpoint     string
	deployName   string
	apiVersion   string
	httpClient   *http.Client
	streamClient *http.Client
}

type azureExtraConfig struct {
	DeploymentName string `json:"deployment_name"`
	APIVersion     string `json:"api_version"`
}

func NewAzureOpenAIProvider(name, baseURL, apiKey string, extraConfig []byte, timeout time.Duration) (*AzureOpenAIProvider, error) {
	p := &AzureOpenAIProvider{
		name:         name,
		endpoint:     strings.TrimRight(baseURL, "/"),
		apiVersion:   "2024-02-15-preview",
		httpClient:   newDefaultClient(timeout),
		streamClient: newStreamClient(),
	}

	if len(extraConfig) > 0 {
		var cfg azureExtraConfig
		if err := json.Unmarshal(extraConfig, &cfg); err == nil {
			if cfg.DeploymentName != "" {
				p.deployName = cfg.DeploymentName
			}
			if cfg.APIVersion != "" {
				p.apiVersion = cfg.APIVersion
			}
		}
	}

	if p.deployName == "" {
		return nil, fmt.Errorf("azure_openai: deployment_name is required in extra_config")
	}

	return p, nil
}

func (p *AzureOpenAIProvider) Name() string { return p.name }

func (p *AzureOpenAIProvider) buildURL() string {
	return fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
		p.endpoint, p.deployName, p.apiVersion)
}

func (p *AzureOpenAIProvider) embeddingsURL() string {
	return fmt.Sprintf("%s/openai/deployments/%s/embeddings?api-version=%s",
		p.endpoint, p.deployName, p.apiVersion)
}

func (p *AzureOpenAIProvider) Embeddings(ctx context.Context, req *domain.EmbeddingsRequest, apiKey string) (*domain.EmbeddingsResponse, error) {
	key := apiKey
	if key == "" {
		return nil, fmt.Errorf("azure_openai: api_key is required")
	}

	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.embeddingsURL(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("api-key", key)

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

func (p *AzureOpenAIProvider) Chat(ctx context.Context, req *domain.OpenAIRequest, apiKey string) (*domain.OpenAIResponse, error) {
	key := apiKey
	if key == "" {
		return nil, fmt.Errorf("azure_openai: api_key is required")
	}

	// Shared envelope-aware serialization: an openai-inbound request's raw
	// carry (unmodeled fields) reaches the Azure wire like any other
	// openai-protocol upstream.
	body := marshalChatBodyWithExtensions(ctx, p.name, req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.buildURL(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("api-key", key)

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, parseProviderError(resp)
	}

	var openaiResp domain.OpenAIResponse
	// U-35: bounded decode — embeddings above already used LimitReader; the
	// chat path must not read an unbounded upstream body into memory.
	if err := decodeResponse(resp, &openaiResp, maxResponseRead, "chat response"); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	return &openaiResp, nil
}

func (p *AzureOpenAIProvider) StreamChat(ctx context.Context, req *domain.OpenAIRequest, apiKey string) (<-chan domain.SSEChunk, error) {
	key := apiKey
	if key == "" {
		return nil, fmt.Errorf("azure_openai: api_key is required")
	}

	reqCopy := *req
	reqCopy.Stream = true
	body := marshalChatBodyWithExtensions(ctx, p.name, &reqCopy)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.buildURL(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("api-key", key)

	resp, err := p.streamClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		err := parseProviderError(resp)
		resp.Body.Close()
		return nil, err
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

func init() {
	RegisterAdapter("azure_openai", func(p *model.Provider, timeout time.Duration) (Provider, error) {
		return NewAzureOpenAIProvider(p.Name, p.BaseURL, p.APIKey, p.ExtraConfig, timeout)
	}, &AdapterMeta{
		DisplayName:    "Azure OpenAI",
		Description:    "Microsoft Azure OpenAI Service",
		AdapterVersion: "1",
		NeedsBaseURL:   true,
		NeedsAPIKey:    true,
		Capabilities:   []string{"chat", "stream", "embeddings"},
		ExtraFields: []AdapterField{
			{Name: "deployment_name", Type: "text", Required: true, Label: "Deployment Name", Placeholder: "my-gpt4-deployment"},
			{Name: "api_version", Type: "text", Label: "API Version", DefaultValue: "2024-02-15-preview"},
			{Name: "record", Label: "录制响应（Mock 回放）", Type: "switch", DefaultValue: "false"},
		},
	})
}
