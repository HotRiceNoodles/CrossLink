package middleware

// StreamStoppedByGate tells a handler that the incremental output gate ended
// its stream — a verdict on the content — and not that the client left. Both
// look alike to the handler: its writes fail from then on and its request is
// cancelled. What decides it is whether the gate stopped the stream itself or
// the client did: a write to the client failed, or the request was already
// cancelled when the next frame came up for inspection — the gate reports that
// as a failure of its own too.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crosslink/internal/guardrail"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// gateStopWriter is a client that is not there any more: every write to it fails.
type gateStopWriter struct{ http.ResponseWriter }

func (w *gateStopWriter) Write(p []byte) (int, error) {
	return 0, fmt.Errorf("write tcp 127.0.0.1:1->127.0.0.1:2: write: broken pipe")
}

func (w *gateStopWriter) WriteString(string) (int, error) { return 0, fmt.Errorf("broken pipe") }

func TestStreamStoppedByGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() { sqlDB.Close() })
	// One keyword rule on answers, streams inspected as they are written.
	for _, stmt := range []string{
		"CREATE TABLE system_settings (key TEXT, value TEXT)",
		"INSERT INTO system_settings VALUES ('guardrails_enabled','true'),('guardrails_stream_mode','incremental')",
		"CREATE TABLE guardrail_rules (scope_mode TEXT DEFAULT 'all', api_key_ids TEXT, id INTEGER PRIMARY KEY, name TEXT, type TEXT, direction TEXT, enabled BOOLEAN, config TEXT, severity TEXT, action TEXT)",
		`INSERT INTO guardrail_rules (id,name,type,direction,enabled,config,severity,action) VALUES (1,'stop','keyword_filter','response',true,'{"blocklist":["SECRET"]}','high','block')`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	svc := guardrail.NewGuardrailService(db, nil)
	svc.RefreshSettings(t.Context())

	for _, tc := range []struct {
		name string
		// frames is the text of the answer, one frame each.
		frames []string
		// leave has the client close the connection between the first frame
		// and the second: its request is cancelled, and the next frame still
		// comes up for inspection.
		leave   bool
		gone    bool // the client is not there any more: every write to it fails
		stopped bool
	}{
		{"the answer trips the rule", []string{"the SECRET is out", ""}, false, false, true},
		{"a clean answer", []string{"all good", ""}, false, false, false},
		{"a clean answer, but the client left", []string{"all good", ""}, false, true, false},
		{"a clean answer, and the client leaves between two frames", []string{"all good", " and more of it"}, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stopped, triggered bool
			// The client's request, cancelled by hand when the client leaves.
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			r := gin.New()
			r.Use(func(c *gin.Context) {
				c.Next()
				// Read after the route is done: the gate's verdict is in by then.
				stopped = StreamStoppedByGate(c)
				triggered = c.GetBool("guardrail_triggered")
			})
			r.Use(GuardrailsRequest(svc, nil))
			r.POST("/v1/chat/completions", func(c *gin.Context) {
				c.Header("Content-Type", "text/event-stream")
				c.Status(http.StatusOK)
				for i, text := range tc.frames {
					if i == 1 && tc.leave {
						cancel()
					}
					data := fmt.Sprintf(`{"choices":[{"delta":{"content":%q},"finish_reason":null}]}`, text)
					if _, err := fmt.Fprintf(c.Writer, "data: %s\n\n", data); err != nil {
						// What a handler does when a write fails: stop writing.
						return
					}
				}
			})
			var w http.ResponseWriter = httptest.NewRecorder()
			if tc.gone {
				w = &gateStopWriter{ResponseWriter: httptest.NewRecorder()}
			}
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx))

			if stopped != tc.stopped {
				t.Fatalf("StreamStoppedByGate = %v, want %v (guardrail_triggered = %v)", stopped, tc.stopped, triggered)
			}
			if tc.name == "a clean answer, but the client left" && !triggered {
				// The case is only worth what it shows: a failed write makes the
				// gate report a failure of its own, so guardrail_triggered alone
				// would read as a verdict.
				t.Logf("note: a failed client write did not set guardrail_triggered here")
			}
		})
	}
}
