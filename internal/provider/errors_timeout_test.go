package provider

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// An adapter that runs out of a deadline of its own — the async image poll
// bridge — says so with a timeout-typed ProviderError. To the gateway that is
// a deadline too: the chain timed out, it did not fail.
func TestAttemptTimeout_AdapterDeadline(t *testing.T) {
	t.Parallel()
	poll := &ProviderError{ErrorType: ErrorTimeout, Message: "poll timeout"}
	assert.True(t, AttemptTimeout(poll))
	assert.True(t, AttemptTimeout(fmt.Errorf("generate image: %w", poll)))

	// The verdict is still the adapter's on the record: typed timeout, so
	// retryable — and no deadline error, which the code that reads those as
	// "the attempt's own context expired" must not be told.
	assert.Equal(t, ErrorTimeout, ClassifyError(poll))
	assert.True(t, IsRetryableError(poll))
	assert.False(t, errors.Is(poll, context.DeadlineExceeded))

	// Nothing else moved.
	assert.False(t, AttemptTimeout(&ProviderError{ErrorType: ErrorServer, StatusCode: 502}))
	assert.False(t, AttemptTimeout(&ProviderError{StatusCode: 504}))
	assert.False(t, AttemptTimeout(context.Canceled))
	assert.False(t, AttemptTimeout(nil))
	assert.True(t, AttemptTimeout(context.DeadlineExceeded))
}
