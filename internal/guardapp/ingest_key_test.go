package guardapp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/guardrail"
	"github.com/stretchr/testify/require"
	"gorm.io/datatypes"
)

func TestIngestUsesCredentialKeyScope(t *testing.T) {
	r, a, db := newTestAdminAPIWithIngest(t)
	admin := adminSession(t, r)
	require.NoError(t, db.Exec("INSERT INTO api_keys (id,name,key_hash,key_prefix,org_id) VALUES(11,'客服','fixture','prefix',1)").Error)
	post := func(path, token, body string, code int) string {
		t.Helper()
		w := doJSON(t, r, "POST", path, token, body)
		require.Equal(t, code, w.Code, w.Body.String())
		return w.Body.String()
	}
	// 按 Key 限定范围的规则直接写进库里：建规则的管理接口随护栏管理面搬到了商业
	// overlay，而这里测的是接入凭证与引擎对 Key 范围的处理。字段与管理接口为
	// 同一份请求写下的相同；写完通知服务重载——管理接口提交后做的也是这一步。
	org := int64(1)
	require.NoError(t, db.Create(&guardrail.GuardrailRule{
		Name: "客服", Type: "keyword_filter", Direction: "both", Enabled: true,
		Action: "block", Severity: "medium", ScopeMode: "api_keys", APIKeyIDs: []int64{11},
		Config: datatypes.JSON(`{"blocklist":["danger"]}`), OrgID: &org,
	}).Error)
	a.Guardrail.NotifyRulesChanged(context.Background())
	token := func(body string) string {
		var v struct{ Data CreatedToken }
		require.NoError(t, json.Unmarshal([]byte(post("/admin/api/guard/tokens", admin, body, 201)), &v))
		return v.Data.Token
	}
	bound := token(`{"name":"关联","api_key_id":11}`)
	plain := token(`{"name":"未关联"}`)
	body := `{"trace_id":"same","protocol":"generic","api_key_id":11,"content":"danger","metadata":{"api_key_id":"11"}}`
	require.Contains(t, post("/api/v1/detect", plain, body, 200), `"verdict":"allow"`)
	require.Contains(t, post("/api/v1/detect", bound, body, 200), `"verdict":"block"`)
	require.NoError(t, db.Exec("UPDATE api_keys SET status=0 WHERE id=11").Error)
	post("/api/v1/detect", bound, body, 403)
}
