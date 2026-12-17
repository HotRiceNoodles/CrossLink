package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crosslink/internal/debug/upstream"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

func newSignalsContext(t *testing.T, body []byte, withTap bool) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if withTap {
		UpstreamRequestIDTap()(c)
		tap := upstream.RequestIDTapFromContext(c.Request.Context())
		h := http.Header{}
		h.Set("X-Request-Id", "req_sig_1")
		tap.Capture(h)
	}
	if body != nil {
		c.Set(BodyKey, body)
	}
	return c
}

// The stamped id must match what the transport captured; the hash/depth must
// match LoopFingerprint over the buffered body.
func TestStampRequestSignals_FillsEmptyEntry(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hey"}]}`)
	c := newSignalsContext(t, body, true)

	entry := &service.UsageEntry{}
	StampRequestSignals(c, entry)

	if entry.UpstreamRequestID != "req_sig_1" {
		t.Fatalf("UpstreamRequestID = %q, want %q", entry.UpstreamRequestID, "req_sig_1")
	}
	want := service.LoopFingerprint(body)
	if entry.PromptHash != want.Hash || want.Hash == "" {
		t.Fatalf("PromptHash = %q, want %q", entry.PromptHash, want.Hash)
	}
	if entry.LoopDepth != want.Depth {
		t.Fatalf("LoopDepth = %d, want %d", entry.LoopDepth, want.Depth)
	}
}

func TestStampRequestSignals_PrefilledFieldsKept(t *testing.T) {
	t.Parallel()
	c := newSignalsContext(t, []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), true)

	entry := &service.UsageEntry{UpstreamRequestID: "submitter-set", PromptHash: "submitter-hash", LoopDepth: 7}
	StampRequestSignals(c, entry)

	if entry.UpstreamRequestID != "submitter-set" {
		t.Fatalf("UpstreamRequestID overwritten: %q", entry.UpstreamRequestID)
	}
	if entry.PromptHash != "submitter-hash" || entry.LoopDepth != 7 {
		t.Fatalf("loop signals overwritten: hash=%q depth=%d", entry.PromptHash, entry.LoopDepth)
	}
}

func TestStampRequestSignals_PartialPrefill(t *testing.T) {
	t.Parallel()
	c := newSignalsContext(t, []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`), true)

	// The submitter knows the request id but not the body signals: only the
	// empty fields get filled.
	entry := &service.UsageEntry{UpstreamRequestID: "submitter-set"}
	StampRequestSignals(c, entry)
	if entry.UpstreamRequestID != "submitter-set" {
		t.Fatalf("UpstreamRequestID overwritten: %q", entry.UpstreamRequestID)
	}
	if entry.PromptHash == "" {
		t.Fatal("PromptHash must still be filled when only the id was prefilled")
	}
}

func TestStampRequestSignals_NoTapNoBody(t *testing.T) {
	t.Parallel()
	// No tap (route without the middleware) and no buffered body: everything
	// stays zero — a missing upstream call must not fabricate an id, and a
	// missing body must not fabricate a hash.
	c := newSignalsContext(t, nil, false)
	entry := &service.UsageEntry{}
	StampRequestSignals(c, entry)
	if entry.UpstreamRequestID != "" || entry.PromptHash != "" || entry.LoopDepth != 0 {
		t.Fatalf("entry = %+v, want all zero signals", entry)
	}
}

func TestStampRequestSignals_NilEntrySafe(t *testing.T) {
	t.Parallel()
	c := newSignalsContext(t, nil, true)
	StampRequestSignals(c, nil) // must not panic
}
