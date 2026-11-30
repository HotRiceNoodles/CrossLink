package mcp

// Data-plane and permission-ledger scoping (audits #6 #7 #8 #17 #28).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/config"
	"github.com/crosslink/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// recordingTransport notes every forwarded method and answers a canned result.
type recordingTransport struct {
	methods []string
	result  any
}

func (tr *recordingTransport) Send(_ context.Context, req *JSONRPCRequest) (*JSONRPCResponse, error) {
	tr.methods = append(tr.methods, req.Method)
	res := tr.result
	if res == nil {
		res = map[string]any{"content": []any{}}
	}
	return &JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: res}, nil
}
func (tr *recordingTransport) Close() error               { return nil }
func (tr *recordingTransport) Ping(context.Context) error { return nil }

type scopeHarness struct {
	router *gin.Engine
	svc    *MCPService
	trans  map[string]*recordingTransport
}

// newScopeHarness wires the data-plane handler over recording transports and
// exposes three callers: an org-7 key, an org-less key and the platform config key.
func newScopeHarness(t *testing.T, cfg config.MCPConfig, perms map[int64][]MCPServerPermission, servers ...*MCPServer) *scopeHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	reg := NewRegistry()
	trans := map[string]*recordingTransport{}
	for _, srv := range servers {
		tr := &recordingTransport{}
		trans[srv.Name] = tr
		require.NoError(t, reg.Register(context.Background(), srv, tr))
	}
	svc := NewMCPService(nil, reg, cfg, nil)
	// Rules come from the harness only: every server gets an entry, so the
	// (nil) repository is never asked — an absent rule set is open access.
	for _, srv := range servers {
		rules := perms[srv.ID]
		if rules == nil {
			rules = []MCPServerPermission{}
		}
		svc.permCache.items[srv.ID] = &permCacheEntry{perms: rules, expiresAt: time.Now().Add(time.Minute)}
	}
	h := NewHandler(svc)

	teamID, orgID := int64(5), int64(7)
	tenantKey := &model.APIKey{ID: 42, TeamID: &teamID, OrgID: &orgID}
	orglessKey := &model.APIKey{ID: 43}
	as := func(key *model.APIKey, via string) gin.HandlerFunc {
		return func(c *gin.Context) {
			if key != nil {
				c.Set("api_key", key)
				c.Set("api_key_id", key.ID)
			}
			c.Set("auth_via", via)
			c.Next()
		}
	}
	r := gin.New()
	r.POST("/tenant/:server", as(tenantKey, "database"), h.HandleJSONRPC)
	r.GET("/tenant/:server/sse", as(tenantKey, "database"), h.HandleSSE)
	r.POST("/orgless/:server", as(orglessKey, "database"), h.HandleJSONRPC)
	r.POST("/root/:server", as(nil, "config"), h.HandleJSONRPC)
	return &scopeHarness{router: r, svc: svc, trans: trans}
}

