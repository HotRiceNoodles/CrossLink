package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The playground's passthrough asked the upstream for the model the console
// typed — the mapping's name ("test-model"), not the model the mapping serves
// ("fake-model") — as the gateway's passthrough did. The upstream is now asked
// in its own name, and receives the console's bytes otherwise as they were.
func TestPlaygroundResponses_PassthroughAsksTheUpstreamForItsModel(t *testing.T) {
	t.Parallel()
	const withExtras = `{"model":"test-model", "input":"hi", "x_vendor":{"model":"inner","a":1.50}}`
	for _, tc := range []struct {
		name    string
		request string
		want    string
		answer  string
	}{
		{"non-stream", withExtras, strings.Replace(withExtras, `"test-model"`, `"fake-model"`, 1), pgRespObject},
		{"stream", `{"model":"test-model","input":"hi","stream":true}`, `{"model":"fake-model","input":"hi","stream":true}`, pgRespStream},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			up := &pgResponsesUpstream{pgCacheChatProvider: pgCacheChatProvider{pgStreamProvider{name: "fake"}}, body: tc.answer}
			h, db := newResponsesPlaygroundWith(t, up, pgRespExtra)
			c, w := responsesContext(t, tc.request)

			h.Responses(c)

			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			require.Equal(t, tc.want, string(up.got), "the model is the mapping's upstream model; every other byte is the console's")
			row := waitForPlaygroundRow(t, db)
			assert.Equal(t, "test-model", row.ModelRequested)
			assert.Equal(t, "fake-model", row.ModelUsed)
		})
	}
}

// The console's passthrough answer named the model the upstream served the
// request under ("fake-model") — as the gateway's did its clients — while the
// console's translated lane always answered in the model the console asked
// for. It now names that model too, and is otherwise the upstream's bytes.
func TestPlaygroundResponses_PassthroughAnswerNamesTheRequestedModel(t *testing.T) {
	t.Parallel()
	wantObject := strings.Replace(pgRespObject, `"model":"fake-model"`, `"model":"test-model"`, 1)
	wantStream := strings.Replace(pgRespStream, `"model":"fake-model"`, `"model":"test-model"`, 1)
	newUpstream := func(body string) *pgResponsesUpstream {
		return &pgResponsesUpstream{pgCacheChatProvider: pgCacheChatProvider{pgStreamProvider{name: "fake"}}, body: body}
	}

	t.Run("non-stream", func(t *testing.T) {
		t.Parallel()
		h, _ := newResponsesPlaygroundWith(t, newUpstream(pgRespObject), pgRespExtra)
		c, w := responsesContext(t, `{"model":"test-model","input":"hi"}`)

		h.Responses(c)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Equal(t, wantObject, w.Body.String(), "the model is the one the console asked for; every other byte is the upstream's")
	})
	t.Run("stream", func(t *testing.T) {
		t.Parallel()
		h, _ := newResponsesPlaygroundWith(t, newUpstream(pgRespStream), pgRespExtra)
		c, w := responsesContext(t, `{"model":"test-model","input":"hi","stream":true}`)

		h.Responses(c)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		// The console's own usage event and [DONE] follow the upstream's stream.
		assert.True(t, strings.HasPrefix(w.Body.String(), wantStream), "the upstream's stream with its model renamed; body=%s", w.Body.String())
	})
}

// Both lanes of the console answer in the model the console asked for.
func TestPlaygroundResponses_BothLanesAnswerInTheRequestedModel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		extra string
	}{
		{"passthrough", pgRespExtra},
		{"translated", `{"cache_read_multiplier":0.5}`},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			up := &pgResponsesUpstream{pgCacheChatProvider: pgCacheChatProvider{pgStreamProvider{name: "fake"}}, body: pgRespObject}
			h, _ := newResponsesPlaygroundWith(t, up, tc.extra)
			c, w := responsesContext(t, `{"model":"test-model","input":"hi"}`)

			h.Responses(c)

			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			var answer struct {
				Model string `json:"model"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &answer), "body=%s", w.Body.String())
			assert.Equal(t, "test-model", answer.Model)
		})
	}
}

// Under the guardrail, in either stream mode, the lines the console receives —
// passed through in window mode, held and released in strict mode — name the
// model the console asked for.
func TestPlaygroundResponses_NativeStreamUnderGuardrailNamesTheRequestedModel(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	const sse = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"native-fake","output":[]}}` + "\n\n" +
		"event: response.output_text.delta\ndata: " + `{"type":"response.output_text.delta","delta":"hel"}` + "\n\n" +
		"event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"native-fake","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}]}}` + "\n\n"
	for _, mode := range []string{"window", "strict"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			db, gs := pgRespGuardSetup(t, mode)
			p := &pgRespNativeProvider{name: "native", sse: sse}
			h := pgNativeHandler(t, db, gs, p)

			w := pgNativeRequest(t, h, true, nil)

			body := w.Body.String()
			assert.Equal(t, 2, strings.Count(body, `"model":"native-model"`), "created and completed; body=%s", body)
			assert.NotContains(t, body, "native-fake")
			assert.Contains(t, body, `"delta":"hel"`, "the delta is relayed")
		})
	}
}
