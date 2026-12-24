package settings

import (
	"encoding/json"
	"testing"

	"github.com/crosslink/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The raw usage-log retention is 0 (keep the rows for good) or at least the
// shortest retention that is enforced. A value in between is refused here
// rather than stored and then ignored by every cleanup cycle.
func TestParseAndValidate_RawLogsRetention(t *testing.T) {
	for _, ok := range []string{`0`, `90`, `365`} {
		s, err := ParseAndValidate(KeyDataLensRawLogs, json.RawMessage(ok))
		require.NoError(t, err, ok)
		assert.Equal(t, ok, s)
	}
	for _, bad := range []string{`1`, `89`, `-1`} {
		_, err := ParseAndValidate(KeyDataLensRawLogs, json.RawMessage(bad))
		require.Error(t, err, bad)
		assert.Contains(t, err.Error(), KeyDataLensRawLogs)
	}
	_, err := ParseAndValidate(KeyDataLensRawLogs, json.RawMessage(`89`))
	assert.Contains(t, err.Error(), "must be 0 (keep the raw usage logs for good) or at least 90")
	assert.Equal(t, 90, config.RawLogsMinRetentionDays)

	// The other integer keys keep their range check only.
	s, err := ParseAndValidate(KeyDataLensHourly, json.RawMessage(`30`))
	require.NoError(t, err)
	assert.Equal(t, "30", s)
}
