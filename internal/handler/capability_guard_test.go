package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crosslink/internal/domain"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// stubAliasResolver reports every name as an alias of one modality (isAlias)
// or as no alias at all, and counts the metadata lookups.
type stubAliasResolver struct {
	modality string
	isAlias  bool
	lookups  int
}

func (s *stubAliasResolver) ResolveAlias(context.Context, string, int64) ([]*router.RouteResult, error, bool) {
	return nil, nil, s.isAlias
}

func (s *stubAliasResolver) AliasMeta(_ context.Context, name string, _ int64) (router.AliasMeta, bool) {
	s.lookups++
	return router.AliasMeta{Name: name, Modality: s.modality}, s.isAlias
}

type capabilityGuardHarness struct {
	c        *gin.Context
	w        *httptest.ResponseRecorder
	resolver *router.Resolver
	usageSvc *service.UsageService
	db       *gorm.DB
}

// newCapabilityGuardHarness wires the guard the way the chat and messages
// handlers do: a resolver with an alias resolver behind it, a usage service on
// a real table (a refusal must leave its usage row before the test ends, or
// the async writer hits a closed DB and trips the billing-integrity block for
// the rest of the package run), and an org in the context.
func newCapabilityGuardHarness(t *testing.T, alias router.AliasResolver) *capabilityGuardHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	// :memory: gives every pooled connection its own database — pin one.
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.UsageLog{}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("org_id", int64(7))

	return &capabilityGuardHarness{
		c:        c,
		w:        w,
		resolver: router.NewResolver(nil, nil, nil, nil, nil, nil, nil, alias),
		usageSvc: service.NewUsageService(repository.NewUsageLogRepo(db)),
		db:       db,
	}
}

