package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The task id of a submitted video must survive the decode of the upstream answer. An empty one
// turned every later status query into GET /videos/ (mock upstream: 401 such queries in two
// minutes), so the task never completed and was never billed.
func TestOpenAICompatible_SubmitVideoTaskKeepsTheUpstreamTaskID(t *testing.T) {
	for name, tc := range map[string]struct {
		answer string
		want   string
	}{
		"OpenAI Videos format": {`{"id":"video_abc123","object":"video","status":"queued"}`, "video_abc123"},
		"task_id style":        {`{"task_id":"minimax-0001","status":"queued"}`, "minimax-0001"},
		"both, task_id wins":   {`{"id":"ignored","task_id":"kept","status":"queued"}`, "kept"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/videos", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.answer))
			}))
			defer server.Close()

			p := NewOpenAICompatible("test", server.URL, 10*time.Second)
			task, err := p.SubmitVideoTask(context.Background(), &domain.VideoRequest{Model: "sora-2", Prompt: "a cat"}, "test-key")
			require.NoError(t, err)
			assert.Equal(t, tc.want, task.TaskID)
			assert.Equal(t, "pending", task.Status)
		})
	}
}

// The status query must address the upstream task by the id the upstream handed out.
func TestOpenAICompatible_GetVideoTaskStatusQueriesTheUpstreamID(t *testing.T) {
	var asked string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"video_abc123","object":"video","status":"completed","seconds":"4"}`))
	}))
	defer server.Close()

	p := NewOpenAICompatible("test", server.URL, 10*time.Second)
	task, err := p.GetVideoTaskStatus(context.Background(), "video_abc123", "test-key")
	require.NoError(t, err)
	assert.Equal(t, "/videos/video_abc123", asked)
	assert.Equal(t, "completed", task.Status)
}
