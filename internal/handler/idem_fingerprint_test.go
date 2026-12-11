package handler

// The idempotency fingerprint covers what the upstream receives. The open
// inbound list forwards unmodeled top-level fields from the envelope, which
// the parsed struct cannot serialize (Extensions is json:"-") — before the
// fix two requests that differed only in such a field shared a fingerprint,
// and the retry was answered as a replay instead of a conflict.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func carryingEnv(raw map[string]json.RawMessage) *domain.ProtocolExtensions {
	return &domain.ProtocolExtensions{SourceProtocol: "openai", RawParams: raw}
}

func TestIdemOpenAIBodyFingerprint_CoversTheRawCarry(t *testing.T) {
	t.Parallel()
	base := &domain.OpenAIRequest{Model: "m", Messages: []domain.OpenAIMessage{{Role: "user", Content: "hi"}}}

	legacy, _ := json.Marshal(base)
	want := sha256.Sum256(legacy)
	assert.Equal(t, hex.EncodeToString(want[:]), idemOpenAIBodyFingerprint(base),
		"a request without a carry keeps its historical fingerprint")
	empty := *base
	empty.Extensions = &domain.ProtocolExtensions{SourceProtocol: "openai"}
	assert.Equal(t, idemOpenAIBodyFingerprint(base), idemOpenAIBodyFingerprint(&empty),
		"an envelope with nothing raw changes nothing")

	withTier := func(tier string) *domain.OpenAIRequest {
		req := *base
		req.Extensions = carryingEnv(map[string]json.RawMessage{"service_tier": json.RawMessage(tier)})
		return &req
	}
	priority := withTier(`"priority"`)
	assert.NotEqual(t, idemOpenAIBodyFingerprint(base), idemOpenAIBodyFingerprint(priority))
	assert.NotEqual(t, idemOpenAIBodyFingerprint(priority), idemOpenAIBodyFingerprint(withTier(`"auto"`)))

	// The same fields in another order or spacing are one request.
	a := &domain.OpenAIRequest{Model: "m", Extensions: carryingEnv(map[string]json.RawMessage{
		"a": json.RawMessage(`{ "x": 1 }`), "b": json.RawMessage(`2`),
	})}
	b := &domain.OpenAIRequest{Model: "m", Extensions: carryingEnv(map[string]json.RawMessage{
		"b": json.RawMessage(` 2 `), "a": json.RawMessage(`{"x":1}`),
	})}
	assert.Equal(t, idemOpenAIBodyFingerprint(a), idemOpenAIBodyFingerprint(b))
}

// Through the real handler and a real idempotency cache: an identical retry
// replays, a retry that differs only in an unmodeled field is a conflict.
func TestChatCompletions_IdempotencyDistinguishesUnmodeledFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, gs := retestSetup(t, "keyword_filter", "log", `{"blocklist":["SECRET"]}`)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	p := &fakeNonStreamProvider{name: "retest", resp: okResponse()}
	h := &OpenAIHandler{
		guardrailSvc: gs,
		usageSvc:     service.NewUsageService(repository.NewUsageLogRepo(db)),
		idemCache:    service.NewIdempotencyCache(rdb),
	}

	post := func(ext *domain.ProtocolExtensions) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("api_key", &model.APIKey{ID: 42})
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Request.Header.Set("X-Idempotency-Key", "idem-carry")
		req := &domain.OpenAIRequest{
			Model:      "synthetic",
			Messages:   []domain.OpenAIMessage{{Role: "user", Content: "hi"}},
			Extensions: ext,
		}
		h.handleNonStream(c, retestRoutes(p), req, nil, 0, time.Now(), "idem-carry")
		return w
	}
	withTier := carryingEnv(map[string]json.RawMessage{"service_tier": json.RawMessage(`"priority"`)})

	first := post(withTier)
	require.Equal(t, http.StatusOK, first.Code, "body=%s", first.Body.String())
	require.Equal(t, 1, p.calls)

	replay := post(withTier)
	assert.Equal(t, http.StatusOK, replay.Code)
	assert.Equal(t, first.Body.String(), replay.Body.String())
	assert.Equal(t, 1, p.calls, "an identical retry is a replay, not a second execution")

	conflict := post(nil)
	assert.Equal(t, http.StatusConflict, conflict.Code, "body=%s", conflict.Body.String())
	assert.Contains(t, conflict.Body.String(), "idempotency_conflict")
	assert.Equal(t, 1, p.calls, "a conflict never re-executes")
}