func (hs *scopeHarness) call(t *testing.T, prefix, server, method, params string) *httptest.ResponseRecorder {
	t.Helper()
	if params == "" {
		params = "null"
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
	w := httptest.NewRecorder()
	hs.router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/"+prefix+"/"+server, strings.NewReader(body)))
	return w
}

var (
	org7, org8 = int64(7), int64(8)
	ownSrv     = &MCPServer{ID: 1, Name: "own", OrgID: &org7, Enabled: true}
	foreignSrv = &MCPServer{ID: 2, Name: "foreign", OrgID: &org8, Enabled: true}
	globalSrv  = &MCPServer{ID: 3, Name: "global", Enabled: true}
)

// Audit #7: any valid API key used to reach any tenant's server by name —
// the registry is global and ForwardRequest never compared the caller's org
// with the server's.
func TestMCPDataPlane_TenantScoped(t *testing.T) {
	t.Parallel()
	hs := newScopeHarness(t, config.MCPConfig{}, nil, ownSrv, foreignSrv, globalSrv)

	assert.Equal(t, http.StatusOK, hs.call(t, "tenant", "own", MethodToolsList, "").Code)
	assert.Equal(t, []string{MethodToolsList}, hs.trans["own"].methods)

	w := hs.call(t, "tenant", "foreign", MethodToolsList, "")
	assert.Equal(t, http.StatusBadGateway, w.Code, "another tenant's server must not answer")
	assert.Equal(t, `{"error":"upstream server error"}`, w.Body.String(), "no distinction from an unknown name")
	assert.Empty(t, hs.trans["foreign"].methods, "nothing may be forwarded to another tenant's server")

	// Platform-global servers stay reachable by every tenant.
	assert.Equal(t, http.StatusOK, hs.call(t, "tenant", "global", MethodToolsList, "").Code)

	// An org-less key reaches global servers only.
	assert.Equal(t, http.StatusOK, hs.call(t, "orgless", "global", MethodToolsList, "").Code)
	assert.Equal(t, http.StatusBadGateway, hs.call(t, "orgless", "own", MethodToolsList, "").Code)
	assert.Len(t, hs.trans["own"].methods, 1)

	// The config auth key is the platform's root credential.
	assert.Equal(t, http.StatusOK, hs.call(t, "root", "foreign", MethodToolsList, "").Code)
	assert.Equal(t, []string{MethodToolsList}, hs.trans["foreign"].methods)
}

// Audit #17: enabled=false left the server registered, so the switch did
// nothing on the data plane until the row was deleted.
func TestMCPServer_DisabledLeavesDataPlane(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, createTestTables(db))
	repo := NewMCPRepo(db, nil)

	on := &MCPServer{Name: "kept", TransportType: "http", Enabled: true, Status: 1, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	off := &MCPServer{Name: "off-at-boot", TransportType: "http", Enabled: true, Status: 1, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	require.NoError(t, repo.Create(context.Background(), on))
	require.NoError(t, repo.Create(context.Background(), off))
	// Disable through the same update path the admin API uses (a false bool is
	// never written on insert because of the column's gorm default).
	off.Enabled = false
	require.NoError(t, repo.Update(context.Background(), off))

	svc := NewMCPService(repo, NewRegistry(), config.MCPConfig{}, nil)
	require.NoError(t, svc.LoadFromDB(context.Background()))
	_, _, ok := svc.registry.Get("kept")
	assert.True(t, ok, "an enabled server is registered at boot")
	_, _, ok = svc.registry.Get("off-at-boot")
	assert.False(t, ok, "a server disabled in the database must not be registered at boot")

	require.NoError(t, svc.UpdateServer(context.Background(), on))
	_, _, ok = svc.registry.Get("kept")
	assert.True(t, ok)

	on.Enabled = false
	require.NoError(t, svc.UpdateServer(context.Background(), on))
	_, _, ok = svc.registry.Get("kept")
	assert.False(t, ok, "disabling a server must remove it from the data plane")

	on.Enabled = true
	require.NoError(t, svc.UpdateServer(context.Background(), on))
	_, _, ok = svc.registry.Get("kept")
	assert.True(t, ok, "re-enabling restores it")
}

// Audit #28: a disabled organization's keys kept working on the MCP surface.
func TestMCPAuth_DisabledOrganizationRefused(t *testing.T) {
	t.Parallel()
	type stubOrgs struct{ status int16 }
	orgs := map[int64]*stubOrgs{}
	checker := orgStatusFunc(func(_ context.Context, id int64) *model.Organization {
		if o, ok := orgs[id]; ok {
			return &model.Organization{ID: id, Status: o.status}
		}
		return nil
	})
	key := &model.APIKey{ID: 7, OrgID: &org7}
	serve := func() *httptest.ResponseRecorder {
		gin.SetMode(gin.TestMode)
		r := gin.New()
		r.Use(MCPAuth("cfg-key", &mockKeyValidator{key: key}, nil, nil, nil, checker))
		r.POST("/:server", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/own", nil)
		req.Header.Set("x-api-key", "tenant-key")
		r.ServeHTTP(w, req)
		return w
	}

	orgs[org7] = &stubOrgs{status: 1}
	assert.Equal(t, http.StatusOK, serve().Code)

	orgs[org7] = &stubOrgs{status: 0}
	w := serve()
	assert.Equal(t, http.StatusForbidden, w.Code, "a disabled organization's key must be refused")
	assert.Contains(t, w.Body.String(), "organization is disabled")
}

type orgStatusFunc func(context.Context, int64) *model.Organization

func (f orgStatusFunc) Get(ctx context.Context, id int64) *model.Organization { return f(ctx, id) }

// Audit #8: every JSON-RPC method was forwarded verbatim while permissions,
// guardrails and audit only looked at tools/call.
func TestMCPHandler_MethodPolicy(t *testing.T) {
	t.Parallel()

	t.Run("default surface is the tool protocol only", func(t *testing.T) {
		t.Parallel()
		hs := newScopeHarness(t, config.MCPConfig{}, nil, ownSrv)
		for _, m := range []string{MethodResourcesRead, MethodResourcesList, MethodPromptsGet, MethodPromptsList, MethodCompletion} {
			w := hs.call(t, "tenant", "own", m, `{"uri":"file:///etc/passwd"}`)
			assert.Equal(t, http.StatusForbidden, w.Code, "%s must not be proxied by default", m)
		}
		assert.Empty(t, hs.trans["own"].methods)
		for _, m := range []string{MethodPing, MethodToolsList, MethodInitialize, "notifications/initialized"} {
			assert.Equal(t, http.StatusOK, hs.call(t, "tenant", "own", m, "").Code, "%s stays on the default surface", m)
		}
		assert.Equal(t, []string{MethodPing, MethodToolsList, MethodInitialize, "notifications/initialized"}, hs.trans["own"].methods)
	})

	t.Run("SSE transport refuses the same way", func(t *testing.T) {
		t.Parallel()
		hs := newScopeHarness(t, config.MCPConfig{}, nil, ownSrv)
		w := httptest.NewRecorder()
		hs.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/tenant/own/sse?request="+url.QueryEscape(`{"jsonrpc":"2.0","id":1,"method":"resources/read"}`), nil))
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), "method not allowed")
		assert.Empty(t, hs.trans["own"].methods)
	})

	t.Run("an enabled method is authorized, guarded and logged", func(t *testing.T) {
		t.Parallel()
		cfg := config.MCPConfig{AllowedMethods: []string{MethodInitialize, MethodPing, MethodToolsList, MethodToolsCall, MethodResourcesRead}}
		// The key is restricted to the "lookup" tool: resources/read is not in
		// its allow list, so it is denied like any other call.
		restricted := map[int64][]MCPServerPermission{ownSrv.ID: {{
			ID: 1, ServerID: ownSrv.ID, PrincipalType: "key", PrincipalID: 42,
			AllowTools: datatypes.JSON(`["lookup"]`), DenyTools: datatypes.JSON(`[]`),
		}}}
		hs := newScopeHarness(t, cfg, restricted, ownSrv)
		assert.Equal(t, http.StatusForbidden, hs.call(t, "tenant", "own", MethodResourcesRead, `{"uri":"file:///x"}`).Code)
		assert.Empty(t, hs.trans["own"].methods)

		allowed := map[int64][]MCPServerPermission{ownSrv.ID: {{
			ID: 1, ServerID: ownSrv.ID, PrincipalType: "key", PrincipalID: 42,
			AllowTools: datatypes.JSON(`["lookup","resources/read"]`), DenyTools: datatypes.JSON(`[]`),
		}}}
		hs = newScopeHarness(t, cfg, allowed, ownSrv)
		assert.Equal(t, http.StatusOK, hs.call(t, "tenant", "own", MethodResourcesRead, `{"uri":"file:///x"}`).Code)
		assert.Equal(t, []string{MethodResourcesRead}, hs.trans["own"].methods)

		var logged []*MCPToolCallLog
		for len(hs.svc.logQueue) > 0 {
			logged = append(logged, <-hs.svc.logQueue)
		}
		require.Len(t, logged, 1, "the enabled method is audited")
		assert.Equal(t, MethodResourcesRead, logged[0].Method)
		assert.Equal(t, MethodResourcesRead, logged[0].ToolName)
	})
}

// Audit #6: the permission endpoints acted on any server id (and, for
// delete, on any permission id) without checking that the server belonged to
// the caller's org.
func TestMCPPermissions_TenantScoped(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, createTestTables(db))
	for _, stmt := range []string{
		// Mirror the production DDL (000038): created_at has a DB default.
		"DROP TABLE mcp_server_permissions",
		"CREATE TABLE mcp_server_permissions (id INTEGER PRIMARY KEY AUTOINCREMENT, server_id INTEGER NOT NULL, principal_type TEXT NOT NULL, principal_id INTEGER NOT NULL, allow_tools TEXT DEFAULT '[\"*\"]', deny_tools TEXT DEFAULT '[]', created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)",
		"CREATE TABLE api_keys (id INTEGER PRIMARY KEY, org_id INTEGER)",
		"INSERT INTO api_keys VALUES (101, 7), (801, 8)",
		"CREATE TABLE teams (id INTEGER PRIMARY KEY, org_id INTEGER)",
		"INSERT INTO teams VALUES (3, 7), (9, 8)",
		"CREATE TABLE roles (id INTEGER PRIMARY KEY, org_id INTEGER)",
	} {
		require.NoError(t, db.Exec(stmt).Error)
	}
	repo := NewMCPRepo(db, nil)
	own := &MCPServer{Name: "own", TransportType: "http", OrgID: &org7, Enabled: true, Status: 1, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	foreign := &MCPServer{Name: "foreign", TransportType: "http", OrgID: &org8, Enabled: true, Status: 1, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	require.NoError(t, repo.Create(context.Background(), own))
	require.NoError(t, repo.Create(context.Background(), foreign))
	foreignRule := &MCPServerPermission{ServerID: foreign.ID, PrincipalType: "key", PrincipalID: 801, AllowTools: datatypes.JSON(`["*"]`), DenyTools: datatypes.JSON(`[]`)}
	require.NoError(t, repo.CreatePermission(context.Background(), foreignRule))

	h := NewAdminHandler(NewMCPService(repo, NewRegistry(), config.MCPConfig{}, nil), nil)
	callerOrg := org7
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("org_id", callerOrg) })
	r.GET("/servers/:id/permissions", h.ListPermissions)
	r.POST("/servers/:id/permissions", h.CreatePermission)
	r.DELETE("/servers/:id/permissions/:pid", h.DeletePermission)

	call := func(method, path string, body any) *httptest.ResponseRecorder {
		var rd *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		} else {
			rd = bytes.NewReader(nil)
		}
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}
	ownID, foreignID := strconv.FormatInt(own.ID, 10), strconv.FormatInt(foreign.ID, 10)
	rules := func(serverID int64) int {
		perms, err := repo.ListPermissions(context.Background(), serverID)
		require.NoError(t, err)
		return len(perms)
	}

	assert.Equal(t, http.StatusNotFound, call(http.MethodGet, "/servers/"+foreignID+"/permissions", nil).Code,
		"another tenant's rules must not be readable")
	assert.Equal(t, http.StatusNotFound, call(http.MethodPost, "/servers/"+foreignID+"/permissions",
		map[string]any{"principal_type": "key", "principal_id": 101}).Code)
	assert.Equal(t, 1, rules(foreign.ID), "no rule may be added to another tenant's server")

	w := call(http.MethodPost, "/servers/"+ownID+"/permissions", map[string]any{"principal_type": "key", "principal_id": 801})
	assert.Equal(t, http.StatusNotFound, w.Code, "a rule for another tenant's key must be refused")
	assert.Equal(t, http.StatusNotFound, call(http.MethodPost, "/servers/"+ownID+"/permissions",
		map[string]any{"principal_type": "team", "principal_id": 9}).Code)
	assert.Zero(t, rules(own.ID))

	assert.Equal(t, http.StatusCreated, call(http.MethodPost, "/servers/"+ownID+"/permissions",
		map[string]any{"principal_type": "key", "principal_id": 101}).Code)
	assert.Equal(t, http.StatusCreated, call(http.MethodPost, "/servers/"+ownID+"/permissions",
		map[string]any{"principal_type": "team", "principal_id": 3}).Code)
	assert.Equal(t, 2, rules(own.ID))

	assert.Equal(t, http.StatusNotFound, call(http.MethodDelete,
		"/servers/"+foreignID+"/permissions/"+strconv.FormatInt(foreignRule.ID, 10), nil).Code,
		"another tenant's rule must not be deletable")
	assert.Equal(t, 1, rules(foreign.ID))
	// The path server id no longer decorates the delete: the rule's own server decides.
	assert.Equal(t, http.StatusNotFound, call(http.MethodDelete,
		"/servers/"+ownID+"/permissions/"+strconv.FormatInt(foreignRule.ID, 10), nil).Code,
		"a foreign rule stays foreign under an owned server id")
	assert.Equal(t, 1, rules(foreign.ID))

	ownRules, err := repo.ListPermissions(context.Background(), own.ID)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, call(http.MethodDelete, "/servers/"+ownID+"/permissions/"+strconv.FormatInt(ownRules[0].ID, 10), nil).Code)
	assert.Equal(t, 1, rules(own.ID))

	// The platform scope keeps full control.
	callerOrg = 0
	assert.Equal(t, http.StatusOK, call(http.MethodGet, "/servers/"+foreignID+"/permissions", nil).Code)
	assert.True(t, strings.Contains(call(http.MethodGet, "/servers/"+foreignID+"/permissions", nil).Body.String(), `"principal_id":801`))
}

