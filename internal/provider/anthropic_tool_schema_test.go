package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tool declared without parameters — most tools — reaches a Messages API
// upstream with "input_schema": null, which the API refuses: the request
// fails with a 400 although nothing is wrong with it. Read off the wire the
// real adapter writes.
func TestAnthropicProvider_ToolWithoutParametersGoesOutWithAnEmptySchema(t *testing.T) {
	t.Parallel()

	var sent []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"m","stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":4}}`)
	}))
	t.Cleanup(srv.Close)
	p, err := NewAnthropicProvider("an", srv.URL, "k", []byte(`{"api_version":"2023-06-01"}`), 5*time.Second)
	require.NoError(t, err)

	withSchema := `{"type":"object","properties":{"city":{"type":"string"}}}`
	req := &domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{{Role: "user", Content: "what time is it?"}}}
	req.Tools = []domain.OpenAITool{
		{Type: "function", Function: domain.OpenAIFunctionDef{Name: "get_time", Description: "tells the time"}},
		{Type: "function", Function: domain.OpenAIFunctionDef{Name: "weather", Parameters: json.RawMessage(withSchema)}},
	}
	_, err = p.Chat(context.Background(), req, "k")
	require.NoError(t, err)

	var wire struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"input_schema"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(sent, &wire))
	require.Len(t, wire.Tools, 2)
	assert.Equal(t, "get_time", wire.Tools[0].Name)
	assert.JSONEq(t, `{"type":"object","properties":{}}`, string(wire.Tools[0].InputSchema),
		"no parameters is an empty schema, not null")
	assert.JSONEq(t, withSchema, string(wire.Tools[1].InputSchema))
	assert.NotContains(t, string(sent), `"input_schema":null`)
}
