package middleware

import (
	"strings"

	"github.com/gin-gonic/gin"
)

// isAnthropicPath reports whether a gateway route speaks the Anthropic Messages
// protocol. Every other route under /v1 follows an OpenAI protocol.
func isAnthropicPath(path string) bool {
	return strings.HasPrefix(path, "/v1/messages")
}

// errorProtocol is the family of error envelope a route's clients parse.
type errorProtocol int

const (
	// adminProtocol serves the admin SPA (and its playground): error_code
	// drives the frontend's translated message, error carries the raw text.
	adminProtocol errorProtocol = iota
	openAIProtocol
	anthropicProtocol
)

// protocolForPath resolves the envelope from the matched route template, or
// the raw path when no route matched. The portal and the MCP gateway are API
// surfaces too and read the nested gateway envelope, so they follow OpenAI
// rather than the admin shape.
func protocolForPath(path string) errorProtocol {
	switch {
	case isAnthropicPath(path):
		return anthropicProtocol
	case strings.HasPrefix(path, "/v1/"), strings.HasPrefix(path, "/portal/"), strings.HasPrefix(path, "/mcp"):
		return openAIProtocol
	}
	return adminProtocol
}

// writeGatewayError aborts the request with an error shaped for the protocol
// the client called: the Anthropic envelope on /v1/messages, the OpenAI
// envelope elsewhere. Clients parse failures with their vendor SDK, so an
// Anthropic-shaped body on /v1/chat/completions surfaces as an unparseable
// error instead of a typed AuthenticationError.
func writeGatewayError(c *gin.Context, status int, errType, message string) {
	WriteError(c, status, errType, message)
}

// WriteError is writeGatewayError for the handlers, which every gateway
// protocol shares and which cannot reach the private helper.
func WriteError(c *gin.Context, status int, errType, message string) {
	WriteErrorWith(c, status, errType, message, nil)
}

// WriteErrorWith is WriteError with fields merged into the error object of the
// gateway envelopes. The admin envelope has no room for them.
func WriteErrorWith(c *gin.Context, status int, errType, message string, fields gin.H) {
	path := c.FullPath()
	if path == "" {
		path = c.Request.URL.Path
	}
	switch protocolForPath(path) {
	case anthropicProtocol:
		body := gin.H{"type": errType, "message": message}
		mergeFields(body, fields)
		c.AbortWithStatusJSON(status, gin.H{"type": "error", "error": body})
	case openAIProtocol:
		body := gin.H{"message": message, "type": errType, "code": errType}
		mergeFields(body, fields)
		c.AbortWithStatusJSON(status, gin.H{"error": body})
	default:
		c.AbortWithStatusJSON(status, gin.H{"error": message, "error_code": errType})
	}
}

func mergeFields(body, fields gin.H) {
	for k, v := range fields {
		body[k] = v
	}
}
