package middleware

import "testing"

// Paths whose handlers account no chat tokens: the TPM limiter reserves nothing
// for them. The model listing is one — it reports 0 tokens, and without the
// skip every listing reserved the default 2000 tokens.
func TestIsNonTokenEndpoint(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"/v1/models", "/v1/images/generations", "/v1/audio/speech", "/v1/embeddings", "/v1/batch", "/v1/videos/abc"} {
		if !isNonTokenEndpoint(p) {
			t.Errorf("%s accounts no tokens and must be skipped", p)
		}
	}
	for _, p := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		if isNonTokenEndpoint(p) {
			t.Errorf("%s accounts tokens and must not be skipped", p)
		}
	}
}
