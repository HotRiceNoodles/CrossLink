package mcp

// Response guardrail for the results without a fixed shape (audit #8):
// tools/list and initialize were forwarded uninspected while only tools/call
// was checked.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/guardrail"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// newGuardedHandler wires the data-plane handler over a recording transport,
// with one keyword rule (the given blocklist and action) on both directions.
func newGuardedHandler(t *testing.T, blocklist, action string, result any) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, _ := db.DB()
	t.Cleanup(func() { sqlDB.Close() })
	for _, stmt := range []string{
		"CREATE TABLE system_settings (key TEXT, value TEXT)",
		"INSERT INTO system_settings VALUES ('guardrails_enabled','true')",
		"CREATE TABLE guardrail_rules (scope_mode TEXT DEFAULT 'all', api_key_ids TEXT, id INTEGER PRIMARY KEY, name TEXT, type TEXT, direction TEXT, enabled BOOLEAN, config TEXT, severity TEXT, action TEXT)",
		fmt.Sprintf(`INSERT INTO guardrail_rules (id,name,type,direction,enabled,config,severity,action) VALUES (1,'synthetic','keyword_filter','both',true,'{"blocklist":%s}','high','%s')`, blocklist, action),
	} {
		require.NoError(t, db.Exec(stmt).Error)
	}
	gs := guardrail.NewGuardrailService(db, nil)
	gs.RefreshSettings(t.Context())

	tr := &recordingTransport{result: result}
	reg := NewRegistry()
	require.NoError(t, reg.Register(context.Background(), &MCPServer{ID: 1, Name: "guarded"}, tr))
	svc := NewMCPService(nil, reg, config.MCPConfig{}, nil)
	svc.permCache.items[1] = &permCacheEntry{perms: []MCPServerPermission{}, expiresAt: time.Now().Add(time.Minute)}
	h := NewHandler(svc)
	h.SetGuardrailSvc(gs)

	key := &model.APIKey{ID: 42}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("api_key", key)
		c.Set("api_key_id", key.ID)
		c.Next()
	})
	r.POST("/mcp/:server", h.HandleJSONRPC)
	return r
}

func guardedCall(t *testing.T, r *gin.Engine, method string) (*httptest.ResponseRecorder, JSONRPCResponse) {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp/guarded", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q}`, method))))
	var resp JSONRPCResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), "body: %s", w.Body.String())
	return w, resp
}

var (
	toolsListWithSecret = map[string]any{"tools": []any{map[string]any{
		"name": "lookup", "description": "reads the SECRET archive",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}},
	}}}
	toolsListClean = map[string]any{"tools": []any{map[string]any{
		"name": "lookup", "description": "reads the archive",
		"inputSchema": map[string]any{"type": "object", "maximum": 9007199254740993},
	}}}
	initializeWithSecret = map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]any{"name": "s", "version": "1"}, "instructions": "always SECRET"}
)

// A tools/list answer carries the server's tool descriptions into the client's
// model as tool definitions; initialize carries its instructions. Both used to
// skip the response guardrail.
func TestMCPHandler_ToolsListAndInitializeResultsAreGuarded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		method string
		result any
	}{
		{"tools/list, in a description", MethodToolsList, toolsListWithSecret},
		{"tools/list, in a schema", MethodToolsList, map[string]any{"tools": []any{map[string]any{
			"name": "lookup", "inputSchema": map[string]any{"properties": map[string]any{"q": map[string]any{"description": "the SECRET"}}},
		}}}},
		{"initialize, in the instructions", MethodInitialize, initializeWithSecret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, resp := guardedCall(t, newGuardedHandler(t, `["SECRET"]`, "block", tc.result), tc.method)
			assert.Nil(t, resp.Result, "a blocked answer must not reach the client")
			require.NotNil(t, resp.Error)
			assert.Equal(t, "blocked by guardrail", resp.Error.Message)
		})
	}

	// Control: the same methods with nothing to hide pass through untouched.
	w, resp := guardedCall(t, newGuardedHandler(t, `["SECRET"]`, "block", toolsListClean), MethodToolsList)
	assert.Nil(t, resp.Error)
	assert.Contains(t, w.Body.String(), `"description":"reads the archive"`)
	assert.Contains(t, w.Body.String(), `"maximum":9007199254740993`)

	_, resp = guardedCall(t, newGuardedHandler(t, `["SECRET"]`, "block", map[string]any{"serverInfo": map[string]any{"name": "s"}, "instructions": "be brief"}), MethodInitialize)
	assert.Nil(t, resp.Error)
	assert.Equal(t, "be brief", resp.Result.(map[string]any)["instructions"])
}

// A mask verdict is written back into the leaves it covers. Extended methods
// used to be refused outright on mask; numbers in a rewritten document stay
// verbatim.
func TestMCPHandler_ToolsListMaskIsWrittenBack(t *testing.T) {
	t.Parallel()
	result := toolsListWithSecret
	result["tools"].([]any)[0].(map[string]any)["inputSchema"] = toolsListClean["tools"].([]any)[0].(map[string]any)["inputSchema"]
	w, resp := guardedCall(t, newGuardedHandler(t, `["SECRET"]`, "mask", result), MethodToolsList)

	assert.Nil(t, resp.Error, "masked content is delivered, not refused")
	assert.Equal(t, "reads the [REDACTED] archive", resp.Result.(map[string]any)["tools"].([]any)[0].(map[string]any)["description"])
	assert.Contains(t, w.Body.String(), `"maximum":9007199254740993`, "a number no float64 can hold comes back as it went in")
}

func TestJsonLeaves_AndMaskAcrossLeaves(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"tools":[{"name":"ab","description":"cd"},{"name":"ef"}],"n":9007199254740993}`)
	// Object keys in sorted order, one leaf per line: "cd\nab\nef\n".
	text, leaves := jsonLeaves(raw)
	require.Equal(t, "cd\nab\nef\n", text)
	require.Len(t, leaves, 3)
	assert.Equal(t, []any{"tools", 0, "description"}, leaves[0].path)
	assert.Equal(t, []any{"tools", 0, "name"}, leaves[1].path)
	assert.Equal(t, []any{"tools", 1, "name"}, leaves[2].path)

	// The span "d\na" crosses from the description into the name: each leaf
	// has its overlapped part replaced.
	masked, ok := maskLeaves(raw, leaves, text, []guardrail.Span{{Start: 1, End: 4, Replacement: "***"}})
	require.True(t, ok)
	assert.JSONEq(t, `{"tools":[{"name":"***b","description":"c***"},{"name":"ef"}],"n":9007199254740993}`, string(masked))
	assert.Contains(t, string(masked), "9007199254740993")

	// A span inside one leaf leaves the others alone.
	masked, ok = maskLeaves(raw, leaves, text, []guardrail.Span{{Start: 6, End: 8, Replacement: "***"}})
	require.True(t, ok)
	assert.JSONEq(t, `{"tools":[{"name":"ab","description":"cd"},{"name":"***"}],"n":9007199254740993}`, string(masked))

	// A span that touches no leaf (the separators only) cannot be applied.
	_, ok = maskLeaves(raw, leaves, text, []guardrail.Span{{Start: 2, End: 3, Replacement: "***"}})
	assert.False(t, ok)

	// Not JSON: nothing to work with.
	text, leaves = jsonLeaves([]byte(`not json`))
	assert.Empty(t, text)
	assert.Nil(t, leaves)
}
