package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Upstream Header / User-Agent policy (Coding/Token Plan pool, design §5).
//
// Plan vendors sit behind dedicated base_urls, and some endpoints (relays,
// private deployments) only accept calls that look like a supported coding
// client. The policy pins the upstream User-Agent and adds identification
// headers per provider, with per-account overrides merged on top. It rides
// the request context and is applied by headerOverrideTransport, the OUTERMOST
// transport layer — above debugTransport, so the debug capture records the
// headers that actually go on the wire.

const (
	// UserAgentDefault keeps net/http's own User-Agent (no header set).
	UserAgentDefault = "default"
	// UserAgentPassthrough forwards the inbound client's User-Agent.
	UserAgentPassthrough = "passthrough"
	// UserAgentOverride pins UserAgentValue.
	UserAgentOverride = "override"
)

const (
	maxUpstreamHeadersPerScope = 16
	maxUpstreamHeaderNameLen   = 128
	maxUpstreamHeaderValueLen  = 1024
	maxUserAgentValueLen       = 512
	maxPassthroughUserAgentLen = 512
)

// UpstreamHeaderPolicy is the merged header policy of ONE upstream call.
type UpstreamHeaderPolicy struct {
	UserAgentMode  string
	UserAgentValue string
	// ExtraHeaders keys are canonicalized; an account's header replaces the
	// provider-level header of the same name.
	ExtraHeaders map[string]string
}

// forbiddenUpstreamHeaders can never be overridden, matched on the canonical
// name:
//   - hop-by-hop / framing headers would corrupt the request;
//   - credential headers are owned by the adapter (it sets Authorization /
//     x-api-key / api-key from the call's apiKey — a policy allowed to replace
//     them could route one account's traffic on another account's credentials);
//   - Accept-Encoding: net/http only decompresses what it asked for itself, and
//     no adapter decodes gzip, so a pinned value breaks every JSON/SSE body;
//   - the W3C trace headers: otelhttp sits INSIDE this layer and re-injects
//     them after the debug capture, so an override would never take effect.
var forbiddenUpstreamHeaders = map[string]bool{
	"Host": true, "Content-Length": true, "Transfer-Encoding": true,
	"Connection": true, "Keep-Alive": true, "Upgrade": true, "Te": true,
	"Trailer": true, "Proxy-Authorization": true, "Proxy-Connection": true,
	"Authorization": true, "Cookie": true, "Set-Cookie": true,
	"Accept-Encoding": true,
	"Traceparent":     true, "Tracestate": true, "Baggage": true,
}

// Credential headers outside the fixed list. The suffix rule mirrors the debug
// layer's redaction (debug/upstream collector): Api-Key does not canonicalize
// to X-Api-Key, and Anthropic-Auth-Token style relay credentials only differ
// by prefix. The fragments catch the remaining credential vocabulary
// (X-Replay-Token, X-Secret, X-Password...). A redirect to another public host
// re-sends every non-standard header, so "looks like a credential" is enough
// to refuse it.
var (
	forbiddenUpstreamHeaderSuffixes  = []string{"-Api-Key", "-Auth-Token", "-Security-Token", "-Access-Key", "-Subscription-Key"}
	forbiddenUpstreamHeaderFragments = []string{"token", "secret", "password", "credential"}
)

// IsForbiddenUpstreamHeader reports whether name is on the override blocklist.
func IsForbiddenUpstreamHeader(name string) bool {
	canon := http.CanonicalHeaderKey(name)
	if forbiddenUpstreamHeaders[canon] {
		return true
	}
	for _, s := range forbiddenUpstreamHeaderSuffixes {
		if strings.HasSuffix(canon, s) || canon == s[1:] {
			return true
		}
	}
	lower := strings.ToLower(canon)
	for _, f := range forbiddenUpstreamHeaderFragments {
		if strings.Contains(lower, f) {
			return true
		}
	}
	return false
}

type upstreamHeaderConfig struct {
	UserAgentMode   string
	UserAgentValue  string
	UpstreamHeaders map[string]string
}

