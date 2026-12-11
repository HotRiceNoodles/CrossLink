// Package unknownparams counts the request fields the gateway does not model.
//
// Both inbound surfaces are open lists (gateway adaptation plan
// docs/plans/2026-12-09-claude-code-gateway-adaptation.md): an unmodeled
// top-level field or anthropic-beta token is carried, then forwarded to an
// upstream that speaks the inbound's protocol or — across protocols —
// stripped with an audit record. This package is the census of that carry:
// which names clients send, how often each reached an upstream, was stripped,
// or was rejected by the upstream afterwards. Names only, never values.
//
// Storage is one pair of Redis hashes per UTC day, shared by every instance
// and expired after RetentionDays. Without a Redis client every write is a
// no-op and a summary is empty: statistics never fail a request.
package unknownparams

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/crosslink/internal/admission"
	"github.com/crosslink/internal/domain"
	"github.com/redis/go-redis/v9"
)

// Kind separates the two carry surfaces.
const (
	KindParam = "param" // unmodeled top-level request field
	KindBeta  = "beta"  // anthropic-beta token
)

// Shapes of a carried name.
const (
	ShapeScalar = "scalar"
	ShapeObject = "object"
	ShapeArray  = "array"
	ShapeNull   = "null"
	ShapeToken  = "token"
	ShapeMixed  = "mixed" // the per-day overflow row
)

// Limits (plan §8). A request carrying hundreds of fields must not inflate
// the counters, and random names must not grow the per-day cardinality: past
// MaxNamesPerDay a day's new names are counted under one overflow row.
const (
	MaxNamesPerRequest = 20
	MaxNameLength      = 64
	MaxNamesPerDay     = 500
	RetentionDays      = 35

	// DefaultDays is the range a summary covers unless one is asked for.
	DefaultDays = 7
	// maxReportItems bounds one summary's rows (the most-seen first).
	maxReportItems = 500
	// maxRejectionRowsPerDay bounds the per-upstream breakdown of one day:
	// carried names × upstreams, neither of which a client controls, but a
	// bound keeps a bad day from growing a hash without limit.
	maxRejectionRowsPerDay = 20000
	// maxRejectedBy bounds the upstreams listed on one row of a summary.
	maxRejectedBy = 20

	otherName  = "(other)"
	otherKey   = KindParam + ":" + otherName
	otherShape = ShapeMixed
)

// Carried is one unmodeled field or beta token of a request.
type Carried struct {
	Key   string `json:"-"` // identity in Redis: "param:<name>" | "beta:<token>"
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Shape string `json:"shape"`
}

// Item is one carried name's counters: a single request's contribution on the
// write side, a time-range total on the read side. A rejected name is also a
// forwarded one — it reached the upstream, which then refused it. A refused
// name was turned away by the gateway itself (the deny list): it was never
// forwarded, so it counts as seen and refused and nothing else.
type Item struct {
	Carried
	Seen      int64 `json:"seen"`
	Forwarded int64 `json:"forwarded"`
	Stripped  int64 `json:"stripped"`
	Refused   int64 `json:"refused"`
	Rejected  int64 `json:"rejected"`
	// RejectedBy breaks the rejections down by the upstream that refused —
	// which upstream does not take the name is what the operator acts on.
	// Read side only.
	RejectedBy []Rejection `json:"rejected_by,omitempty"`
	// LastSeen is unix seconds; 0 on the write side.
	LastSeen int64 `json:"last_seen"`
}

// Rejection is how many times one upstream refused a carried name.
type Rejection struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Count    int64  `json:"count"`
}

// Summary is the census over a range of days.
type Summary struct {
	Days   int    `json:"days"`
	Total  int    `json:"total"` // distinct names in range
	Params []Item `json:"params"`
}

