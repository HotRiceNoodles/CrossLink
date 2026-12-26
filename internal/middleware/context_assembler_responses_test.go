package middleware

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

// The Responses API has no messages field: its instructions are the system
// prompt and its input carries the turns. Assembled as if it were chat, the
// template went into a messages field the endpoint does not read — dropped by
// a translation, refused by a passthrough — and the client's prompt was sent
// on without it.
func TestContextAssembler_ResponsesInjectsInstructionsAndFewShot(t *testing.T) {
	tpl := &model.PromptTemplate{
		Name: "answer", SystemPrompt: "Answer briefly.", TargetFormat: "auto", Status: 1,
		FewShot: datatypes.JSON(`[{"role":"user","content":"What is 2+2?"},{"role":"assistant","content":"4"}]`),
	}
	reg, _ := setupAssemblerRegistry(t, tpl)

	t.Run("a string input becomes the turn after the examples", func(t *testing.T) {
		c, w := runAssembler(t, reg, "/v1/responses", gin.H{
			"x_context": gin.H{"template": "answer"},
			"model":     "gpt-5",
			"input":     "and 3+3?",
		})
		require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())

		bodyBytes := GetBodyBytes(c)
		reqBody, _ := io.ReadAll(c.Request.Body)
		assert.Equal(t, bodyBytes, reqBody, "BodyKey and c.Request.Body must match")
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(bodyBytes, &got))
		assert.NotContains(t, got, "x_context")
		assert.NotContains(t, got, "messages", "nothing of the chat shape goes to a Responses endpoint")
		assert.JSONEq(t, `"Answer briefly."`, string(got["instructions"]))
		assert.JSONEq(t, `[{"role":"user","content":"What is 2+2?"},{"role":"assistant","content":"4"},{"role":"user","content":"and 3+3?"}]`, string(got["input"]))
		assert.JSONEq(t, `"gpt-5"`, string(got["model"]))
	})

	t.Run("an array input keeps its items after the examples", func(t *testing.T) {
		c, w := runAssembler(t, reg, "/v1/responses", gin.H{
			"x_context": gin.H{"template": "answer"},
			"model":     "gpt-5",
			"input": []gin.H{
				{"role": "user", "content": []gin.H{{"type": "input_text", "text": "look"}, {"type": "input_image", "image_url": "data:image/png;base64,AAAA"}}},
			},
			"tools": []gin.H{{"type": "function", "name": "lookup", "parameters": gin.H{"type": "object"}}},
		})
		require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(GetBodyBytes(c), &got))
		assert.JSONEq(t, `"Answer briefly."`, string(got["instructions"]))
		// The items keep their parts — an image among them — and the tools
		// stay on the request as they were.
		assert.JSONEq(t, `[{"role":"user","content":"What is 2+2?"},{"role":"assistant","content":"4"},
			{"role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]`, string(got["input"]))
		assert.JSONEq(t, `[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`, string(got["tools"]))
	})
}

// Numbers are put back on the wire as the client wrote them. Decoded the
// plain way they came back as floats: an id above 2^53 lost its low digits,
// and 1e2 came back as 100.
func TestContextAssembler_NumbersSurviveReassembly(t *testing.T) {
	reg, _ := setupAssemblerRegistry(t, plain("sys", "Be brief.", `[]`))
	big := `{"order_id":9007199254740993,"quantity":1e2,"price":1.500,"tiny":1.0e-7}`
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		var body gin.H
		switch path {
		case "/v1/chat/completions":
			body = gin.H{"x_context": gin.H{"template": "sys"}, "metadata": json.RawMessage(big), "messages": []gin.H{{"role": "user", "content": "hi"}}}
		case "/v1/messages":
			body = gin.H{"x_context": gin.H{"template": "sys"}, "metadata": json.RawMessage(big), "max_tokens": 16, "messages": []gin.H{{"role": "user", "content": "hi"}}}
		default:
			body = gin.H{"x_context": gin.H{"template": "sys"}, "metadata": json.RawMessage(big), "input": "hi"}
		}
		c, w := runAssembler(t, reg, path, body)
		require.Equal(t, http.StatusOK, w.Code, "%s: body: %s", path, w.Body.String())
		out := string(GetBodyBytes(c))
		for _, literal := range []string{`"order_id":9007199254740993`, `"quantity":1e2`, `"price":1.500`, `"tiny":1.0e-7`} {
			assert.True(t, strings.Contains(out, literal), "%s: %s not kept as written: %s", path, literal, out)
		}
	}
}

func TestContextAssembler_ResponsesInstructionsConflict(t *testing.T) {
	reg, _ := setupAssemblerRegistry(t, plain("sys", "Be brief.", `[]`))
	for _, tc := range []struct {
		name         string
		instructions any
		status       int
	}{
		{"instructions given", "You are a pirate.", http.StatusBadRequest},
		{"instructions null", nil, http.StatusOK},
		{"instructions empty", "", http.StatusOK},
		{"instructions of another type", []any{"a"}, http.StatusBadRequest},
		{"no instructions field", "(absent)", http.StatusOK},
	} {
		body := gin.H{"x_context": gin.H{"template": "sys"}, "input": "hi"}
		if tc.instructions != "(absent)" {
			body["instructions"] = tc.instructions
		}
		c, w := runAssembler(t, reg, "/v1/responses", body)
		require.Equal(t, tc.status, w.Code, "%s: %s", tc.name, w.Body.String())
		if tc.status == http.StatusBadRequest {
			assert.Contains(t, w.Body.String(), "system_conflict")
			continue
		}
		var got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(GetBodyBytes(c), &got))
		assert.JSONEq(t, `"Be brief."`, string(got["instructions"]))
	}
}
