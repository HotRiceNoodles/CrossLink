package guardapp

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// 审计 #9：分片缓冲此前没有字节上限，一个 trace 可以无界占用进程内存；
// TTL 随每次追加顺延，与"TTL 是硬上限"的设计不符；分片接口沿用整段提交
// 的 10 MiB body 上限。与同文件组一致：顺序执行（store 是进程内状态）。

func streamItems(t *testing.T, a *App) int {
	t.Helper()
	a.Streams.mu.Lock()
	defer a.Streams.mu.Unlock()
	return len(a.Streams.items)
}

// 路径 4a：单流超出字节上限——超限的那片 413，已缓冲部分被终检，条目作废，
// 计入 ingest_dropped_total；缓冲不随写入量滞留。
func TestStreamOverflowFinalizesBufferedText(t *testing.T) {
	r, a, tok, db := newStreamTest(t, 100)
	a.Streams.maxBytes = 256 << 10 // 压缩上限（默认 2 MiB 只适生产）
	dropped := testutil.ToFloat64(ingestDroppedTotal)

	// 4 片 × 64 KiB 正好到上限；其中一片带关键词。
	chunk := strings.Repeat("a", 64<<10)
	for i := int64(1); i <= 4; i++ {
		text := chunk
		if i == 4 {
			text = "forbidden-token " + text[:len(text)-len("forbidden-token ")]
		}
		if w := doJSON(t, r, http.MethodPost, "/api/v1/traces/over-1/stream", tok,
			streamChunkBody("chunk", i, "content", text)); w.Code != http.StatusAccepted {
			t.Fatalf("chunk %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	if w := doJSON(t, r, http.MethodPost, "/api/v1/traces/over-1/stream", tok,
		streamChunkBody("chunk", 5, "content", "overflow")); w.Code != http.StatusRequestEntityTooLarge ||
		!strings.Contains(w.Body.String(), `"trace_too_large"`) {
		t.Fatalf("overflowing chunk: %d %s", w.Code, w.Body.String())
	}
	if !waitForStreamEvent(t, db, "over-1") {
		t.Fatal("buffered text of the overflowing stream was not finalized")
	}
	// 条目作废：再 final → no_buffer。
	if w := doJSON(t, r, http.MethodPost, "/api/v1/traces/over-1/stream", tok,
		streamChunkBody("final", 9, "", "")); !strings.Contains(w.Body.String(), `"no_buffer"`) {
		t.Fatalf("final after overflow: %s", w.Body.String())
	}

	// final 自带的文本把流写超限：同样 413，缓冲部分照样终检。
	for i := int64(1); i <= 4; i++ {
		if w := doJSON(t, r, http.MethodPost, "/api/v1/traces/over-2/stream", tok,
			streamChunkBody("chunk", i, "content", ("forbidden-token " + chunk)[:64<<10])); w.Code != http.StatusAccepted {
			t.Fatalf("trace 2 chunk %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	if w := doJSON(t, r, http.MethodPost, "/api/v1/traces/over-2/stream", tok,
		streamChunkBody("final", 9, "", "tail")); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("overflowing final: %d %s", w.Code, w.Body.String())
	}
	if !waitForStreamEvent(t, db, "over-2") {
		t.Fatal("buffered text of the stream overflowed by its final was not finalized")
	}

	if got := testutil.ToFloat64(ingestDroppedTotal) - dropped; got != 2 {
		t.Fatalf("ingest_dropped_total += %v, want 2 (one per undetected chunk)", got)
	}
	if n := streamItems(t, a); n != 0 {
		t.Fatalf("%d stream entries still buffered after overflow, want 0", n)
	}
}

// 路径 4b：TTL 是硬上限——过了 TTL 的条目再追加即作废（此前每次追加都会
// 顺延 TTL，一条持续写入的流可以永不释放）。
func TestStreamTTLIsNotExtendedByAppends(t *testing.T) {
	r, a, tok, _ := newStreamTest(t, 100) // store TTL = 1 分钟
	now := time.Now()
	a.Streams.now = func() time.Time { return now } // 注入时钟

	post := func(seq int64) int {
		w := doJSON(t, r, http.MethodPost, "/api/v1/traces/ttl-1/stream", tok,
			streamChunkBody("chunk", seq, "", "x"))
		return w.Code
	}
	if code := post(1); code != http.StatusAccepted {
		t.Fatalf("first chunk: %d", code)
	}
	now = now.Add(30 * time.Second)
	if code := post(2); code != http.StatusAccepted {
		t.Fatalf("append within TTL: %d", code)
	}

	now = now.Add(31 * time.Second) // 距首片 61 秒：刚过 TTL
	if code := post(3); code != http.StatusGone {
		t.Fatalf("append after TTL = %d, want 410 (TTL must not slide with appends)", code)
	}
	if ttl, _ := a.Streams.Evicted(); ttl != 1 {
		t.Fatalf("ttl evictions = %d, want 1", ttl)
	}
	if n := streamItems(t, a); n != 0 {
		t.Fatalf("%d stream entries still buffered past their TTL, want 0", n)
	}
}

// 路径 4c：分片 body 上限独立于整段提交——超过 256 KiB 的分片 413。
func TestStreamChunkBodyLimit(t *testing.T) {
	r, _, tok, _ := newStreamTest(t, 100) // ingest.max_body_bytes = 1 MiB

	if w := doJSON(t, r, http.MethodPost, "/api/v1/traces/body-1/stream", tok,
		streamChunkBody("chunk", 1, "content", strings.Repeat("a", 200<<10))); w.Code != http.StatusAccepted {
		t.Fatalf("chunk under the limit: %d %s", w.Code, w.Body.String())
	}
	// 仍低于整段提交的 1 MiB 上限，但超过分片上限。
	if w := doJSON(t, r, http.MethodPost, "/api/v1/traces/body-1/stream", tok,
		streamChunkBody("chunk", 2, "content", strings.Repeat("a", 256<<10))); w.Code != http.StatusRequestEntityTooLarge ||
		!strings.Contains(w.Body.String(), `"payload_too_large"`) {
		t.Fatalf("oversize chunk body: %d %s", w.Code, w.Body.String())
	}
}

// 路径 4d：单片自身超过单流上限——不建条目，直接拒绝。
func TestStreamSingleChunkOverTraceCap(t *testing.T) {
	r, a, tok, _ := newStreamTest(t, 100)
	a.Streams.maxBytes = 64 << 10

	if w := doJSON(t, r, http.MethodPost, "/api/v1/traces/one-1/stream", tok,
		streamChunkBody("chunk", 1, "content", strings.Repeat("a", 100<<10))); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("single oversize chunk: %d %s", w.Code, w.Body.String())
	}
	if n := streamItems(t, a); n != 0 {
		t.Fatalf("an entry was created for a rejected chunk (%d)", n)
	}
}
