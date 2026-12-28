package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type ErrorType string

const (
	ErrorRateLimit  ErrorType = "rate_limit"
	ErrorAuth       ErrorType = "auth"
	ErrorNotFound   ErrorType = "not_found"
	ErrorBadRequest ErrorType = "bad_request"
	ErrorServer     ErrorType = "server"
	ErrorNetwork    ErrorType = "network"
	ErrorTimeout    ErrorType = "timeout"
	ErrorQuota      ErrorType = "quota"
)

// ProviderError carries the upstream HTTP status code and error type.
type ProviderError struct {
	StatusCode int
	Message    string
	ErrorType  ErrorType
	Code       string
	Type       string
	// Param is the upstream error.param (OpenAI convention): the request
	// field the upstream rejected, e.g. "max_tokens". The most direct
	// locator for diagnosing a 400 (error observability L1.5).
	Param string
	// RetryAfter is the upstream's backoff hint clamped to 5 minutes. It feeds
	// provider.WithRetry and the client-facing Retry-After header, which must
	// stay short.
	RetryAfter time.Duration
	// RawRetryAfter is the same hint WITHOUT the 5-minute clamp. A plan vendor
	// answering 429 with "retry in 2h" is reporting a usage-window limit, not a
	// burst — the clamp hid that signal entirely.
	RawRetryAfter time.Duration
	// RateLimitReset is the earliest FUTURE window-reset instant advertised by
	// the response's rate-limit headers; RateLimitWindow names the window when
	// the header did ("5h" / "7d" — Anthropic's unified subscription headers).
	// Zero unless the response was a 429: the standard API's per-minute reset
	// headers ride EVERY response and say nothing about exhaustion on their own.
	RateLimitReset  time.Time
	RateLimitWindow string
	// RawBody is the first 4KB of the error body. Vendors disagree on the
	// envelope, so operator-written quota patterns may need the original text.
	RawBody string
	// UpstreamMessage is the upstream's message exactly as it wrote it, without
	// the gateway's "provider ..." label. Client recovery in agent clients
	// (Claude Code's capability-rejection retry) matches on this wording, so
	// handlers return it verbatim for upstream 4xx responses.
	UpstreamMessage string
	// ShouldRetry is the upstream's x-should-retry header ("true"/"false"),
	// nil when absent. Clients such as Claude Code read it as one input when
	// deciding whether to retry, so the handlers pass it through.
	ShouldRetry *bool
	// InSuccessBody: the upstream answered 2xx and put this error in the body
	// instead of a response (see ErrorInSuccessBody). StatusCode is then the
	// status the error is treated as — the one its type and code name — not the
	// one the upstream sent.
	InSuccessBody bool
}

func (e *ProviderError) Error() string {
	return e.Message
}

// WireStatus is the HTTP status the upstream really sent with this error —
// 200 for one it put inside a success body (InSuccessBody), StatusCode for
// every other. StatusCode itself is then the status the error is treated as,
// which is what classification must read; a ledger row must say what happened.
func (e *ProviderError) WireStatus() int {
	if e.InSuccessBody {
		return http.StatusOK
	}
	return e.StatusCode
}

// errorEnvelope decodes the three error shapes seen in the wild:
//
//	OpenAI / Anthropic / Zhipu / Volcengine   {"error":{"message","type","code"}}
//	DashScope (Bailian)                       {"code":"...","message":"..."}
//	MiniMax                                   {"base_resp":{"status_code":1002,"status_msg":"..."}}
//
// The code fields are `any` on purpose: vendors emit both "1308" and 1308, and
// a string-typed field silently comes back empty for the numeric form.
type errorEnvelope struct {
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Param   string `json:"param"`
	} `json:"error"`
	Code     any    `json:"code"`
	Message  string `json:"message"`
	Type     string `json:"type"`
	BaseResp *struct {
		StatusCode any    `json:"status_code"`
		StatusMsg  string `json:"status_msg"`
	} `json:"base_resp"`
}

func codeToString(v any) string {
	switch c := v.(type) {
	case string:
		return strings.TrimSpace(c)
	case float64:
		return strconv.FormatFloat(c, 'f', -1, 64)
	case json.Number:
		return c.String()
	}
	return ""
}