// decodeUpstreamHeaderConfig reads the three policy keys of a provider's
// extra_config. notObject reports an extra_config that is not a JSON object
// at all: that belongs to whichever validator owns the column, and carries no
// policy. A policy key with the wrong SHAPE is this package's error — the
// run-time parser would otherwise drop the whole policy silently.
func decodeUpstreamHeaderConfig(extraConfig []byte) (cfg upstreamHeaderConfig, notObject bool, err error) {
	raw := bytes.TrimSpace(extraConfig)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return cfg, false, nil
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return cfg, true, nil
	}
	if v, ok := top["user_agent_mode"]; ok && !isJSONNull(v) {
		if json.Unmarshal(v, &cfg.UserAgentMode) != nil {
			return cfg, false, fmt.Errorf("user_agent_mode must be a string")
		}
	}
	if v, ok := top["user_agent_value"]; ok && !isJSONNull(v) {
		if json.Unmarshal(v, &cfg.UserAgentValue) != nil {
			return cfg, false, fmt.Errorf("user_agent_value must be a string")
		}
	}
	if v, ok := top["upstream_headers"]; ok && !isJSONNull(v) {
		var headers map[string]json.RawMessage
		if json.Unmarshal(v, &headers) != nil || headers == nil {
			return cfg, false, fmt.Errorf("upstream_headers must be a JSON object of string values")
		}
		for k, hv := range headers {
			var s string
			if isJSONNull(hv) || json.Unmarshal(hv, &s) != nil {
				return cfg, false, fmt.Errorf("upstream_headers: value of %q must be a string", k)
			}
			if cfg.UpstreamHeaders == nil {
				cfg.UpstreamHeaders = make(map[string]string, len(headers))
			}
			cfg.UpstreamHeaders[k] = s
		}
	}
	return cfg, false, nil
}

func isJSONNull(v json.RawMessage) bool {
	return string(bytes.TrimSpace(v)) == "null"
}

// ParseUpstreamHeaderPolicy merges a provider's extra_config with one
// account's extra_headers. Either input may be empty. The result is nil when
// nothing is configured, so the transport can take its zero-allocation path.
// A policy key that cannot be decoded is an error: the caller drops the policy
// rather than guessing (write-time validation keeps such rows out of the
// database).
func ParseUpstreamHeaderPolicy(providerExtraConfig, accountHeaders []byte) (*UpstreamHeaderPolicy, error) {
	cfg, _, err := decodeUpstreamHeaderConfig(providerExtraConfig)
	if err != nil {
		return nil, fmt.Errorf("extra_config: %w", err)
	}
	p := &UpstreamHeaderPolicy{
		UserAgentMode:  cfg.UserAgentMode,
		UserAgentValue: cfg.UserAgentValue,
	}
	for k, v := range cfg.UpstreamHeaders {
		if p.ExtraHeaders == nil {
			p.ExtraHeaders = make(map[string]string, len(cfg.UpstreamHeaders))
		}
		p.ExtraHeaders[http.CanonicalHeaderKey(k)] = v
	}
	if len(accountHeaders) > 0 {
		var acct map[string]string
		if err := json.Unmarshal(accountHeaders, &acct); err != nil {
			return nil, fmt.Errorf("decode extra_headers: %w", err)
		}
		for k, v := range acct {
			if p.ExtraHeaders == nil {
				p.ExtraHeaders = make(map[string]string, len(acct))
			}
			p.ExtraHeaders[http.CanonicalHeaderKey(k)] = v
		}
	}
	if p.UserAgentMode == "" || p.UserAgentMode == UserAgentDefault {
		p.UserAgentMode, p.UserAgentValue = "", ""
	}
	if p.isEmpty() {
		return nil, nil
	}
	return p, nil
}

func (p *UpstreamHeaderPolicy) isEmpty() bool {
	return p == nil || (p.UserAgentMode == "" && len(p.ExtraHeaders) == 0)
}

// ValidateUpstreamHeaderConfig is the write-half for providers.extra_config:
// same rules the transport enforces at run time, checked before a row is
// persisted so a bad policy never reaches the dispatch path.
func ValidateUpstreamHeaderConfig(extraConfig []byte) error {
	cfg, notObject, err := decodeUpstreamHeaderConfig(extraConfig)
	if notObject {
		return nil // malformed extra_config as a whole is not this validator's lane
	}
	if err != nil {
		return err
	}
	if err := validateUserAgent(cfg.UserAgentMode, cfg.UserAgentValue); err != nil {
		return err
	}
	return validateUpstreamHeaders(cfg.UpstreamHeaders)
}

// ValidateUpstreamAccountHeaders is ValidateUpstreamHeaderConfig's counterpart
// for provider_accounts.extra_headers (headers only, no User-Agent).
func ValidateUpstreamAccountHeaders(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	var headers map[string]string
	if err := json.Unmarshal(raw, &headers); err != nil {
		return fmt.Errorf("extra_headers must be a JSON object of string values")
	}
	return validateUpstreamHeaders(headers)
}

func validateUserAgent(mode, value string) error {
	switch mode {
	case "", UserAgentDefault:
		return nil
	case UserAgentPassthrough:
		return nil
	case UserAgentOverride:
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("user_agent_value is required when user_agent_mode is %q", UserAgentOverride)
		}
		if len(value) > maxUserAgentValueLen {
			return fmt.Errorf("user_agent_value must be at most %d characters", maxUserAgentValueLen)
		}
		if !validUpstreamHeaderValue(value) {
			return fmt.Errorf("user_agent_value contains invalid characters")
		}
		return nil
	default:
		return fmt.Errorf("user_agent_mode: unknown value %q (allowed: %s, %s, %s)", mode, UserAgentDefault, UserAgentPassthrough, UserAgentOverride)
	}
}