// Audit #7, name probing: the permission check ran before the tenant check,
// so another tenant's server answered 403 when it had rules and 502 when it
// had none — enough to tell that a name exists.
func TestMCPDataPlane_ForeignServerWithRulesIsNotDistinguishable(t *testing.T) {
	t.Parallel()
	// A rule on the foreign server, for its own tenant's key.
	rules := map[int64][]MCPServerPermission{foreignSrv.ID: {{
		ID: 1, ServerID: foreignSrv.ID, PrincipalType: "key", PrincipalID: 77,
		AllowTools: datatypes.JSON(`["*"]`), DenyTools: datatypes.JSON(`[]`),
	}}}
	hs := newScopeHarness(t, config.MCPConfig{}, rules, ownSrv, foreignSrv, globalSrv)

	unknown := hs.call(t, "tenant", "no-such-server", MethodToolsCall, `{"name":"lookup"}`)
	foreign := hs.call(t, "tenant", "foreign", MethodToolsCall, `{"name":"lookup"}`)
	require.Equal(t, http.StatusBadGateway, unknown.Code)
	assert.Equal(t, unknown.Code, foreign.Code, "a foreign name must answer like an unknown one")
	assert.Equal(t, unknown.Body.String(), foreign.Body.String())
	assert.Empty(t, hs.trans["foreign"].methods)
}