// code prefers the nested envelope. The top-level and base_resp forms also
// carry success markers on some gateways (code 0 / 200 next to an error
// message), which identify nothing and are dropped.
func (e errorEnvelope) code() string {
	if e.Error != nil {
		if c := codeToString(e.Error.Code); c != "" {
			return c
		}
	}
	if c := codeToString(e.Code); c != "" && c != "0" && c != "200" {
		return c
	}
	if e.BaseResp != nil {
		if c := codeToString(e.BaseResp.StatusCode); c != "" && c != "0" {
			return c
		}
	}
	return ""
}

func (e errorEnvelope) message() string {
	if e.Error != nil && e.Error.Message != "" {
		return e.Error.Message
	}
	if e.Message != "" {
		return e.Message
	}
	if e.BaseResp != nil {
		return e.BaseResp.StatusMsg
	}
	return ""
}

func (e errorEnvelope) typ() string {
	if e.Error != nil && e.Error.Type != "" {
		return e.Error.Type
	}
	return e.Type
}

func (e errorEnvelope) param() string {
	if e.Error != nil {
		return e.Error.Param
	}
	return ""
}

// rawErrorBodyLimit bounds RawBody: it exists for pattern matching and the
// admin view, not for replaying megabyte HTML error pages.
const rawErrorBodyLimit = 4 << 10

// maxRawRetryAfter bounds an untrusted time hint so a buggy or hostile upstream
// cannot park an account for an absurd time.
const maxRawRetryAfter = 30 * 24 * time.Hour

func parseProviderError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1 MB cap
	return ErrorFromResponse(resp.StatusCode, body, resp.Header)
}

// ErrorFromResponse is the error of an upstream refusal for a caller that
// read the answer itself — the /v1/responses raw passthrough gets the status
// and the unread body back, not the http.Response. header is the upstream's
// response header, nil when the caller has none.
func ErrorFromResponse(statusCode int, body []byte, header http.Header) *ProviderError {
	var env errorEnvelope
	_ = json.Unmarshal(body, &env)

	msg := env.message()
	if msg == "" {
		msg = string(body)
	}

	var label string
	var et ErrorType
	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		label = "provider auth failed"
		et = ErrorAuth
	case http.StatusTooManyRequests:
		label = "provider rate limited"
		et = ErrorRateLimit
	case http.StatusBadRequest:
		label = "provider bad request"
		et = ErrorBadRequest
	case http.StatusNotFound:
		label = "provider not found"
		et = ErrorNotFound
	case http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		// The upstream refused the request as sent (too large, a media type
		// it does not read, a field it cannot process). They were typed
		// "server", which retried a request that could not succeed and filed
		// it as the provider's failure.
		label = fmt.Sprintf("provider request rejected (%d)", statusCode)
		et = ErrorBadRequest
	default:
		label = fmt.Sprintf("provider error (%d)", statusCode)
		et = ErrorServer
	}

	pe := &ProviderError{
		StatusCode:      statusCode,
		Message:         fmt.Sprintf("%s: %s", label, msg),
		UpstreamMessage: msg,
		ErrorType:       et,
		Code:            env.code(),
		Type:            env.typ(),
		Param:           env.param(),
		RawBody:         string(body),
	}
	if sr := strings.ToLower(strings.TrimSpace(header.Get("x-should-retry"))); sr == "true" || sr == "false" {
		v := sr == "true"
		pe.ShouldRetry = &v
	}
	if len(pe.RawBody) > rawErrorBodyLimit {
		pe.RawBody = pe.RawBody[:rawErrorBodyLimit]
	}

	now := time.Now()
	// Parse Retry-After header (rate-limit, 503, and other retryable errors)
	if ra, ok := parseRetryAfter(header.Get("Retry-After"), now); ok {
		pe.RawRetryAfter = ra
		if ra > 300*time.Second {
			ra = 300 * time.Second
		}
		pe.RetryAfter = ra
	}
	// Window resets only on a 429 — see RateLimitReset.
	if statusCode == http.StatusTooManyRequests {
		pe.RateLimitReset, pe.RateLimitWindow = earliestFutureReset(header, now)
	}

	return pe
}

