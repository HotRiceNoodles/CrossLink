package service

import (
	"strings"
	"unicode/utf8"
)

// Column widths of the bounded string columns of usage_logs, as declared by
// the gorm size tags on model.UsageLog. TestUsageLedgerColumnWidths fails
// when the two drift apart.
const (
	usageColRequestID         = 64
	usageColRouteType         = 16
	usageColModel             = 128
	usageColErrorType         = 64
	usageColUpstreamError     = 64
	usageColUpstreamParam     = 128
	usageColErrorStage        = 16
	usageColGuardrailRule     = 255
	usageColAgentType         = 32
	usageColServiceTier       = 16
	usageColSessionID         = 255
	usageColImageAttribute    = 16
	usageColUpstreamRequestID = 128
	usageColRoutingRuleName   = 64
	usageColRoutingZone       = 32
)

// ledgerString makes an externally supplied value storable. PostgreSQL refuses
// a value longer than its column (SQLSTATE 22001) and any byte sequence that
// is not UTF-8, and one refused row costs a billing record — on the spool's
// replay path it also holds back every row queued behind it. Request headers,
// request bodies and upstream answers all reach these columns, so they are
// cut to the column here, at the single place an entry becomes a row.
func ledgerString(s string, maxRunes int) string {
	if len(s) <= maxRunes && utf8.ValidString(s) {
		return s
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	if runes := []rune(s); len(runes) > maxRunes {
		s = string(runes[:maxRunes])
	}
	return s
}

// ledgerText is ledgerString for the unbounded text columns: only the
// encoding is checked.
func ledgerText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}