// refusalRow waits for the usage row of a refusal and returns it.
func (hs *capabilityGuardHarness) refusalRow(t *testing.T) model.UsageLog {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var rows []model.UsageLog
		require.NoError(t, hs.db.Order("id").Find(&rows).Error)
		if len(rows) > 0 {
			require.Len(t, rows, 1, "one refusal, one row")
			return rows[0]
		}
		if time.Now().After(deadline) {
			t.Fatal("the refusal left no usage row")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGuardCapabilityModality_PlainModelPassesUntouched(t *testing.T) {
	t.Parallel()
	alias := &stubAliasResolver{modality: "image"}
	hs := newCapabilityGuardHarness(t, alias)

	ok := guardCapabilityModality(hs.c, hs.resolver, hs.usageSvc, "openai", "plain-model", domain.ModalityText, rejectModalityOpenAI)

	assert.True(t, ok, "a name that is not an alias is none of the guard's business")
	assert.Equal(t, 1, alias.lookups)
	assert.Empty(t, hs.w.Header().Get(capabilityHeader))
	assert.Empty(t, hs.w.Body.String())
	assert.False(t, hs.c.GetBool("usage_logged"), "nothing was refused, so nothing is logged")
}

func TestGuardCapabilityModality_AliasOfTheRightModalityIsTagged(t *testing.T) {
	t.Parallel()
	alias := &stubAliasResolver{modality: "text", isAlias: true}
	hs := newCapabilityGuardHarness(t, alias)

	ok := guardCapabilityModality(hs.c, hs.resolver, hs.usageSvc, "openai", "anyText", domain.ModalityText, rejectModalityOpenAI)

	require.True(t, ok)
	assert.Equal(t, "anyText", hs.w.Header().Get(capabilityHeader))
	assert.Empty(t, hs.w.Body.String())
	assert.False(t, hs.c.GetBool("usage_logged"))
}

func TestGuardCapabilityModality_AliasOfAnotherModalityIsRefused(t *testing.T) {
	t.Parallel()
	alias := &stubAliasResolver{modality: "image", isAlias: true}
	hs := newCapabilityGuardHarness(t, alias)

	ok := guardCapabilityModality(hs.c, hs.resolver, hs.usageSvc, "openai", "anyImage", domain.ModalityText, rejectModalityOpenAI)

	require.False(t, ok, "the request was answered")
	assert.Equal(t, http.StatusBadRequest, hs.w.Code)
	assert.Empty(t, hs.w.Header().Get(capabilityHeader), "a refused alias is not announced as served")
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(hs.w.Body.Bytes(), &body))
	assert.Equal(t, capabilityMismatchMessage, body.Error.Message)

	// The refusal leaves one usage row, as the other pre-routing rejections do.
	// It names the alias modality; the client body deliberately does not.
	assert.True(t, hs.c.GetBool("usage_logged"))
	row := hs.refusalRow(t)
	assert.Equal(t, http.StatusBadRequest, row.StatusCode)
	assert.Equal(t, "openai", row.RouteType)
	assert.Equal(t, "anyImage", row.ModelRequested)
	require.NotNil(t, row.ErrorStage)
	assert.Equal(t, "request", *row.ErrorStage)
	require.NotNil(t, row.ErrorMessage)
	assert.Equal(t, capabilityMismatchMessage+": image", *row.ErrorMessage)
}

func TestGuardCapabilityModality_RefusalUsesTheEndpointsOwnEnvelope(t *testing.T) {
	t.Parallel()
	alias := &stubAliasResolver{modality: "text", isAlias: true}

	// An embeddings-only endpoint asked for a text alias, answered in the
	// OpenAI shape; the messages endpoint answered in the Anthropic shape.
	openai := newCapabilityGuardHarness(t, alias)
	require.False(t, guardCapabilityModality(openai.c, openai.resolver, openai.usageSvc, "embeddings", "anyText", domain.ModalityEmbed, rejectModalityOpenAI))
	assert.JSONEq(t, `{"error":{"message":"capability modality mismatch"}}`, openai.w.Body.String())
	openai.refusalRow(t)

	anthropic := newCapabilityGuardHarness(t, alias)
	require.False(t, guardCapabilityModality(anthropic.c, anthropic.resolver, anthropic.usageSvc, "anthropic", "anyText", domain.ModalityAudio, rejectModalityAnthropic))
	assert.JSONEq(t, `{"type":"error","error":{"type":"invalid_request_error","message":"capability modality mismatch"}}`, anthropic.w.Body.String())
	anthropic.refusalRow(t)
}

func TestGuardCapabilityModality_EveryModalityIsServedOnlyByItsOwnFamily(t *testing.T) {
	t.Parallel()
	all := []domain.CapabilityModality{domain.ModalityText, domain.ModalityImage, domain.ModalityAudio, domain.ModalityEmbed}
	for _, own := range all {
		for _, endpoint := range all {
			hs := newCapabilityGuardHarness(t, &stubAliasResolver{modality: string(own), isAlias: true})
			ok := guardCapabilityModality(hs.c, hs.resolver, hs.usageSvc, "test", "alias", endpoint, rejectModalityOpenAI)
			if endpoint == own {
				require.True(t, ok, "a %s alias on a %s endpoint", own, endpoint)
				assert.Equal(t, "alias", hs.w.Header().Get(capabilityHeader))
				assert.False(t, hs.c.GetBool("usage_logged"))
				continue
			}
			require.False(t, ok, "a %s alias on a %s endpoint", own, endpoint)
			row := hs.refusalRow(t)
			require.NotNil(t, row.ErrorMessage)
			assert.Equal(t, capabilityMismatchMessage+": "+string(own), *row.ErrorMessage)
		}
	}
}

func TestGuardCapabilityModality_NoResolverWiredIsANoOp(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	// A nil usage service must not be dereferenced either.
	assert.True(t, guardCapabilityModality(c, nil, nil, "openai", "anyText", domain.ModalityText, rejectModalityOpenAI))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Header().Get(capabilityHeader))
}

// The Responses endpoint's own guard: through the real handler, an alias of
// another modality is refused in the Responses envelope and filed under the
// Responses route type. Until the handler moved into this repository the only
// test of it lived in the overlay.
func TestGuardCapabilityModality_ResponsesEndpointRefusesInItsOwnEnvelope(t *testing.T) {
	t.Parallel()
	hs := newCapabilityGuardHarness(t, &stubAliasResolver{modality: "image", isAlias: true})
	hs.c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"anyImage","input":"hi"}`))
	hs.c.Request.Header.Set("Content-Type", "application/json")

	NewResponsesHandler(hs.resolver, hs.usageSvc, nil, nil, nil, nil, nil).HandleResponses(hs.c)

	assert.Equal(t, http.StatusBadRequest, hs.w.Code)
	assert.JSONEq(t, `{"type":"error","code":"invalid_request_error","message":"capability modality mismatch","param":"model"}`, hs.w.Body.String(),
		"the client gets the endpoint's own error shape, without the alias modality")
	row := hs.refusalRow(t)
	assert.Equal(t, "responses", row.RouteType)
	assert.Equal(t, "anyImage", row.ModelRequested)
	assert.Equal(t, http.StatusBadRequest, row.StatusCode)
	require.NotNil(t, row.ErrorMessage)
	assert.Equal(t, capabilityMismatchMessage+": image", *row.ErrorMessage, "the ledger names what the alias really is")
}
