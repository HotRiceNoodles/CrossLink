package admin

// Audit #2: the debug detail API must never return credential headers, even
// when a ring-buffer entry carries one — e.g. captured before the collector's
// redaction covered that header name (Azure sends its key as `Api-Key`, not
// `X-Api-Key`). The capture-side redaction is the primary control; this output
// side pass is the backstop.

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/crosslink/internal/debug"
	"github.com/crosslink/internal/debug/upstream"
)

func TestDebugGet_RedactsCredentialHeadersOnOutput(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	poisoned := http.Header{}
	poisoned.Set("Authorization", "Bearer platform-key")
	poisoned.Set("Api-Key", "azure-upstream-key")
	poisoned.Set("Content-Type", "application/json")
	upstreamResp := http.Header{}
	upstreamResp.Set("Set-Cookie", "session=secret")
	upstreamResp.Set("X-Custom", "visible")

	store := debug.NewStore(10, 1024*1024)
	store.Add(&debug.Entry{
		Path:          "/v1/chat/completions",
		ReqHeaders:    poisoned,
		UpstreamCalls: []upstream.UpstreamCall{{ReqHeaders: poisoned.Clone(), RespHeaders: upstreamResp}},
	})

	h := NewDebugHandler(store, nil, nil, 0, nil)
	c, w := newTestContext(t, http.MethodGet, "/admin/api/debug/entries/1", nil)
	setPathParams(c, gin.Params{{Key: "seq", Value: "1"}})
	h.Get(c)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp struct {
		Data debugEntryDetail `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	detail := resp.Data
	require.Len(t, detail.UpstreamCalls, 1)

	for name, headers := range map[string]map[string][]string{
		"entry.req_headers":     detail.ReqHeaders,
		"entry.resp_headers":    detail.RespHeaders,
		"upstream.req_headers":  detail.UpstreamCalls[0].ReqHeaders,
		"upstream.resp_headers": detail.UpstreamCalls[0].RespHeaders,
	} {
		for _, credential := range []string{"Authorization", "Api-Key", "Set-Cookie"} {
			_, present := headers[credential]
			assert.False(t, present, "%s must not carry %s", name, credential)
		}
		for _, values := range headers {
			assert.NotContains(t, values, "azure-upstream-key")
			assert.NotContains(t, values, "Bearer platform-key")
		}
	}
	// Non-credential headers survive.
	assert.Equal(t, "application/json", detail.ReqHeaders["Content-Type"][0])
	assert.Equal(t, "visible", detail.UpstreamCalls[0].RespHeaders["X-Custom"][0])
	// The stored entry is untouched — the output pass redacts a copy.
	assert.Equal(t, "azure-upstream-key", store.Get(1).ReqHeaders.Get("Api-Key"))
}