// CarriedOf lists what a request carried, sorted by key and capped at
// MaxNamesPerRequest so the census is stable for a given body.
func CarriedOf(ext *domain.ProtocolExtensions) []Carried {
	if ext == nil {
		return nil
	}
	var out []Carried
	for name, raw := range ext.RawParams {
		short := truncateName(name)
		out = append(out, Carried{
			Key:   KindParam + ":" + short,
			Name:  short,
			Kind:  KindParam,
			Shape: shapeOf(raw),
		})
	}
	if header := ext.Headers["anthropic-beta"]; header != "" {
		for _, tok := range admission.ParseBetaTokens(header) {
			name := truncateName(tok)
			out = append(out, Carried{Key: KindBeta + ":" + name, Name: name, Kind: KindBeta, Shape: ShapeToken})
		}
	}
	if len(out) < 2 {
		return out // nil, empty or a single row: already in order
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	if len(out) > MaxNamesPerRequest {
		out = out[:MaxNamesPerRequest]
	}
	return out
}

// truncateName bounds a name; the cut never splits a rune.
func truncateName(s string) string {
	if len(s) <= MaxNameLength {
		return s
	}
	s = s[:MaxNameLength]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// shapeOf classifies a raw JSON value by its first significant byte.
func shapeOf(raw json.RawMessage) string {
	for _, b := range raw {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			return ShapeObject
		case '[':
			return ShapeArray
		case 'n':
			return ShapeNull
		default:
			return ShapeScalar
		}
	}
	return ShapeScalar
}

// observation is one request's record of what happened to its carry.
type observation struct {
	mu        sync.Mutex
	forwarded map[string]bool // key → reached the upstream's wire (true) or stripped (false); absent = no upstream bridged it
	refused   map[string]bool // keys the gateway turned away itself (the deny list)
	// provider and model name the upstream of the LAST bridge call — the one
	// whose answer the client finally got — so a rejection is blamed there.
	provider, model string
	rejection       string // upstream message of the request's final client rejection, "" when none
}

type observationKey struct{}

// With attaches a fresh per-request observation to ctx. The outbound bridge
// and the handler write to it (NoteOutcomes, NoteRejection); whoever owns the
// request reads it back once with Report.
func With(ctx context.Context) context.Context {
	return context.WithValue(ctx, observationKey{}, &observation{})
}

func observationFrom(ctx context.Context) *observation {
	obs, _ := ctx.Value(observationKey{}).(*observation)
	return obs
}

// NoteOutcomes records what the outbound bridge did with the request's carry:
// every unmodeled field and beta token reached the upstream's wire
// (forwarded), or none did (stripped — the upstream speaks another protocol).
// provider and model name that upstream, for the per-upstream breakdown of
// rejections. The last call wins, so a failover chain reports the upstream
// that answered last. A no-op without an observation (direct adapter calls,
// probes).
func NoteOutcomes(ctx context.Context, ext *domain.ProtocolExtensions, forwarded bool, provider, model string) {
	obs := observationFrom(ctx)
	if obs == nil || ext == nil {
		return
	}
	keys := carriedKeys(ext)
	if len(keys) == 0 {
		return
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if obs.forwarded == nil {
		obs.forwarded = make(map[string]bool, len(keys))
	}
	for _, key := range keys {
		obs.forwarded[key] = forwarded
	}
	obs.provider, obs.model = provider, model
}

// NoteRefused records that the gateway itself turned a carried name away —
// the deny list. The name was never sent upstream.
func NoteRefused(ctx context.Context, name string) {
	obs := observationFrom(ctx)
	if obs == nil {
		return
	}
	obs.mu.Lock()
	if obs.refused == nil {
		obs.refused = make(map[string]bool)
	}
	obs.refused[KindParam+":"+truncateName(name)] = true
	obs.mu.Unlock()
}

// NoteRejection records the upstream message of the request's final 400/422.
func NoteRejection(ctx context.Context, msg string) {
	obs := observationFrom(ctx)
	if obs == nil || msg == "" {
		return
	}
	obs.mu.Lock()
	obs.rejection = msg
	obs.mu.Unlock()
}

// carriedKeys enumerates a carry's keys without parsing shapes — the bridge
// calls it on every attempt.
func carriedKeys(ext *domain.ProtocolExtensions) []string {
	var keys []string
	for name := range ext.RawParams {
		keys = append(keys, KindParam+":"+truncateName(name))
	}
	if header := ext.Headers["anthropic-beta"]; header != "" {
		for _, tok := range admission.ParseBetaTokens(header) {
			keys = append(keys, KindBeta+":"+truncateName(tok))
		}
	}
	return keys
}

// Report resolves a request into one row per carried name: seen for each;
// forwarded or stripped for the names an upstream bridged; refused for the
// names the gateway turned away; rejected for the forwarded names the final
// upstream rejection blames, with the upstream that refused them. A rejection
// is attributed to the names its message mentions; one that mentions none of
// them counts against every forwarded name of the request, because the census
// cannot tell which one the upstream refused.
func Report(ctx context.Context, ext *domain.ProtocolExtensions) []Item {
	carried := CarriedOf(ext)
	if len(carried) == 0 {
		return nil
	}
	obs := observationFrom(ctx)
	if obs == nil {
		obs = &observation{}
	}
	return obs.resolve(carried)
}

func (o *observation) resolve(carried []Carried) []Item {
	o.mu.Lock()
	defer o.mu.Unlock()

	msg := strings.ToLower(o.rejection)
	blamed := make(map[string]bool)
	for _, c := range carried {
		if o.forwarded[c.Key] && strings.Contains(msg, strings.ToLower(c.Name)) {
			blamed[c.Key] = true
		}
	}
	countAll := o.rejection != "" && len(blamed) == 0

	items := make([]Item, 0, len(carried))
	for _, c := range carried {
		item := Item{Carried: c, Seen: 1}
		switch {
		case o.refused[c.Key]:
			item.Refused = 1
		default:
			if forwarded, bridged := o.forwarded[c.Key]; bridged {
				if !forwarded {
					item.Stripped = 1
				} else {
					item.Forwarded = 1
					if countAll || blamed[c.Key] {
						item.Rejected = 1
						if o.provider != "" {
							item.RejectedBy = []Rejection{{Provider: o.provider, Model: o.model, Count: 1}}
						}
					}
				}
			}
		}
		items = append(items, item)
	}
	return items
}

// Recorder writes per-day counters to Redis.
//
// One script call adds a request's rows atomically: it enforces the per-day
// name cap and refreshes the expiry, so a day's hashes cannot drift apart
// across instances. Writes run off the request goroutine and are dropped —
// never queued — when Redis is slow or down: the census is diagnostics.
type Recorder struct {
	rdb *redis.Client
	now func() time.Time
}

// NewRecorder returns a Recorder over rdb. A nil rdb disables counting.
func NewRecorder(rdb *redis.Client) *Recorder {
	return &Recorder{rdb: rdb, now: time.Now}
}

// recordSem bounds the write goroutines a burst of carrying requests may
// spawn; beyond it rows are dropped (mirrors the usage-log middleware).
var recordSem = make(chan struct{}, 64)

// recordScript adds rows to one day's hashes.
//
// KEYS[1] names hash:      key → shape (also the per-day registry)
// KEYS[2] counts hash:     "<seen|forwarded|stripped|rejected|refused|last>|<key>" → number
// KEYS[3] rejections hash: "<key>|<provider>|<model>" → number of refusals
// ARGV[1] per-day name cap   ARGV[2] ttl seconds   ARGV[3] now (unix seconds)
// ARGV[4], ARGV[5] the overflow row's key and shape
// ARGV[6] per-day cap on the rejections hash, then one 9-tuple per row:
// key, shape, seen, forwarded, stripped, rejected, refused, provider, model.
var recordScript = redis.NewScript(`
local registry, counts, rejections = KEYS[1], KEYS[2], KEYS[3]
local cap, ttl, now = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3])
local overflow, overflow_shape = ARGV[4], ARGV[5]
local rejection_cap = tonumber(ARGV[6])
local function add(field, key, n)
	if n ~= '0' then redis.call('HINCRBY', counts, field .. '|' .. key, n) end
end
for i = 7, #ARGV, 9 do
	local key, shape = ARGV[i], ARGV[i + 1]
	if key ~= overflow and redis.call('HSETNX', registry, key, shape) == 1
		and redis.call('HLEN', registry) > cap then
		redis.call('HDEL', registry, key)
		key, shape = overflow, overflow_shape
	end
	redis.call('HSET', registry, key, shape)
	add('seen', key, ARGV[i + 2])
	add('forwarded', key, ARGV[i + 3])
	add('stripped', key, ARGV[i + 4])
	add('rejected', key, ARGV[i + 5])
	add('refused', key, ARGV[i + 6])
	redis.call('HSET', counts, 'last|' .. key, now)
	local provider, model = ARGV[i + 7], ARGV[i + 8]
	if ARGV[i + 5] ~= '0' and provider ~= '' then
		local field = key .. '|' .. provider .. '|' .. model
		if redis.call('HEXISTS', rejections, field) == 1
			or redis.call('HLEN', rejections) < rejection_cap then
			redis.call('HINCRBY', rejections, field, ARGV[i + 5])
		end
	end
end
redis.call('EXPIRE', registry, ttl)
redis.call('EXPIRE', counts, ttl)
redis.call('EXPIRE', rejections, ttl)
return 1
`)

// Record adds one request's rows to today's counters. Best effort and
// asynchronous: a failure or a full recorder drops the rows.
func (r *Recorder) Record(items []Item) {
	if r == nil || r.rdb == nil || len(items) == 0 {
		return
	}
	now := r.now()
	day := now.UTC().Format("20060102")
	args := make([]any, 0, 6+len(items)*9)
	args = append(args, MaxNamesPerDay, int(RetentionDays*24*time.Hour/time.Second), now.Unix(), otherKey, otherShape, maxRejectionRowsPerDay)
	for _, it := range items {
		var provider, model string
		if len(it.RejectedBy) > 0 {
			provider, model = it.RejectedBy[0].Provider, it.RejectedBy[0].Model
		}
		args = append(args, it.Key, it.Shape, it.Seen, it.Forwarded, it.Stripped, it.Rejected, it.Refused, provider, model)
	}
	select {
	case recordSem <- struct{}{}:
	default:
		slog.Debug("unknown param census dropped: recorder saturated", "rows", len(items))
		return
	}
	go func() {
		defer func() {
			if p := recover(); p != nil {
				slog.Debug("unknown param census write panicked", "panic", p)
			}
			<-recordSem
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		err := recordScript.Run(ctx, r.rdb, []string{registryKey(day), countsKey(day), rejectionsKey(day)}, args...).Err()
		if err != nil {
			slog.Debug("unknown param census write failed", "error", err)
		}
	}()
}

// Collector is what the gateway middleware reports a finished request to.
type Collector interface {
	Collect(ctx context.Context, ext *domain.ProtocolExtensions)
}

// Collect resolves a finished request's observation (Report) and records it.
func (r *Recorder) Collect(ctx context.Context, ext *domain.ProtocolExtensions) {
	r.Record(Report(ctx, ext))
}

var _ Collector = (*Recorder)(nil)

// Summary aggregates the last days (DefaultDays when out of range), the
// most-seen names first and bounded to maxReportItems.
func (r *Recorder) Summary(ctx context.Context, days int) (*Summary, error) {
	if days < 1 || days > RetentionDays {
		days = DefaultDays
	}
	out := &Summary{Days: days, Params: []Item{}}
	if r == nil || r.rdb == nil {
		return out, nil
	}
	today := r.now().UTC()
	type dayHashes struct {
		shapes     *redis.MapStringStringCmd
		counts     *redis.MapStringStringCmd
		rejections *redis.MapStringStringCmd
	}
	pipe := r.rdb.Pipeline()
	reads := make([]dayHashes, 0, days)
	for i := range days {
		day := today.AddDate(0, 0, -i).Format("20060102")
		reads = append(reads, dayHashes{
			shapes:     pipe.HGetAll(ctx, registryKey(day)),
			counts:     pipe.HGetAll(ctx, countsKey(day)),
			rejections: pipe.HGetAll(ctx, rejectionsKey(day)),
		})
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, err
	}

	rows := make(map[string]*Item)
	byUpstream := map[string]map[string]int64{} // key → "<provider>\x1f<model>" → refusals
	for _, read := range reads {                // newest day first, so a row keeps its latest shape
		for key, shape := range read.shapes.Val() {
			kind, name, ok := splitKey(key)
			if !ok {
				continue
			}
			if rows[key] == nil {
				rows[key] = &Item{Carried: Carried{Key: key, Name: name, Kind: kind, Shape: shape}}
			}
		}
		for field, val := range read.counts.Val() {
			name, key, ok := strings.Cut(field, "|")
			row := rows[key]
			if !ok || row == nil {
				continue
			}
			n, _ := strconv.ParseInt(val, 10, 64)
			switch name {
			case "seen":
				row.Seen += n
			case "forwarded":
				row.Forwarded += n
			case "stripped":
				row.Stripped += n
			case "refused":
				row.Refused += n
			case "rejected":
				row.Rejected += n
			case "last":
				if n > row.LastSeen {
					row.LastSeen = n
				}
			}
		}
		for field, val := range read.rejections.Val() {
			key, upstream, ok := splitRejectionField(field)
			if !ok {
				continue
			}
			n, _ := strconv.ParseInt(val, 10, 64)
			if byUpstream[key] == nil {
				byUpstream[key] = map[string]int64{}
			}
			byUpstream[key][upstream] += n
		}
	}

	out.Total = len(rows)
	for key, row := range rows {
		row.RejectedBy = topRejections(byUpstream[key])
		out.Params = append(out.Params, *row)
	}
	sort.Slice(out.Params, func(i, j int) bool {
		if out.Params[i].Seen != out.Params[j].Seen {
			return out.Params[i].Seen > out.Params[j].Seen
		}
		return out.Params[i].Key < out.Params[j].Key
	})
	if len(out.Params) > maxReportItems {
		out.Params = out.Params[:maxReportItems]
	}
	return out, nil
}

// registryKey, countsKey and rejectionsKey share a hash tag so a cluster
// keeps a day's hashes on one slot — the script addresses all three.
func registryKey(day string) string   { return "cl:unknown_params:{" + day + "}:names" }
func countsKey(day string) string     { return "cl:unknown_params:{" + day + "}:counts" }
func rejectionsKey(day string) string { return "cl:unknown_params:{" + day + "}:rejections" }

// splitRejectionField takes "<key>|<provider>|<model>" back apart. It cuts
// from the right: a carried name comes from the client and may contain '|',
// a provider or model name is the operator's and is taken not to.
func splitRejectionField(field string) (key, upstream string, ok bool) {
	i := strings.LastIndex(field, "|")
	if i < 0 {
		return "", "", false
	}
	model := field[i+1:]
	j := strings.LastIndex(field[:i], "|")
	if j < 0 {
		return "", "", false
	}
	return field[:j], field[j+1:i] + "\x1f" + model, true
}

// topRejections turns a key's "<provider>\x1f<model>" → count map into the
// summary's list, the most refusing upstream first.
func topRejections(byUpstream map[string]int64) []Rejection {
	if len(byUpstream) == 0 {
		return nil
	}
	out := make([]Rejection, 0, len(byUpstream))
	for upstream, n := range byUpstream {
		provider, model, _ := strings.Cut(upstream, "\x1f")
		out = append(out, Rejection{Provider: provider, Model: model, Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].Model < out[j].Model
	})
	if len(out) > maxRejectedBy {
		out = out[:maxRejectedBy]
	}
	return out
}

// splitKey takes "kind:name" back apart. A name may contain ':' itself.
func splitKey(key string) (kind, name string, ok bool) {
	kind, name, ok = strings.Cut(key, ":")
	if !ok || (kind != KindParam && kind != KindBeta) {
		return "", "", false
	}
	return kind, name, true
}
