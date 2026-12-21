package router

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// SessionAffinity remembers, in Redis, where a conversation's state lives so
// that a later turn of it goes back there. Two kinds of record:
//
//   - a response id the gateway handed out (/v1/responses raw passthrough,
//     previous_response_id): which upstream issued it and to which API key.
//     The upstream stores the conversation under the OPERATOR's credential,
//     so without the key any holder of the id could continue somebody else's
//     conversation. ResponseOf is what lets the handler refuse that.
//   - a session id the client named (X-Session-ID): the upstream that served
//     it last. Routing only. A session belongs to the API key that named
//     it — two keys using one value are two sessions, and neither pins the
//     other's routing.
type SessionAffinity struct {
	rdb *redis.Client
}

const (
	sessionTTL = time.Hour
	// responseTTL is how long a response id is remembered. The upstream keeps
	// a stored response for about thirty days; seven covers the conversations
	// that resume after days apart and bounds what a busy gateway leaves in
	// Redis. A record is renewed while the conversation goes on.
	responseTTL = 7 * 24 * time.Hour
	// maxIdentifierLen bounds what may become a Redis key. An id is short; a
	// header of any other length is not stored as sent.
	maxIdentifierLen = 256
)

// ErrResponseUnknown is what ResponseOf reports for an id this gateway has no
// record of: never issued here, issued before records were kept, or not
// continued within responseTTL.
var ErrResponseUnknown = errors.New("response not known to this gateway")

// Enabled reports whether there is a store to ask. nil-safe.
func (s *SessionAffinity) Enabled() bool { return s != nil && s.rdb != nil }

// keepable reports whether an identifier may be stored.
func keepable(id string) bool { return id != "" && len(id) <= maxIdentifierLen }

func NewSessionAffinity(rdb *redis.Client) *SessionAffinity {
	return &SessionAffinity{rdb: rdb}
}

func (s *SessionAffinity) ResolveSession(ctx context.Context, owner int64, sessionID string) string {
	if !s.Enabled() || !keepable(sessionID) {
		return ""
	}
	key := sessionKey(owner, sessionID)
	val, err := s.rdb.Get(ctx, key).Result()
	if err != nil {
		return ""
	}
	// Renew TTL on access to prevent mid-session provider switch
	s.rdb.Expire(ctx, key, sessionTTL)
	return val
}

// BindSession pins the session that API key owner named to providerName. A
// key that carried none is 0.
func (s *SessionAffinity) BindSession(ctx context.Context, owner int64, sessionID, providerName string) {
	if !s.Enabled() || !keepable(sessionID) {
		return
	}
	if err := s.rdb.Set(ctx, sessionKey(owner, sessionID), providerName, sessionTTL).Err(); err != nil {
		slog.Warn("bind session failed", "session_id", sessionID, "error", err)
	}
}

type responseRecord struct {
	Provider string `json:"p"`
	Owner    int64  `json:"o"`
}

// BindResponse records a response id the gateway has just handed out: the
// upstream that issued it and the API key it was handed to (0 when the
// request carried none).
func (s *SessionAffinity) BindResponse(ctx context.Context, id, providerName string, owner int64) {
	if !s.Enabled() || !keepable(id) {
		return
	}
	data, err := json.Marshal(responseRecord{Provider: providerName, Owner: owner})
	if err != nil {
		return
	}
	if err := s.rdb.Set(ctx, "response:"+id, data, responseTTL).Err(); err != nil {
		slog.Warn("bind response failed", "response_id", id, "error", err)
	}
}

// ResponseOf looks a response id up: the upstream that issued it and the key
// it was handed to. The error is ErrResponseUnknown when there is no record;
// any other error means the store could not answer.
func (s *SessionAffinity) ResponseOf(ctx context.Context, id string) (providerName string, owner int64, err error) {
	if !s.Enabled() || !keepable(id) {
		return "", 0, ErrResponseUnknown
	}
	key := "response:" + id
	data, err := s.rdb.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return "", 0, ErrResponseUnknown
	}
	if err != nil {
		return "", 0, err
	}
	var rec responseRecord
	if json.Unmarshal(data, &rec) != nil {
		return "", 0, ErrResponseUnknown
	}
	s.rdb.Expire(ctx, key, responseTTL)
	return rec.Provider, rec.Owner, nil
}

// PinProvider moves the route of providerName to the front of the chain. A
// name nothing in the chain serves, or none at all, leaves it as routed.
func PinProvider(routes []*RouteResult, providerName string) []*RouteResult {
	if providerName == "" {
		return routes
	}
	for i, r := range routes {
		if r.Provider.Name() == providerName {
			reordered := make([]*RouteResult, 0, len(routes))
			reordered = append(reordered, routes[i])
			reordered = append(reordered, routes[:i]...)
			reordered = append(reordered, routes[i+1:]...)
			return reordered
		}
	}
	return routes
}

func ApplySessionAffinity(ctx context.Context, owner int64, sessionID string, routes []*RouteResult, sa *SessionAffinity) []*RouteResult {
	if sessionID == "" || sa == nil {
		return routes
	}
	return PinProvider(routes, sa.ResolveSession(ctx, owner, sessionID))
}

// sessionKey is where the session that key owner named is kept.
func sessionKey(owner int64, sessionID string) string {
	return "session:" + strconv.FormatInt(owner, 10) + ":" + sessionID
}