// ErrorInSuccessBody is the error of an upstream that answered 2xx with an error
// in the body instead of a response — a gateway that relays its backend's
// failure under its own 200, a vendor whose errors come back as 200. Read
// without it, such an answer is booked as an empty success: nothing to see for
// the client, zero tokens for the ledger, the route healthy and never failed
// over.
//
// It is nil for a body that is a response. An error is the "error" member the
// OpenAI, Anthropic and Zhipu shapes carry (an object or a text, not null or
// empty). It is typed as if the upstream had sent the status its type and code
// name (see embeddedErrorStatus): a verdict on the request stays the client's
// to act on, everything else is this route's failure.
func ErrorInSuccessBody(body []byte, header http.Header) *ProviderError {
	var probe struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return nil
	}
	if member := strings.TrimSpace(string(probe.Error)); member == "" || member == "null" || member == `""` || member == "{}" {
		return nil
	}
	return errorInSuccessBody(body, header)
}

// ResponsesErrorInSuccessBody is ErrorInSuccessBody for the body of a
// Responses API answer, which carries errors two ways. An object of type
// "error" is an error. A response object whose status is "failed" is a
// response — it carries its error inside, for the client to read — and is left
// alone.
func ResponsesErrorInSuccessBody(body []byte, header http.Header) *ProviderError {
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(body, &probe) != nil || !strings.EqualFold(strings.TrimSpace(probe.Type), "error") {
		return nil
	}
	return errorInSuccessBody(body, header)
}

func errorInSuccessBody(body []byte, header http.Header) *ProviderError {
	var env errorEnvelope
	_ = json.Unmarshal(body, &env)
	pe := ErrorFromResponse(embeddedErrorStatus(env.typ(), env.code()), body, header)
	pe.InSuccessBody = true
	pe.Message += " [the upstream sent this error with HTTP 200]"
	return pe
}

// streamFrameError is the error of an upstream's error frame when it is the
// first frame of a 200 stream — the upstream opened the stream only to fail
// the request in it. Typed as if the frame had come under the status its type
// and code name, exactly like an error inside a 200 body.
func streamFrameError(frame []byte) *ProviderError {
	var env errorEnvelope
	_ = json.Unmarshal(frame, &env)
	pe := ErrorFromResponse(embeddedErrorStatus(env.typ(), env.code()), frame, nil)
	pe.InSuccessBody = true
	pe.Message += " [the upstream sent this error inside a 200 stream]"
	return pe
}

// embeddedErrorStatus is the status an error sent inside a 2xx body is treated
// as: the one its type and code name, so it is classified, failed over, held
// against the route or relayed to the client exactly as it would have been
// under that status. An error that names none of them is the upstream's own
// failure.
func embeddedErrorStatus(typ, code string) int {
	t := strings.ToLower(strings.TrimSpace(typ + " " + code))
	switch {
	case strings.Contains(t, "rate_limit"), strings.Contains(t, "rate limit"), strings.Contains(t, "throttl"),
		strings.Contains(t, "quota"), strings.Contains(t, "too_many_requests"),
		t == "requests", t == "tokens":
		return http.StatusTooManyRequests
	case strings.Contains(t, "permission"), strings.Contains(t, "forbidden"), strings.Contains(t, "access_denied"),
		strings.Contains(t, "access denied"):
		return http.StatusForbidden
	case strings.Contains(t, "auth"), strings.Contains(t, "api_key"), strings.Contains(t, "api key"),
		strings.Contains(t, "unauthorized"), strings.Contains(t, "credential"):
		return http.StatusUnauthorized
	case strings.Contains(t, "not_found"):
		return http.StatusNotFound
	case strings.Contains(t, "too_large"), strings.Contains(t, "payload"):
		return http.StatusRequestEntityTooLarge
	case strings.Contains(t, "invalid_request"), strings.Contains(t, "validation"), strings.Contains(t, "bad_request"),
		strings.Contains(t, "invalid_param"), strings.Contains(t, "context_length"), strings.Contains(t, "content_filter"),
		strings.Contains(t, "content_policy"), strings.Contains(t, "param"):
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}

// parseRetryAfter accepts delay-seconds and HTTP-date forms and returns the
// (bounded) delay. Non-positive and unparsable values report ok=false.
func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs <= 0 {
			return 0, false
		}
		return boundHint(time.Duration(secs) * time.Second), true
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := t.Sub(now); d > 0 {
			return boundHint(d), true
		}
	}
	return 0, false
}

