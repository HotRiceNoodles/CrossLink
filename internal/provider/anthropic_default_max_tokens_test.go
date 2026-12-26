package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
)

// The Anthropic wire requires an output limit, so a request that names none
// gets one: 4096, the highest limit every Anthropic model takes. A provider
// whose models answer longer can raise it with default_max_tokens; a request
// that states its own limit is never touched.
func TestAnthropicProvider_DefaultMaxTokens(t *testing.T) {
	t.Parallel()
	answer := `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"m","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`

	mtOf := func(t *testing.T, extraConfig string, req *domain.OpenAIRequest) int {
		t.Helper()
		var mu sync.Mutex
		var got int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				MaxTokens int `json:"max_tokens"`
			}
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			got = body.MaxTokens
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, answer)
		}))
		t.Cleanup(srv.Close)
		for _, stream := range []bool{false, true} {
			r := *req
			r.Stream = stream
			p, err := NewAnthropicProvider("anthropic", srv.URL, "k", []byte(extraConfig), 5*time.Second)
			if err != nil {
				t.Fatalf("NewAnthropicProvider: %v", err)
			}
			if stream {
				ch, err := p.StreamChat(context.Background(), &r, "k")
				if err != nil {
					t.Fatalf("StreamChat: %v", err)
				}
				for range ch {
				}
			} else if _, err := p.Chat(context.Background(), &r, "k"); err != nil {
				t.Fatalf("Chat: %v", err)
			}
			mu.Lock()
			if got == 0 {
				mu.Unlock()
				t.Fatalf("stream=%v: the upstream body carried no max_tokens", stream)
			}
			mu.Unlock()
		}
		mu.Lock()
		defer mu.Unlock()
		return got
	}
	msgs := []domain.OpenAIMessage{{Role: "user", Content: "hi"}}

	if got := mtOf(t, `{}`, &domain.OpenAIRequest{Messages: msgs}); got != 4096 {
		t.Errorf("no limit named, no default configured: max_tokens = %d, want the built-in 4096", got)
	}
	if got := mtOf(t, `{"default_max_tokens":16000}`, &domain.OpenAIRequest{Messages: msgs}); got != 16000 {
		t.Errorf("no limit named: max_tokens = %d, want the provider's default 16000", got)
	}
	sent, completion := 100, 200
	if got := mtOf(t, `{"default_max_tokens":16000}`, &domain.OpenAIRequest{Messages: msgs, MaxTokens: &sent}); got != 100 {
		t.Errorf("max_tokens named: max_tokens = %d, want the client's 100", got)
	}
	if got := mtOf(t, `{"default_max_tokens":16000}`, &domain.OpenAIRequest{Messages: msgs, MaxCompletionTokens: &completion}); got != 200 {
		t.Errorf("max_completion_tokens named: max_tokens = %d, want the client's 200", got)
	}
	if _, err := NewAnthropicProvider("anthropic", "http://up", "k", []byte(`{"default_max_tokens":-1}`), time.Second); err == nil {
		t.Errorf("a negative default_max_tokens was accepted")
	}
}

// The admin form seeds numbers into extra_config as quoted strings, and a bad
// value must fail the write: one that is stored anyway would keep the
// provider from being built at the next start.
func TestAnthropicProvider_DefaultMaxTokens_QuotedAndValidated(t *testing.T) {
	t.Parallel()
	p, err := NewAnthropicProvider("anthropic", "http://up", "k", []byte(`{"default_max_tokens":"512","sampling_policy":"pass"}`), time.Second)
	if err != nil || p.defaultMaxTokens != 512 || !p.samplingPassThrough {
		t.Errorf("a quoted default_max_tokens: provider = %+v, err = %v — the value is read and the other settings survive it", p, err)
	}
	if _, err := NewAnthropicProvider("anthropic", "http://up", "k", []byte(`{"default_max_tokens":12.5}`), time.Second); err == nil {
		t.Errorf("a fractional default_max_tokens was accepted")
	}
	for _, bad := range []string{`-1`, `"-1"`, `12.5`, `"abc"`, `true`} {
		if err := ValidateCommonExtraConfig("anthropic", []byte(`{"default_max_tokens":`+bad+`}`)); err == nil {
			t.Errorf("default_max_tokens %s passed the write-time validation", bad)
		}
	}
	for _, good := range []string{`0`, `16000`, `"16000"`, `"1e3"`, `null`} {
		if err := ValidateCommonExtraConfig("anthropic", []byte(`{"default_max_tokens":`+good+`}`)); err != nil {
			t.Errorf("default_max_tokens %s was refused: %v", good, err)
		}
	}
	// A provider that does not speak Anthropic is not asked about the field.
	if err := ValidateCommonExtraConfig("openai_compatible", []byte(`{"default_max_tokens":-1}`)); err != nil {
		t.Errorf("a non-Anthropic provider was refused over default_max_tokens: %v", err)
	}
}
