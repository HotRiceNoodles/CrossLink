package middleware

import (
	"github.com/crosslink/internal/service"
	"github.com/gin-gonic/gin"
)

// StampRequestSignals fills the entry's upstream request id and loop signals
// from the request; fields the submitter already set are left alone. It must
// run on the request goroutine (it reads gin.Context and the buffered body —
// both die with the request).
func StampRequestSignals(c *gin.Context, entry *service.UsageEntry) {
	if entry == nil {
		return
	}
	if entry.UpstreamRequestID == "" {
		if id := UpstreamRequestID(c); id != "" {
			entry.UpstreamRequestID = id
		}
	}
	if entry.PromptHash == "" {
		fp := service.LoopFingerprint(GetBodyBytes(c))
		entry.PromptHash = fp.Hash
		entry.LoopDepth = fp.Depth
	}
}