func boundHint(d time.Duration) time.Duration {
	if d > maxRawRetryAfter {
		return maxRawRetryAfter
	}
	return d
}

// rateLimitResetHeaders lists, with their window tag, the headers that
// advertise when a usage window resets. The unified pair belongs to Claude
// subscription endpoints; the anthropic-ratelimit-* family is the standard
// API's per-minute windows; the x-ratelimit family is the OpenRouter-style
// convention. Lookup is case-insensitive (http.Header.Get canonicalizes).
var rateLimitResetHeaders = []struct{ name, window string }{
	{"Anthropic-Ratelimit-Unified-5h-Reset", "5h"},
	{"Anthropic-Ratelimit-Unified-7d-Reset", "7d"},
	{"Anthropic-Ratelimit-Tokens-Reset", ""},
	{"Anthropic-Ratelimit-Requests-Reset", ""},
	{"Anthropic-Ratelimit-Input-Tokens-Reset", ""},
	{"Anthropic-Ratelimit-Output-Tokens-Reset", ""},
	{"X-Ratelimit-Reset-Tokens", ""},
	{"X-Ratelimit-Reset-Requests", ""},
	{"X-Ratelimit-Reset", ""},
}

// earliestFutureReset picks the soonest reset that is still ahead of us. The
// window that ran out is the one that resets first: a 5h window always resets
// before the weekly one, so cooling until that instant costs one probe if the
// guess was wrong and the weekly window was the real cause.
func earliestFutureReset(h http.Header, now time.Time) (time.Time, string) {
	var best time.Time
	var window string
	for _, rh := range rateLimitResetHeaders {
		t, ok := parseResetTime(h.Get(rh.name), now)
		if !ok || t.Before(now.Add(-time.Minute)) || t.After(now.Add(maxRawRetryAfter)) {
			continue
		}
		if best.IsZero() || t.Before(best) {
			best, window = t, rh.window
		}
	}
	return best, window
}

// parseResetTime reads a reset instant in any of the formats vendors use:
// Unix seconds, Unix milliseconds, RFC 3339, "2006-01-02 15:04:05" (UTC),
// HTTP-date, or a relative Go duration ("90s", "2h15m", "7d").
func parseResetTime(raw string, now time.Time) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if n > 1_000_000_000_000 {
			return time.UnixMilli(n), true
		}
		return time.Unix(n, 0), true
	}
	if d, ok := parseDurationLike(raw); ok {
		return now.Add(d), true
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", http.TimeFormat} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// parseDurationLike extends time.ParseDuration with a "d" (day) suffix.
func parseDurationLike(raw string) (time.Duration, bool) {
	if n, err := strconv.ParseFloat(strings.TrimSuffix(raw, "d"), 64); err == nil && strings.HasSuffix(raw, "d") {
		if n > 0 {
			return boundHint(time.Duration(n * float64(24*time.Hour))), true
		}
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false
	}
	return boundHint(d), true
}

func ClassifyError(err error) ErrorType {
	if err == nil {
		return ""
	}
	var pe *ProviderError
	if errors.As(err, &pe) {
		return pe.ErrorType
	}
	// Client-initiated cancellations are not provider errors
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ""
	}
	// Distinguish timeout from other network errors
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return ErrorTimeout
		}
		return ErrorNetwork
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return ErrorNetwork
	}
	return "" // unknown errors are not retryable
}

func IsRetryableError(err error) bool {
	switch ClassifyError(err) {
	case ErrorAuth, ErrorNotFound, ErrorBadRequest:
		return false
	case "":
		return false // context.Canceled or nil
	default:
		return true
	}
}

