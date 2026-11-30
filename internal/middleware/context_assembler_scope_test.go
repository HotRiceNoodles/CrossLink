package middleware

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Audit #21: x_context.template named a template and the registry resolved
// it by name alone, so any API key could assemble its requests from another
// tenant's private system prompt.

func runAssemblerAs(t *testing.T, reg *service.TemplateRegistry, key *model.APIKey, template string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	bodyBytes, _ := json.Marshal(gin.H{
		"x_context": gin.H{"template": template},
		"model":     "m",
		"messages":  []gin.H{{"role": "user", "content": "hi"}},
	})
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(bodyBytes))
	c.Set(BodyKey, bodyBytes)
	if key != nil {
		c.Set("api_key", key)
	}
	ContextAssembler(reg, nil)(c)
	return c, w
}

func TestContextAssembler_TemplateScopedToCallerOrg(t *testing.T) {
	t.Parallel()
	org7, org8 := int64(7), int64(8)
	reg, _ := setupAssemblerRegistry(t,
		plain("global-tpl", "GLOBAL PROMPT", `[]`),
		func() *model.PromptTemplate {
			p := plain("seven-tpl", "TENANT SEVEN PROMPT", `[]`)
			p.OrgID = &org7
			return p
		}(),
	)
	// body runs the assembler and reports status, response body, assembled
	// request body and whether the template was applied.
	body := func(key *model.APIKey, template string) (int, string, string, bool) {
		c, w := runAssemblerAs(t, reg, key, template)
		_, used := c.Get("template_id")
		return w.Code, w.Body.String(), string(GetBodyBytes(c)), used
	}

	// The owning tenant assembles its own template.
	code, resp, assembled, used := body(&model.APIKey{OrgID: &org7}, "seven-tpl")
	assert.Equal(t, http.StatusOK, code, resp)
	assert.True(t, used)
	assert.Contains(t, assembled, "TENANT SEVEN PROMPT")

	// Another tenant naming it gets the same answer as for an unknown name.
	code, resp, assembled, used = body(&model.APIKey{OrgID: &org8}, "seven-tpl")
	assert.Equal(t, http.StatusNotFound, code)
	assert.False(t, used)
	assert.Contains(t, resp, "template_not_found")
	assert.NotContains(t, assembled, "TENANT SEVEN PROMPT")

	// An org-less key reaches platform-global templates only.
	code, _, _, used = body(&model.APIKey{}, "seven-tpl")
	assert.Equal(t, http.StatusNotFound, code)
	assert.False(t, used)
	code, _, assembled, used = body(&model.APIKey{}, "global-tpl")
	require.Equal(t, http.StatusOK, code)
	assert.True(t, used)
	assert.Contains(t, assembled, "GLOBAL PROMPT")

	// Every tenant may use a platform-global template.
	code, _, _, used = body(&model.APIKey{OrgID: &org8}, "global-tpl")
	assert.Equal(t, http.StatusOK, code)
	assert.True(t, used)

	// The config auth key (no API key in context) is the platform scope.
	code, _, _, used = body(nil, "seven-tpl")
	assert.Equal(t, http.StatusOK, code)
	assert.True(t, used)
}
