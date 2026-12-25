package handler

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A chain in which no route answered in time timed out; the client is told
// so, in the status and in the words.
func TestProviderTimeoutIsAnsweredAs504(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("send request: %w", context.DeadlineExceeded)
	assert.Equal(t, http.StatusGatewayTimeout, mapProviderErrorStatus(err))
	assert.Equal(t, "upstream provider timeout", safeProviderError(err))
	assert.Equal(t, http.StatusBadGateway, mapProviderErrorStatus(fmt.Errorf("send request: %w", context.Canceled)))
}
