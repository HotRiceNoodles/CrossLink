package handler

import (
	"regexp"
	"strings"
)

// What must not reach a client in an upstream's message: where the operator's
// network is, and what opens it. Upstreams and the proxies in front of them
// write both into their errors — "connect ECONNREFUSED 10.1.2.3:8000", "request
// to http://llm.internal:11434/v1/… failed", a key echoed back by a gateway
// that rejected it — and the message used to be relayed as it came, only cut
// to length.

var clientRedactions = []struct {
	re   *regexp.Regexp
	repl string
}{
	// Addresses: a URL, an IPv4 or IPv6 address, a host name with a port.
	{regexp.MustCompile(`(?i)\bhttps?://[^\s"'<>\\)\]]+`), "[REDACTED_URL]"},
	{regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`), "[REDACTED_IP]"},
	{regexp.MustCompile(`(?i)\b(?:[0-9a-f]{1,4}:){7}[0-9a-f]{1,4}\b|\b[0-9a-f]{1,4}(?::[0-9a-f]{1,4})*::(?:[0-9a-f]{1,4}(?::[0-9a-f]{1,4})*?)?\b`), "[REDACTED_IP]"},
	// An IPv6 address that starts with "::" has no word character for a
	// boundary to sit on: what precedes it must be the start or a separator.
	{regexp.MustCompile(`(^|[^\w:])(::(?:[0-9a-f]{1,4}:)*[0-9a-f]{1,4})\b`), "$1[REDACTED_IP]"},
	{regexp.MustCompile(`(?i)\b(?:localhost|(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}):\d{2,5}\b`), "[REDACTED_HOST]"},
	// Credentials, by what they are called and by what they look like.
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_.*\-]{4,}`), "[REDACTED]"},
	{regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=\-*]{8,}`), "Bearer [REDACTED]"},
	{regexp.MustCompile(`(?i)(\b(?:api[_-]?key|access[_-]?token|auth[_-]?token|secret|password|authorization)\b["']?\s*[:=]\s*["']?)[A-Za-z0-9._~+/=\-*]{8,}`), "$1[REDACTED]"},
	{regexp.MustCompile(`\b(?:AIza[0-9A-Za-z_\-]{30,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{5,}|(?:xox[baprs]|gh[pousr]|hf|glpat|shpat)[-_][A-Za-z0-9_\-]{10,})\b`), "[REDACTED]"},
}

// opaqueToken is any long run of characters without structure — where a key
// without a recognisable prefix hides. Whether it is one is for looksLikeSecret.
var opaqueToken = regexp.MustCompile(`\b[A-Za-z0-9+/_\-]{32,}={0,2}\b`)

// looksLikeSecret says whether an opaque run is more likely a credential than
// an identifier. Identifiers that reach an error message are hex — hashes,
// request ids — or words; a key is mixed-case base64 or base62.
func looksLikeSecret(tok string) bool {
	if len(tok) < 32 {
		return false
	}
	var digit, letter, lower, upper, base64, hexOnly = false, false, false, false, false, true
	for _, c := range tok {
		switch {
		case c >= '0' && c <= '9':
			digit = true
		case c >= 'a' && c <= 'z':
			letter, lower = true, true
		case c >= 'A' && c <= 'Z':
			letter, upper = true, true
		case strings.ContainsRune("+/=", c):
			base64 = true
		}
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			hexOnly = false
		}
	}
	return !hexOnly && digit && letter && (base64 || (lower && upper))
}

// redactForClient takes the addresses and credentials out of a message on its
// way to a client. Everything else is left as the upstream wrote it: a 400
// that names the rejected parameter is the client's to act on.
func redactForClient(msg string) string {
	for _, r := range clientRedactions {
		msg = r.re.ReplaceAllString(msg, r.repl)
	}
	return opaqueToken.ReplaceAllStringFunc(msg, func(tok string) string {
		if looksLikeSecret(tok) {
			return "[REDACTED]"
		}
		return tok
	})
}