// AttemptTimeout reports a failure caused by a deadline rather than by an
// answer: the attempt's own context expired, a transport timeout fired (the
// stream transport's header timeout, an adapter's client timeout — on Go
// 1.23+ those answer context.DeadlineExceeded too), or an adapter ran out of
// a deadline of its own and said so with a timeout-typed ProviderError — the
// async image poll bridge, whose budget is not the request's context. It
// cannot tell a client that went away from a route that kept the gateway
// waiting; the caller can, by looking at the request's own context.
func AttemptTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var pe *ProviderError
	if errors.As(err, &pe) && pe.ErrorType == ErrorTimeout {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// AttemptFailureType types a failed attempt that ClassifyError leaves untyped
// although the request itself is still live — which is the caller's to check.
// ClassifyError reads every cancellation as a client going away and every
// unknown error as nobody's; but while the request is live, the attempt
// failed on the gateway's side of the wire: a route that did not answer in
// time (timeout), one whose connection broke (network), or one that answered
// 200 with a body the gateway could not read (server).
func AttemptFailureType(err error) ErrorType {
	if AttemptTimeout(err) {
		return ErrorTimeout
	}
	if errors.Is(err, context.Canceled) {
		return ErrorNetwork
	}
	return ErrorServer
}

// RequestRejection reports whether err is an upstream's 4xx verdict on the
// request itself — malformed JSON, an unknown parameter, an attachment it
// cannot read, a response id the client made up — rather than on the route.
// Such an answer is the client's to act on: the next node of a chain would
// give the same one, and holding it against the provider would let one
// client open a circuit for everybody. err may wrap the *ProviderError: the
// /v1/messages path hands its errors on wrapped.
//
// 400, 413, 415 and 422 qualify unless the body blames the model (see
// ModelMissing) or says the prompt does not fit this model's window (see
// ContextLengthRejected). A 404 qualifies only when it names, in the
// request-error vocabulary, a resource other than the model — Responses'
// previous_response_not_found — because on its own a 404 is how upstreams say
// the model does not exist. An answer that is not a JSON object is no verdict
// either: a proxy's block page says nothing about the request.
func RequestRejection(err error) bool {
	var pe *ProviderError
	if !errors.As(err, &pe) || ModelMissing(pe) {
		return false
	}
	if !verdictBody(pe.RawBody) {
		return false
	}
	switch pe.StatusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return true
	case http.StatusNotFound:
		return strings.EqualFold(pe.Type, "invalid_request_error") && pe.Code != ""
	}
	return false
}

// ProxyPage reports whether an upstream's 400, 403, 413, 415 or 422 is a page
// from something in front of its API — a proxy's or a WAF's block notice,
// nginx's "413 Request Entity Too Large" — rather than the API's own JSON.
// Such an answer is no verdict at all: not on the request, which the API never
// saw, and not on the credential, which the page says nothing about. What
// tripped it may well be one client's payload, which is why it must not be
// held against the route the way a dead key is; and the node behind that proxy
// is not the only one that could serve the request, which is why the chain
// moves on. A 401 is not a page whatever words it comes in: a refused
// credential is a fact about the route. An empty body is not one either (see
// verdictBody). err may wrap the *ProviderError.
func ProxyPage(err error) bool {
	var pe *ProviderError
	if !errors.As(err, &pe) {
		return false
	}
	switch pe.StatusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return !verdictBody(pe.RawBody)
	}
	return false
}

// verdictBody reports whether an upstream's answer is the JSON object an API
// writes when it refuses a request. Anything else — a proxy's HTML page — is
// no verdict on the request. An empty body says nothing either way and is
// taken as the status it came with.
func verdictBody(body string) bool {
	body = strings.TrimLeft(body, " \t\r\n\xef\xbb\xbf")
	return body == "" || body[0] == '{'
}