func validateUpstreamHeaders(headers map[string]string) error {
	if len(headers) > maxUpstreamHeadersPerScope {
		return fmt.Errorf("upstream headers: at most %d headers per provider or account", maxUpstreamHeadersPerScope)
	}
	for k, v := range headers {
		if !validUpstreamHeaderName(k) {
			return fmt.Errorf("upstream headers: %q is not a valid header name", k)
		}
		if IsForbiddenUpstreamHeader(k) {
			return fmt.Errorf("upstream headers: %q is a credential or hop-by-hop header and cannot be overridden", http.CanonicalHeaderKey(k))
		}
		if len(v) > maxUpstreamHeaderValueLen {
			return fmt.Errorf("upstream headers: value of %q must be at most %d characters", k, maxUpstreamHeaderValueLen)
		}
		if !validUpstreamHeaderValue(v) {
			return fmt.Errorf("upstream headers: value of %q contains invalid characters", k)
		}
	}
	return nil
}

// validUpstreamHeaderName implements the RFC 7230 token rule for field names.
func validUpstreamHeaderName(s string) bool {
	if s == "" || len(s) > maxUpstreamHeaderNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isHeaderTchar(s[i]) {
			return false
		}
	}
	return true
}

func isHeaderTchar(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// validUpstreamHeaderValue accepts HTAB, SP, VCHAR and obs-text — anything
// else (CR, LF, NUL, other controls) is a header-injection attempt.
func validUpstreamHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == '\t' || (b >= 0x20 && b != 0x7f) {
			continue
		}
		return false
	}
	return true
}

// ── context plumbing ──

type upstreamHeadersCtxKey struct{}

type clientUserAgentCtxKey struct{}

// ContextWithUpstreamHeaders attaches a policy to the attempt context.
func ContextWithUpstreamHeaders(ctx context.Context, p *UpstreamHeaderPolicy) context.Context {
	if p == nil || p.isEmpty() {
		return ctx
	}
	return context.WithValue(ctx, upstreamHeadersCtxKey{}, p)
}

// UpstreamHeadersFrom returns the policy the attempt context carries, or nil
// when the route has none.
func UpstreamHeadersFrom(ctx context.Context) *UpstreamHeaderPolicy {
	p, _ := ctx.Value(upstreamHeadersCtxKey{}).(*UpstreamHeaderPolicy)
	return p
}

// ContextWithClientUserAgent records the inbound client's User-Agent for
// passthrough mode. Set once per request by the gateway middleware; absent on
// admin paths, where passthrough degrades to the default UA.
func ContextWithClientUserAgent(ctx context.Context, ua string) context.Context {
	ua = sanitizePassthroughUserAgent(ua)
	if ua == "" {
		return ctx
	}
	return context.WithValue(ctx, clientUserAgentCtxKey{}, ua)
}

// ClientUserAgentFrom returns the inbound client's User-Agent the request
// context carries (already sanitized), or "" when it has none.
func ClientUserAgentFrom(ctx context.Context) string {
	ua, _ := ctx.Value(clientUserAgentCtxKey{}).(string)
	return ua
}

// sanitizePassthroughUserAgent strips control characters and bounds the
// length: the value comes straight off the inbound request and is about to be
// written into an upstream header.
func sanitizePassthroughUserAgent(ua string) string {
	var b strings.Builder
	b.Grow(len(ua))
	for i := 0; i < len(ua) && b.Len() < maxPassthroughUserAgentLen; i++ {
		c := ua[i]
		if c == '\t' || (c >= 0x20 && c != 0x7f) {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// ── headerOverrideTransport ──

// headerOverrideTransport applies the context's UpstreamHeaderPolicy to the
// outgoing request. Without a policy it forwards the request untouched.
type headerOverrideTransport struct {
	base http.RoundTripper
}

func (t *headerOverrideTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	p := UpstreamHeadersFrom(req.Context())
	if p == nil {
		return t.base.RoundTrip(req)
	}
	// Clone before mutating: the adapter's request object is not ours to
	// change, and it may be replayed by provider.WithRetry.
	out := req.Clone(req.Context())
	switch p.UserAgentMode {
	case UserAgentPassthrough:
		if ua := ClientUserAgentFrom(req.Context()); ua != "" {
			out.Header.Set("User-Agent", ua)
		}
	case UserAgentOverride:
		out.Header.Set("User-Agent", p.UserAgentValue)
	}
	for k, v := range p.ExtraHeaders {
		if IsForbiddenUpstreamHeader(k) {
			continue // run-time defense: write-time validation already rejects it
		}
		out.Header.Set(k, v)
	}
	return t.base.RoundTrip(out)
}