// Audit #8: tools/list went through the permission rules for nobody. A
// principal that no rule names — whose tools/call is refused — must not read
// the tool inventory either; a rule that names it admits the listing whatever
// tools it restricts, since discovery is not usage.
func TestMCPHandler_ToolsListIsPermissionChecked(t *testing.T) {
	t.Parallel()
	rule := func(principalType string, principalID int64) map[int64][]MCPServerPermission {
		return map[int64][]MCPServerPermission{ownSrv.ID: {{
			ID: 1, ServerID: ownSrv.ID, PrincipalType: principalType, PrincipalID: principalID,
			AllowTools: datatypes.JSON(`["lookup"]`), DenyTools: datatypes.JSON(`[]`),
		}}}
	}
	for _, tc := range []struct {
		name  string
		rules map[int64][]MCPServerPermission
	}{
		{"no rules: open", nil},
		{"a rule for this key, restricted to one tool", rule("key", 42)},
		{"a rule for the key's team", rule("team", 5)},
	} {
		hs := newScopeHarness(t, config.MCPConfig{}, tc.rules, ownSrv)
		w := hs.call(t, "tenant", "own", MethodToolsList, "")
		assert.Equal(t, http.StatusOK, w.Code, "%s: %s", tc.name, w.Body.String())
		assert.Equal(t, []string{MethodToolsList}, hs.trans["own"].methods, tc.name)
	}

	hs := newScopeHarness(t, config.MCPConfig{}, rule("key", 77), ownSrv)
	w := hs.call(t, "tenant", "own", MethodToolsList, "")
	assert.Equal(t, http.StatusForbidden, w.Code, "a principal that no rule names may not list the tools")
	assert.Contains(t, w.Body.String(), "no matching permission rule")
	assert.Empty(t, hs.trans["own"].methods)

	// The SSE transport refuses the same request the same way.
	w = httptest.NewRecorder()
	hs.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/tenant/own/sse?request="+url.QueryEscape(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "permission denied")
	assert.Empty(t, hs.trans["own"].methods)
}
