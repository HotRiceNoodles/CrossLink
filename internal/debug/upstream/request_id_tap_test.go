package upstream

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestRequestIDTap_HeaderPriority(t *testing.T) {
	t.Parallel()
	// The list order decides: the first non-empty header wins even when a
	// lower-priority one is also present.
	h := http.Header{}
	h.Set("X-Ms-Request-Id", "ms-id")
	h.Set("Request-Id", "plain-id")
	h.Set("X-Request-Id", "primary-id")

	tap := NewRequestIDTap()
	tap.Capture(h)
	if got := tap.ID(); got != "primary-id" {
		t.Fatalf("ID = %q, want the first non-empty header %q", got, "primary-id")
	}

	h2 := http.Header{}
	h2.Set("Apim-Request-Id", "apim-id")
	h2.Set("X-Amzn-Request-Id", "aws-id")
	tap2 := NewRequestIDTap()
	tap2.Capture(h2)
	if got := tap2.ID(); got != "aws-id" {
		t.Fatalf("ID = %q, want %q (X-Amzn-Request-Id ranks before Apim-Request-Id)", got, "aws-id")
	}
}

func TestRequestIDTap_WireCasingFound(t *testing.T) {
	t.Parallel()
	// Go's HTTP stack canonicalizes wire header names when parsing the
	// response, so Capture's Get lookups find any casing the upstream used —
	// provided the list itself is canonical (Get only canonicalizes the key
	// it looks up, never the map's keys).
	for _, name := range requestIDHeaders {
		if name != http.CanonicalHeaderKey(name) {
			t.Fatalf("capture-list header %q is not canonical: Get would never match it", name)
		}
	}
	tap := NewRequestIDTap()
	h := http.Header{}
	h.Set("x-request-id", "lower-wire") // Set canonicalizes, like the stack does
	tap.Capture(h)
	if got := tap.ID(); got != "lower-wire" {
		t.Fatalf("ID = %q, want %q", got, "lower-wire")
	}
}

func TestRequestIDTap_LastCaptureWins(t *testing.T) {
	t.Parallel()
	tap := NewRequestIDTap()
	h := http.Header{}
	h.Set("X-Request-Id", "first-attempt")
	tap.Capture(h)
	h.Set("X-Request-Id", "second-attempt")
	tap.Capture(h)
	if got := tap.ID(); got != "second-attempt" {
		t.Fatalf("ID = %q, want the last capture %q", got, "second-attempt")
	}
}

func TestRequestIDTap_NoHeaderKeepsPrevious(t *testing.T) {
	t.Parallel()
	tap := NewRequestIDTap()
	withID := http.Header{}
	withID.Set("X-Request-Id", "kept")
	tap.Capture(withID)

	empty := http.Header{}
	empty.Set("Server", "nginx") // recognized headers all absent
	tap.Capture(empty)
	if got := tap.ID(); got != "kept" {
		t.Fatalf("ID = %q, want the previous capture %q kept", got, "kept")
	}

	blank := http.Header{}
	blank.Set("X-Request-Id", "   ") // whitespace-only counts as absent
	tap.Capture(blank)
	if got := tap.ID(); got != "kept" {
		t.Fatalf("ID = %q, want %q (blank value must not overwrite)", got, "kept")
	}
}

func TestRequestIDTap_TruncatesTo128(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 200)
	tap := NewRequestIDTap()
	h := http.Header{}
	h.Set("X-Request-Id", long)
	tap.Capture(h)
	if got := tap.ID(); len(got) != MaxRequestIDLen || got != long[:MaxRequestIDLen] {
		t.Fatalf("ID length = %d, want %d (truncated prefix)", len(got), MaxRequestIDLen)
	}
}

func TestRequestIDTap_NilSafety(t *testing.T) {
	t.Parallel()
	var nilTap *RequestIDTap
	nilTap.Capture(http.Header{"X-Request-Id": []string{"x"}}) // must not panic
	if got := nilTap.ID(); got != "" {
		t.Fatalf("nil tap ID = %q, want empty", got)
	}
	nonNil := NewRequestIDTap()
	nonNil.Capture(nil) // nil header must not panic
	if got := nonNil.ID(); got != "" {
		t.Fatalf("ID after nil header = %q, want empty", got)
	}
}

func TestRequestIDTap_ContextRoundTrip(t *testing.T) {
	t.Parallel()
	if got := RequestIDTapFromContext(context.Background()); got != nil {
		t.Fatalf("context without tap = %v, want nil", got)
	}
	tap := NewRequestIDTap()
	ctx := WithRequestIDTap(context.Background(), tap)
	got := RequestIDTapFromContext(ctx)
	if got != tap {
		t.Fatalf("RequestIDTapFromContext = %p, want the installed tap %p", got, tap)
	}
}
