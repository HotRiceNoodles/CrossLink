package admin

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/crosslink/internal/provider"
	"github.com/crosslink/internal/service"
)

// GET /admin/api/providers/health 带上主动探测（000141 设计 §5）的最近结果
// （新→旧，空数组不是 null）与探测设置；两个注入点都可为 nil —— 未接线时
// probes 为空、health_probe 是默认档（关、300 秒）。
func TestProviderCircuits_ProbesAndSettings(t *testing.T) {
	tracker := provider.NewHealthTracker()
	tracker.RecordPersistentFailure("bad-prov", "m1", "model", 30*time.Minute)

	h := newHealthTestHandler(t, tracker)
	store := service.NewMemoryProbeStore()
	_ = store.SaveProbe(context.Background(), service.ProbeResult{
		Provider: "old", Model: "m", Status: "error", LatencyMs: 5, At: 100,
		Error: "timeout",
	})
	_ = store.SaveProbe(context.Background(), service.ProbeResult{
		Provider: "fresh", Model: "glm-5", Status: "ok", LatencyMs: 123, At: 200,
	})
	h.SetProbeStore(store)
	h.SetProbeSettings(func() (bool, int) { return true, 60 })

	c, w := newTestContext(t, http.MethodGet, "/admin/api/providers/health", nil)
	setAdminContext(c, 1, 1, "admin")
	h.Circuits(c)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			Circuits    []map[string]any `json:"circuits"`
			Probes      []map[string]any `json:"probes"`
			HealthProbe struct {
				Enabled  bool `json:"enabled"`
				Interval int  `json:"interval"`
			} `json:"health_probe"`
		} `json:"data"`
	}
	decodeResponse(t, w, &resp)
	if len(resp.Data.Probes) != 2 {
		t.Fatalf("probes = %+v, want 2", resp.Data.Probes)
	}
	// Newest first.
	if resp.Data.Probes[0]["provider"] != "fresh" {
		t.Fatalf("probes not newest first: %+v", resp.Data.Probes)
	}
	if resp.Data.Probes[0]["status"] != "ok" || resp.Data.Probes[0]["latency_ms"] != float64(123) || resp.Data.Probes[0]["at"] != float64(200) {
		t.Fatalf("fresh probe row = %+v", resp.Data.Probes[0])
	}
	if resp.Data.Probes[1]["error"] != "timeout" {
		t.Fatalf("error probe row = %+v", resp.Data.Probes[1])
	}
	if !resp.Data.HealthProbe.Enabled || resp.Data.HealthProbe.Interval != 60 {
		t.Fatalf("health_probe = %+v", resp.Data.HealthProbe)
	}
	if len(resp.Data.Circuits) != 1 {
		t.Fatalf("circuits = %+v, want 1", resp.Data.Circuits)
	}
}

// Nil store / nil settings: the response still carries an empty probes array
// (never null) and the off-by-default settings shape.
func TestProviderCircuits_ProbesUnwired(t *testing.T) {
	h := newHealthTestHandler(t, provider.NewHealthTracker())
	c, w := newTestContext(t, http.MethodGet, "/admin/api/providers/health", nil)
	setAdminContext(c, 1, 1, "admin")
	h.Circuits(c)
	require := w.Code == http.StatusOK
	if !require {
		t.Fatalf("status = %d, body: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !containsStr(body, `"probes":[]`) {
		t.Fatalf("probes must serialize as [], body: %s", body)
	}
	if !containsStr(body, `"health_probe":{"enabled":false,"interval":300}`) {
		t.Fatalf("unwired health_probe must be the default shape, body: %s", body)
	}
}
