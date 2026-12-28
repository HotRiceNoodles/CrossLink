package handler

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/crosslink/internal/provider"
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

// An adapter that gives up on a deadline of its own — the async image poll
// bridge — times the chain out as surely as an expired context does: 504, not
// the 502 of a route that answered badly.
func TestAdapterPollTimeoutIsAnsweredAs504(t *testing.T) {
	t.Parallel()
	poll := &provider.ProviderError{
		ErrorType: provider.ErrorTimeout,
		Message:   "poll timeout: async upstream did not complete within the configured budget",
	}
	assert.Equal(t, http.StatusGatewayTimeout, mapProviderErrorStatus(poll))
	assert.Equal(t, http.StatusGatewayTimeout, mapProviderErrorStatus(fmt.Errorf("generate image: %w", poll)))
	// The words stay the adapter's: they name the poll budget, which the
	// generic "upstream provider timeout" would hide.
	assert.Equal(t, poll.Message, safeProviderError(poll))

	// A route that answered with a 5xx is still a failure, not a timeout.
	server := &provider.ProviderError{ErrorType: provider.ErrorServer, StatusCode: http.StatusBadGateway}
	assert.Equal(t, http.StatusBadGateway, mapProviderErrorStatus(server))
	assert.Equal(t, http.StatusBadGateway, mapProviderErrorStatus(&provider.ProviderError{StatusCode: http.StatusGatewayTimeout}))
}
