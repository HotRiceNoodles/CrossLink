package service

import (
	"context"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/crosslink/internal/dialect/dialecttest"
	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/repository"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLedgerString(t *testing.T) {
	t.Parallel()
	const replacement = string(utf8.RuneError)
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"short value fits", "abc", 8, "abc"},
		{"exactly the width", "12345678", 8, "12345678"},
		{"one over is cut", "123456789", 8, "12345678"},
		{"a wide string is measured in characters, not bytes", strings.Repeat("字", 8), 8, strings.Repeat("字", 8)},
		{"cut on a character boundary", strings.Repeat("字", 9), 8, strings.Repeat("字", 8)},
		{"an invalid byte is replaced", "a\xffb", 8, "a" + replacement + "b"},
		{"replaced, then cut", strings.Repeat("a\xff", 10), 8, strings.Repeat("a"+replacement, 4)},
		{"empty stays empty", "", 8, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, ledgerString(tt.in, tt.max))
		})
	}
}

func TestLedgerText(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "plain", ledgerText("plain"))
	assert.Equal(t, strings.Repeat("x", 1000), ledgerText(strings.Repeat("x", 1000)), "text columns have no width")
	assert.Equal(t, "a"+string(utf8.RuneError)+"b", ledgerText("a\xffb"))
}

// Every bounded string column an entry can carry is cut on the way into the
// row; the unbounded text columns only have to be valid UTF-8.
func TestBuildUsageLog_CutsExternallySuppliedStringsToTheirColumns(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 400)
	entry := &UsageEntry{
		GinRequestID:       long,
		RouteType:          long,
		ModelRequested:     long,
		ModelUsed:          long,
		ErrorType:          long,
		GuardrailRule:      long,
		AgentType:          long,
		ServiceTier:        long,
		SessionID:          long,
		UpstreamErrorCode:  long,
		UpstreamErrorType:  long,
		UpstreamErrorParam: long,
		ErrorStage:         long,
		ImageSize:          long,
		ImageQuality:       long,
		UpstreamRequestID:  long,
		RoutingRuleName:    long,
		RoutingZone:        long,
		ErrorMessage:       "bad\xffmessage",
		UserMessage:        "user\xff",
		ModelResponse:      "model\xff",
	}
	log := buildUsageLog(entry)

	width := func(s string) int { return utf8.RuneCountInString(s) }
	text := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	assert.Equal(t, usageColRequestID, width(log.RequestID))
	assert.Equal(t, usageColRouteType, width(log.RouteType))
	assert.Equal(t, usageColModel, width(log.ModelRequested))
	assert.Equal(t, usageColModel, width(log.ModelUsed))
	assert.Equal(t, usageColErrorType, width(log.ErrorType))
	assert.Equal(t, usageColGuardrailRule, width(log.GuardrailRule))
	assert.Equal(t, usageColAgentType, width(log.AgentType))
	assert.Equal(t, usageColServiceTier, width(log.ServiceTier))
	assert.Equal(t, usageColSessionID, width(log.SessionID))
	assert.Equal(t, usageColUpstreamError, width(text(log.UpstreamErrorCode)))
	assert.Equal(t, usageColUpstreamError, width(text(log.UpstreamErrorType)))
	assert.Equal(t, usageColUpstreamParam, width(text(log.UpstreamErrorParam)))
	assert.Equal(t, usageColErrorStage, width(text(log.ErrorStage)))
	assert.Equal(t, usageColImageAttribute, width(text(log.ImageSize)))
	assert.Equal(t, usageColImageAttribute, width(text(log.ImageQuality)))
	assert.Equal(t, usageColUpstreamRequestID, width(log.UpstreamRequestID))
	assert.Equal(t, usageColRoutingRuleName, width(log.RoutingRuleName))
	assert.Equal(t, usageColRoutingZone, width(log.RoutingZone))

	for name, s := range map[string]string{
		"error_message": text(log.ErrorMessage), "user_message": text(log.UserMessage), "model_response": text(log.ModelResponse),
	} {
		assert.True(t, utf8.ValidString(s), "%s must be storable as UTF-8", name)
		assert.NotContains(t, s, "\xff", name)
	}
	assert.Equal(t, "bad"+string(utf8.RuneError)+"message", text(log.ErrorMessage), "text columns are not cut")

	// Absent values stay absent: a cut never turns nothing into something.
	empty := buildUsageLog(&UsageEntry{})
	assert.Nil(t, empty.UpstreamErrorCode)
	assert.Nil(t, empty.UpstreamErrorType)
	assert.Nil(t, empty.UpstreamErrorParam)
	assert.Nil(t, empty.ErrorStage)
	assert.Nil(t, empty.ImageSize)
	assert.Nil(t, empty.ImageQuality)
	assert.Nil(t, empty.ErrorMessage, "the empty string is not stored as a present value")
}