// ContextLengthRejected reports whether an upstream's verdict on the request
// says the prompt does not fit the model's context window. Unlike the other
// verdicts it is relative to the model, not to the request as such: the next
// node of a chain, with a larger window, may well carry it.
func ContextLengthRejected(err error) bool {
	var pe *ProviderError
	if !errors.As(err, &pe) || !RequestRejection(pe) {
		return false
	}
	if pe.Code == "context_length_exceeded" {
		return true
	}
	msg := strings.ToLower(pe.UpstreamMessage + " " + pe.Message)
	for _, m := range contextLengthMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	// The weak wordings answer a request at fault as readily as an over-long
	// prompt — a max_tokens over the model's cap, an image over a size limit —
	// and the verdict now moves the whole prompt on to every node of the chain.
	// They count only when the upstream names no other parameter as the one
	// at fault.
	if namesOtherParameter(pe) {
		return false
	}
	for _, m := range contextLengthWeakMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

// namesOtherParameter reports whether the upstream's verdict names, in param,
// a field of the request other than the prompt itself.
func namesOtherParameter(pe *ProviderError) bool {
	switch p := strings.ToLower(strings.TrimSpace(pe.Param)); p {
	case "", "messages", "input", "prompt", "tools", "system":
		return false
	default:
		return true
	}
}

// contextLengthMarkers are the wordings openai-protocol and third-party
// upstreams use for "the prompt does not fit the context window", matched as
// lowercase substrings of the upstream message, alongside the OpenAI error
// code. Anthropic's own "prompt is too long" is recognized by clients natively
// but is listed too, so the token is added uniformly.
var contextLengthMarkers = []string{
	"context_length_exceeded",
	"context length",
	"context window",
	"context limit",
	"prompt is too long",
	"input is too long",
	"too long for requested model",
	"exceeds the context",
	"max context",
	"上下文长度",
	"上下文上限",
	"输入过长",
	"超出上下文",
}

// contextLengthWeakMarkers are wordings an over-long prompt and a request at
// fault share; see ContextLengthRejected.
var contextLengthWeakMarkers = []string{
	"exceeds the maximum",
	"token limit",
}

// ModelMissing reports whether an upstream's 4xx blames the model. OpenAI
// answers an unknown model with 404 + model_not_found; others dress it as the
// 400 a request mistake would also get — Zhipu's 1211, DeepSeek's "Model Not
// Exist", and Zhipu's "invalid params, unknown model" behind the bare 2013.
// However it is spelled it is a fact about this route that the next node may
// not share, so a chain must fail over on it and a circuit may open on it.
func ModelMissing(pe *ProviderError) bool {
	if pe == nil {
		return false
	}
	if strings.EqualFold(pe.Param, "model") {
		return true
	}
	if modelMissingCode.MatchString(strings.ToLower(pe.Code + " " + pe.Type)) {
		return true
	}
	// Zhipu's 1211 is "模型不存在，请检查模型代码" and nothing else. Its 2013
	// is a plain "invalid params": the same code answers any bad parameter,
	// so it counts only when the wording says the model is the problem.
	if strings.TrimSpace(pe.Code) == "1211" {
		return true
	}
	// ErrorFromResponse keeps the upstream's wording apart; an error built by
	// hand (a test double, an adapter) may only carry the labelled message.
	text := pe.UpstreamMessage
	if text == "" {
		text = pe.Message
	}
	return modelMissingMessage.MatchString(text)
}

var (
	// modelMissingCode reads a code or type: model_not_found, model_not_exist,
	// model_deprecated, unknown_model.
	modelMissingCode = regexp.MustCompile(`(?:unknown|invalid|deprecated|nonexistent)_model|model.*(?:not_?found|not_?exist|not_?available|unavailable|deprecat|unknown|invalid)`)
	// modelMissingMessage reads the upstream's wording for the vendors that
	// spell an unknown model out and give no code.
	modelMissingMessage = regexp.MustCompile(`(?i)(?:unknown|invalid|no such|non-?existent)\s+model` +
		`|\bmodel\b[^.\n]{0,100}?(?:not exist|does not exist|doesn't exist|not found|not available|deprecated|decommissioned|discontinued)` +
		`|not found the model` +
		`|模型[^。\n]{0,60}?(?:不存在|未找到|已下线|已停用|已废弃)`)
)
