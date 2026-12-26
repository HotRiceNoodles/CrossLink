package service

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"gorm.io/datatypes"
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
	usageColStreamEnd         = 32
	usageColSessionID         = 255
	usageColImageAttribute    = 16
	usageColUpstreamRequestID = 128
	usageColRoutingRuleName   = 64
	usageColRoutingZone       = 32
)

// ledgerString makes an externally supplied value storable. PostgreSQL refuses
// a value longer than its column (SQLSTATE 22001), any byte sequence that
// is not UTF-8, and a NUL byte — which is valid UTF-8 and used to pass: one
// "\u0000" in a model name or, with the content log on, in a user's message
// cost a billing record and held back every row queued behind it on the
// spool's replay path. Request headers, request bodies and upstream answers
// all reach these columns, so they are cut to the column here, at the single
// place an entry becomes a row.
func ledgerString(s string, maxRunes int) string {
	s = dropNul(s)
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

// ledgerText is ledgerString for the unbounded text columns: the encoding is
// checked, nothing is cut.
func ledgerText(s string) string {
	s = dropNul(s)
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// dropNul removes NUL bytes. They cannot be stored (PostgreSQL answers
// SQLSTATE 22021), and no message, name or id loses its meaning without one.
func dropNul(s string) string {
	if !strings.ContainsRune(s, 0) {
		return s
	}
	return strings.ReplaceAll(s, string(rune(0)), "")
}

// nulEscape is a NUL as encoding/json writes it inside a JSON string.
var nulEscape = []byte{'\\', 'u', '0', '0', '0', '0'}

// ledgerJSON is ledgerString for the JSON columns: PostgreSQL's jsonb refuses
// a NUL escape inside a document (SQLSTATE 22P05) as it refuses the byte in
// text. A document without one — nearly all of them — is passed through as
// it is, byte for byte.
func ledgerJSON(raw datatypes.JSON) datatypes.JSON {
	if !bytes.Contains(raw, nulEscape) {
		return raw
	}
	var doc any
	if json.Unmarshal(raw, &doc) != nil {
		return raw
	}
	var strip func(any) any
	strip = func(v any) any {
		switch x := v.(type) {
		case string:
			return dropNul(x)
		case []any:
			for i := range x {
				x[i] = strip(x[i])
			}
		case map[string]any:
			for k, item := range x {
				x[k] = strip(item)
			}
		}
		return v
	}
	out, err := json.Marshal(strip(doc))
	if err != nil {
		return raw
	}
	return out
}