// The widths ledgerString cuts to are the model's own column declarations.
// A bounded string column added to model.UsageLog fails here until it is
// either cut in buildUsageLog or listed as never carrying an external value.
func TestUsageLedgerColumnWidths(t *testing.T) {
	t.Parallel()
	cut := map[string]int{
		"RequestID": usageColRequestID, "RouteType": usageColRouteType,
		"ModelRequested": usageColModel, "ModelUsed": usageColModel,
		"ErrorType": usageColErrorType, "UpstreamErrorCode": usageColUpstreamError,
		"UpstreamErrorType": usageColUpstreamError, "UpstreamErrorParam": usageColUpstreamParam,
		"ErrorStage": usageColErrorStage, "GuardrailRule": usageColGuardrailRule,
		"AgentType": usageColAgentType, "ServiceTier": usageColServiceTier,
		"SessionID": usageColSessionID, "ImageSize": usageColImageAttribute,
		"ImageQuality": usageColImageAttribute, "UpstreamRequestID": usageColUpstreamRequestID,
		"RoutingRuleName": usageColRoutingRuleName, "RoutingZone": usageColRoutingZone,
	}
	internal := map[string]bool{"EventID": true, "Currency": true, "PromptHash": true}

	typ := reflect.TypeOf(model.UsageLog{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.Type.Kind() != reflect.String && (f.Type.Kind() != reflect.Pointer || f.Type.Elem().Kind() != reflect.String) {
			continue
		}
		size := 0
		for _, part := range strings.Split(f.Tag.Get("gorm"), ";") {
			if k, v, found := strings.Cut(part, ":"); found && k == "size" {
				size, _ = strconv.Atoi(v)
			}
		}
		if size == 0 {
			continue
		}
		if internal[f.Name] {
			continue
		}
		width, ok := cut[f.Name]
		require.True(t, ok, "model.UsageLog.%s is a bounded string column: cut it in buildUsageLog (usage_ledger_string.go) or list it here as internal", f.Name)
		assert.Equal(t, width, size, "usage_ledger_string.go and model.UsageLog.%s disagree on the width", f.Name)
	}
	for name := range cut {
		_, ok := typ.FieldByName(name)
		assert.True(t, ok, "model.UsageLog has no column %s any more; drop its width", name)
	}
}

// Only PostgreSQL enforces the column widths (SQLite ignores the size tags),
// so the proof that such a row is stored at all runs against the real
// database: through the single-row path the handlers use and the batch path
// the spool's replay uses.
func TestUsageLog_OverLongAndMalformedStringsAreStored_Postgres(t *testing.T) {
	db := dialecttest.PG(t).DB
	svc := NewUsageService(repository.NewUsageLogRepo(db))
	ctx := context.Background()

	long := strings.Repeat("s", 300)
	malformed := "sess\xff\xfe"
	hostile := func(id string) *UsageEntry {
		return &UsageEntry{
			GinRequestID:       id,
			RouteType:          "responses",
			ModelRequested:     "m",
			ModelUsed:          "m",
			InputTokens:        3,
			OutputTokens:       1,
			ServiceTier:        strings.Repeat("a", 40),
			SessionID:          malformed + long,
			UpstreamStatus:     400,
			UpstreamErrorCode:  long,
			UpstreamErrorType:  long,
			UpstreamErrorParam: malformed,
			ErrorMessage:       "upstream said \xff",
			InputPrice:         1,
			OutputPrice:        1,
		}
	}
	require.NoError(t, svc.LogChecked(ctx, hostile("req-single")))
	require.NoError(t, svc.LogBatchChecked(ctx, []*UsageEntry{hostile("req-batch-1"), hostile("req-batch-2")}))

	var rows []model.UsageLog
	require.NoError(t, db.Order("request_id").Find(&rows).Error)
	require.Len(t, rows, 3)
	for _, row := range rows {
		assert.Equal(t, 255, utf8.RuneCountInString(row.SessionID), "%s: session_id", row.RequestID)
		assert.True(t, utf8.ValidString(row.SessionID), "%s: session_id is valid UTF-8", row.RequestID)
		assert.True(t, strings.HasPrefix(row.SessionID, "sess"), "%s: the start of the value is kept", row.RequestID)
		assert.Equal(t, 16, utf8.RuneCountInString(row.ServiceTier), "%s: service_tier", row.RequestID)
		if row.UpstreamErrorCode != nil {
			assert.Equal(t, 64, utf8.RuneCountInString(*row.UpstreamErrorCode), "%s: upstream_error_code", row.RequestID)
		}
		if row.UpstreamErrorParam != nil {
			assert.True(t, utf8.ValidString(*row.UpstreamErrorParam), "%s: upstream_error_param", row.RequestID)
		}
		if row.ErrorMessage != nil {
			assert.True(t, utf8.ValidString(*row.ErrorMessage), "%s: error_message", row.RequestID)
			assert.Equal(t, "upstream said "+string(utf8.RuneError), *row.ErrorMessage)
		}
	}
}
