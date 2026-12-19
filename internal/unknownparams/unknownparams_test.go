package unknownparams

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alicebob/miniredis/v2"
	"github.com/crosslink/internal/domain"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestRecorder(t *testing.T) (*Recorder, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return NewRecorder(rdb), rdb
}

func env(source string, raw map[string]json.RawMessage, beta string) *domain.ProtocolExtensions {
	return &domain.ProtocolExtensions{SourceProtocol: source, RawParams: raw, Headers: map[string]string{"anthropic-beta": beta}}
}

func rawParam(name, raw string) map[string]json.RawMessage {
	return map[string]json.RawMessage{name: json.RawMessage(raw)}
}

// byKey indexes a Report for assertions.
func byKey(items []Item) map[string]Item {
	out := make(map[string]Item, len(items))
	for _, it := range items {
		out[it.Key] = it
	}
	return out
}

// counters returns seen, forwarded, stripped, rejected.
func counters(it Item) []int64 {
	return []int64{it.Seen, it.Forwarded, it.Stripped, it.Rejected}
}

func TestCarriedOf_ShapesAndOrder(t *testing.T) {
	t.Parallel()
	ext := env("anthropic", map[string]json.RawMessage{
		"speed":              json.RawMessage(`"fast"`),
		"context_management": json.RawMessage(`{"edits":[]}`),
		"attachments":        json.RawMessage(` [1,2] `),
		"future":             json.RawMessage(`null`),
		"effort":             json.RawMessage(`3`),
	}, "compact-2026-01-12, context-management-2025-06-27 ,compact-2026-01-12")

	got := CarriedOf(ext)
	keys := make([]string, 0, len(got))
	shapes := make(map[string]string, len(got))
	for _, c := range got {
		keys = append(keys, c.Key)
		shapes[c.Key] = c.Shape
		assert.Equal(t, c.Kind+":"+c.Name, c.Key, "key is kind:name")
	}
	// Sorted by key (beta before param), every beta token once.
	assert.Equal(t, []string{
		"beta:compact-2026-01-12", "beta:context-management-2025-06-27",
		"param:attachments", "param:context_management", "param:effort", "param:future", "param:speed",
	}, keys)
	assert.Equal(t, map[string]string{
		"beta:compact-2026-01-12":            ShapeToken,
		"beta:context-management-2025-06-27": ShapeToken,
		"param:speed":                        ShapeScalar,
		"param:context_management":           ShapeObject,
		"param:attachments":                  ShapeArray,
		"param:future":                       ShapeNull,
		"param:effort":                       ShapeScalar,
	}, shapes)

	assert.Nil(t, CarriedOf(nil))
	assert.Empty(t, CarriedOf(&domain.ProtocolExtensions{SourceProtocol: "openai"}), "registered params are not unknown and are not listed")
	assert.Empty(t, CarriedOf(env("anthropic", nil, "  ")), "a blank beta header carries nothing")
}

func TestCarriedOf_CapsNamesPerRequest(t *testing.T) {
	t.Parallel()
	raw := make(map[string]json.RawMessage, MaxNamesPerRequest+5)
	for i := range MaxNamesPerRequest + 5 {
		raw[fmt.Sprintf("f%02d", i)] = json.RawMessage(`1`)
	}
	got := CarriedOf(env("openai", raw, ""))
	require.Len(t, got, MaxNamesPerRequest)
	assert.Equal(t, "f00", got[0].Name, "the first sorted names are kept, so a body always reports the same rows")
	assert.Equal(t, "f19", got[MaxNamesPerRequest-1].Name)
}

func TestCarriedOf_TruncatesLongNames(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", MaxNameLength+10)
	multibyte := strings.Repeat("参", 40) // 120 bytes; the cut must back off to a rune boundary
	got := CarriedOf(env("open", map[string]json.RawMessage{
		long:      json.RawMessage(`1`),
		multibyte: json.RawMessage(`1`),
	}, ""))
	names := make([]string, 0, len(got))
	for _, c := range got {
		names = append(names, c.Name)
		assert.LessOrEqual(t, len(c.Name), MaxNameLength)
		assert.True(t, utf8.ValidString(c.Name), "truncated name must stay valid UTF-8: %q", c.Name)
	}
	// 64 bytes of a 1-byte rune; 63 bytes (21 runes) of a 3-byte rune.
	assert.Equal(t, []string{strings.Repeat("x", MaxNameLength), strings.Repeat("参", 21)}, names)
}

func TestReport_NothingBridgedCountsSeenOnly(t *testing.T) {
	t.Parallel()
	ext := env("anthropic", rawParam("context_management", `{"edits":[]}`), "compact-2026-01-12")

	// No observation on the context (direct handler invocations, tests).
	items := Report(context.Background(), ext)
	assert.Equal(t, []int64{1, 0, 0, 0}, counters(byKey(items)["param:context_management"]))

	// Observation but no bridge call: the request died before an upstream
	// (budget, rate limit, no route) — neither forwarded nor stripped.
	ctx := With(context.Background())
	items = Report(ctx, ext)
	assert.Equal(t, []int64{1, 0, 0, 0}, counters(byKey(items)["param:context_management"]))
	assert.Equal(t, []int64{1, 0, 0, 0}, counters(byKey(items)["beta:compact-2026-01-12"]))

	assert.Nil(t, Report(ctx, &domain.ProtocolExtensions{SourceProtocol: "anthropic"}))
	assert.Nil(t, Report(ctx, nil))
}

func TestReport_BridgedOutcomes(t *testing.T) {
	t.Parallel()
	ext := env("openai", map[string]json.RawMessage{
		"service_tier": json.RawMessage(`"priority"`),
		"future_flag":  json.RawMessage(`{"a":1}`),
	}, "")

	ctx := With(context.Background())
	NoteOutcomes(ctx, ext, true, "p", "m") // openai-inbound → openai-protocol upstream
	items := byKey(Report(ctx, ext))
	assert.Equal(t, []int64{1, 1, 0, 0}, counters(items["param:service_tier"]))
	assert.Equal(t, []int64{1, 1, 0, 0}, counters(items["param:future_flag"]))

	// The same request on a cross-protocol hop: stripped, nothing forwarded.
	ctx = With(context.Background())
	NoteOutcomes(ctx, ext, false, "p", "m")
	for _, it := range Report(ctx, ext) {
		assert.Equal(t, []int64{1, 0, 1, 0}, counters(it), it.Name)
	}
}

func TestReport_LastBridgeCallWins(t *testing.T) {
	t.Parallel()
	ext := env("anthropic", rawParam("context_management", `{"edits":[]}`), "")
	ctx := With(context.Background())
	// Failover: an openai-protocol upstream stripped it, then an
	// anthropic-protocol one carried it — the census reports the latter.
	NoteOutcomes(ctx, ext, false, "p", "m")
	NoteOutcomes(ctx, ext, true, "p", "m")
	assert.Equal(t, []int64{1, 1, 0, 0}, counters(byKey(Report(ctx, ext))["param:context_management"]))

	ctx = With(context.Background())
	NoteOutcomes(ctx, ext, true, "p", "m")
	NoteOutcomes(ctx, ext, false, "p", "m")
	assert.Equal(t, []int64{1, 0, 1, 0}, counters(byKey(Report(ctx, ext))["param:context_management"]))
}

func TestReport_RejectionAttribution(t *testing.T) {
	t.Parallel()
	ext := env("anthropic", map[string]json.RawMessage{
		"context_management": json.RawMessage(`{"edits":[]}`),
		"speed":              json.RawMessage(`"fast"`),
		"future_flag":        json.RawMessage(`1`),
	}, "context-management-2025-06-27")

	t.Run("named in the message: only that name", func(t *testing.T) {
		t.Parallel()
		ctx := With(context.Background())
		NoteOutcomes(ctx, ext, true, "p", "m")
		NoteRejection(ctx, `unsupported parameter "context_management": Extra inputs are not permitted`)
		items := byKey(Report(ctx, ext))
		assert.Equal(t, []int64{1, 1, 0, 1}, counters(items["param:context_management"]), "a rejected name is also a forwarded one")
		assert.Equal(t, []int64{1, 1, 0, 0}, counters(items["param:speed"]))
		assert.Equal(t, []int64{1, 1, 0, 0}, counters(items["param:future_flag"]))
		assert.Equal(t, []int64{1, 1, 0, 0}, counters(items["beta:context-management-2025-06-27"]))
	})

	t.Run("a beta value named in the message", func(t *testing.T) {
		t.Parallel()
		ctx := With(context.Background())
		NoteOutcomes(ctx, ext, true, "p", "m")
		NoteRejection(ctx, "beta Context-Management-2025-06-27 is not supported") // case-insensitive
		items := byKey(Report(ctx, ext))
		assert.Equal(t, []int64{1, 1, 0, 1}, counters(items["beta:context-management-2025-06-27"]))
		assert.Equal(t, []int64{1, 1, 0, 0}, counters(items["param:context_management"]), "the underscored field is a different name")
	})

	t.Run("names none of them: every forwarded name", func(t *testing.T) {
		t.Parallel()
		ctx := With(context.Background())
		NoteOutcomes(ctx, ext, true, "p", "m")
		NoteRejection(ctx, "请求参数不合法")
		for _, it := range Report(ctx, ext) {
			assert.Equal(t, []int64{1, 1, 0, 1}, counters(it), it.Name)
		}
	})

	t.Run("nothing was forwarded: nothing is rejected", func(t *testing.T) {
		t.Parallel()
		ctx := With(context.Background())
		NoteOutcomes(ctx, ext, false, "p", "m")
		NoteRejection(ctx, "unsupported parameter: bad messages")
		for _, it := range Report(ctx, ext) {
			assert.Equal(t, []int64{1, 0, 1, 0}, counters(it), it.Name)
		}
	})

	t.Run("one of several forwarded names", func(t *testing.T) {
		t.Parallel()
		mixed := env("anthropic", map[string]json.RawMessage{
			"alpha": json.RawMessage(`1`),
			"omega": json.RawMessage(`2`),
		}, "")
		ctx := With(context.Background())
		NoteOutcomes(ctx, mixed, true, "p", "m")
		NoteRejection(ctx, "unknown parameter alpha")
		items := byKey(Report(ctx, mixed))
		assert.Equal(t, []int64{1, 1, 0, 1}, counters(items["param:alpha"]))
		assert.Equal(t, []int64{1, 1, 0, 0}, counters(items["param:omega"]))
	})
}

func TestNotesAreNoOpsWithoutObservation(t *testing.T) {
	t.Parallel()
	ctx := context.Background() // no observation attached
	assert.NotPanics(t, func() {
		NoteOutcomes(ctx, env("openai", rawParam("a", `1`), "x-1"), true, "p", "m")
		NoteOutcomes(ctx, nil, true, "p", "m")
		NoteOutcomes(ctx, &domain.ProtocolExtensions{SourceProtocol: "openai"}, false, "p", "m")
		NoteRejection(ctx, "boom")
		NoteRejection(ctx, "")
	})
	// An envelope without a carry notes nothing either.
	ctx = With(ctx)
	NoteOutcomes(ctx, &domain.ProtocolExtensions{SourceProtocol: "openai"}, true, "p", "m")
	NoteRejection(ctx, "boom")
	assert.Nil(t, Report(ctx, &domain.ProtocolExtensions{SourceProtocol: "openai"}))
}

// eventually polls cond until it holds or the deadline passes — Record is
// asynchronous by design.
func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached within 5s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func hgetAll(t *testing.T, rdb *redis.Client, key string) map[string]string {
	t.Helper()
	vals, err := rdb.HGetAll(context.Background(), key).Result()
	require.NoError(t, err)
	return vals
}

func TestRecorder_RecordAccumulates(t *testing.T) {
	t.Parallel()
	rec, rdb := newTestRecorder(t)
	base := time.Date(2026, 12, 10, 1, 2, 3, 0, time.UTC)
	rec.now = func() time.Time { return base }

	rows := []Item{
		{Carried: Carried{Key: "param:context_management", Name: "context_management", Kind: KindParam, Shape: ShapeObject}, Seen: 1, Forwarded: 1, Rejected: 1},
		{Carried: Carried{Key: "beta:compact-2026-01-12", Name: "compact-2026-01-12", Kind: KindBeta, Shape: ShapeToken}, Seen: 1, Stripped: 1},
	}
	rec.Record(rows)
	rec.Record(rows)

	const day = "20261210"
	eventually(t, func() bool {
		return hgetAll(t, rdb, countsKey(day))["seen|param:context_management"] == "2"
	})
	assert.Equal(t, map[string]string{
		"seen|param:context_management":      "2",
		"forwarded|param:context_management": "2",
		"rejected|param:context_management":  "2",
		"last|param:context_management":      fmt.Sprint(base.Unix()),
		"seen|beta:compact-2026-01-12":       "2",
		"stripped|beta:compact-2026-01-12":   "2",
		"last|beta:compact-2026-01-12":       fmt.Sprint(base.Unix()),
	}, hgetAll(t, rdb, countsKey(day)), "zero counters occupy no field")
	assert.Equal(t, map[string]string{
		"param:context_management": ShapeObject,
		"beta:compact-2026-01-12":  ShapeToken,
	}, hgetAll(t, rdb, registryKey(day)))

	// Both hashes of a day expire together after the retention window.
	for _, key := range []string{registryKey(day), countsKey(day)} {
		ttl, err := rdb.TTL(context.Background(), key).Result()
		require.NoError(t, err)
		assert.Greater(t, ttl, 34*24*time.Hour, key)
	}
}

func TestRecorder_CapsDistinctNamesPerDay(t *testing.T) {
	t.Parallel()
	rec, rdb := newTestRecorder(t)
	day := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	rec.now = func() time.Time { return day }

	// 25 batches of 20 distinct names fill the day's registry.
	name := func(i int) string { return fmt.Sprintf("p%03d", i) }
	item := func(i int) Item {
		return Item{Carried: Carried{Key: KindParam + ":" + name(i), Name: name(i), Kind: KindParam, Shape: ShapeScalar}, Seen: 1, Forwarded: 1}
	}
	for first := range 25 {
		batch := make([]Item, 0, MaxNamesPerRequest)
		for i := first * MaxNamesPerRequest; i < (first+1)*MaxNamesPerRequest; i++ {
			batch = append(batch, item(i))
		}
		rec.Record(batch)
	}
	const dayKey = "20261210"
	eventually(t, func() bool {
		return len(hgetAll(t, rdb, registryKey(dayKey))) == MaxNamesPerDay
	})

	// Past the cap new names fold into the overflow row; a registered one
	// still counts under itself.
	rec.Record([]Item{item(500), item(501), item(502), item(503), item(504),
		{Carried: Carried{Key: "param:p000", Name: "p000", Kind: KindParam, Shape: ShapeScalar}, Seen: 1, Stripped: 1}})
	eventually(t, func() bool {
		return hgetAll(t, rdb, countsKey(dayKey))["seen|param:"+otherName] == "5"
	})

	registry := hgetAll(t, rdb, registryKey(dayKey))
	assert.Len(t, registry, MaxNamesPerDay+1, "500 names plus the overflow row")
	assert.Equal(t, ShapeMixed, registry[otherKey])
	_, overflowed := registry["param:p500"]
	assert.False(t, overflowed, "the 501st name is not registered")

	counts := hgetAll(t, rdb, countsKey(dayKey))
	assert.Equal(t, "5", counts["seen|param:"+otherName])
	assert.Equal(t, "5", counts["forwarded|param:"+otherName])
	assert.Equal(t, "2", counts["seen|param:p000"])
	assert.Equal(t, "1", counts["forwarded|param:p000"])
	assert.Equal(t, "1", counts["stripped|param:p000"])
}

func TestRecorder_SummaryAggregatesDays(t *testing.T) {
	t.Parallel()
	rec, rdb := newTestRecorder(t)
	yesterday := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	today := yesterday.AddDate(0, 0, 1)
	now := yesterday
	rec.now = func() time.Time { return now }

	row := func(name string, seen, stripped int64) []Item {
		return []Item{{Carried: Carried{Key: KindParam + ":" + name, Name: name, Kind: KindParam, Shape: ShapeScalar}, Seen: seen, Stripped: stripped}}
	}
	rec.Record(row("context_management", 2, 0))
	now = today
	rec.Record(row("context_management", 3, 3))
	rec.Record(row("speed", 1, 0))
	// Each Record lands on its own goroutine: wait for all three, not only the last call.
	eventually(t, func() bool {
		yesterdayCounts := hgetAll(t, rdb, countsKey("20261209"))
		todayCounts := hgetAll(t, rdb, countsKey("20261210"))
		return yesterdayCounts["seen|param:context_management"] == "2" &&
			todayCounts["seen|param:context_management"] == "3" && todayCounts["seen|param:speed"] == "1"
	})

	got, err := rec.Summary(context.Background(), 7)
	require.NoError(t, err)
	assert.Equal(t, 7, got.Days)
	assert.Equal(t, 2, got.Total)
	require.Len(t, got.Params, 2)
	assert.Equal(t, "context_management", got.Params[0].Name, "most seen first")
	assert.Equal(t, []int64{5, 0, 3, 0}, counters(got.Params[0]))
	assert.Equal(t, today.Unix(), got.Params[0].LastSeen, "the most recent sighting across days")
	assert.Equal(t, []int64{1, 0, 0, 0}, counters(got.Params[1]))

	// Today only.
	got, err = rec.Summary(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Days)
	assert.Equal(t, 2, got.Total)
	assert.Equal(t, []int64{3, 0, 3, 0}, counters(got.Params[0]), "yesterday's rows are left out")

	// Out-of-range ranges fall back to the default.
	for _, days := range []int{0, -3, RetentionDays + 1} {
		got, err = rec.Summary(context.Background(), days)
		require.NoError(t, err)
		assert.Equal(t, DefaultDays, got.Days, "days=%d", days)
		assert.Equal(t, []int64{5, 0, 3, 0}, counters(got.Params[0]))
	}

	// A quiet range is an empty summary, not an error.
	rec.now = func() time.Time { return today.AddDate(0, 0, 60) }
	got, err = rec.Summary(context.Background(), 7)
	require.NoError(t, err)
	assert.Equal(t, &Summary{Days: 7, Params: []Item{}}, got)
}

func TestRecorder_WithoutRedis(t *testing.T) {
	t.Parallel()
	rows := []Item{{Carried: Carried{Key: "param:x", Name: "x", Kind: KindParam, Shape: ShapeScalar}, Seen: 1}}
	var nilRec *Recorder
	assert.NotPanics(t, func() {
		nilRec.Record(rows)
		NewRecorder(nil).Record(rows)
		NewRecorder(nil).Record(nil)
	})
	for _, rec := range []*Recorder{nilRec, NewRecorder(nil)} {
		got, err := rec.Summary(context.Background(), 7)
		require.NoError(t, err)
		assert.Equal(t, &Summary{Days: 7, Params: []Item{}}, got)
	}

	// Redis configured but unreachable: the write is dropped in the
	// background, the read reports the outage.
	dead := NewRecorder(redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 200 * time.Millisecond}))
	t.Cleanup(func() { _ = dead.rdb.Close() })
	start := time.Now()
	dead.Record(rows)
	assert.Less(t, time.Since(start), 100*time.Millisecond, "Record never waits for Redis")
	_, err := dead.Summary(context.Background(), 7)
	require.Error(t, err)
}

// The gateway's own refusals (the deny list) are counted too: the name shows
// up as seen and refused, and nothing was forwarded.
func TestReport_RefusedByTheGateway(t *testing.T) {
	t.Parallel()
	ext := env("openai", rawParam("web_search_options", `{"search_context_size":"high"}`), "")
	ctx := With(context.Background())
	NoteRefused(ctx, "web_search_options")
	items := Report(ctx, ext)
	require.Len(t, items, 1)
	it := items[0]
	assert.Equal(t, "web_search_options", it.Name)
	assert.Equal(t, ShapeObject, it.Shape, "the shape comes from the value as sent")
	assert.Equal(t, int64(1), it.Seen)
	assert.Equal(t, int64(1), it.Refused)
	assert.Zero(t, it.Forwarded)
	assert.Zero(t, it.Stripped)
	assert.Zero(t, it.Rejected)

	// A refusal wins over anything noted later.
	NoteOutcomes(ctx, ext, true, "p", "m")
	NoteRejection(ctx, "unsupported parameter web_search_options")
	it = Report(ctx, ext)[0]
	assert.Equal(t, int64(1), it.Refused)
	assert.Zero(t, it.Forwarded)
	assert.Zero(t, it.Rejected)

	// A refusal of a name the request does not carry adds no row.
	ctx = With(context.Background())
	NoteRefused(ctx, "web_search_options")
	assert.Nil(t, Report(ctx, &domain.ProtocolExtensions{SourceProtocol: "openai"}))
}

// A rejection names the upstream that refused: the one of the LAST bridge
// call, which is the one the client finally heard from.
func TestReport_RejectionNamesTheUpstream(t *testing.T) {
	t.Parallel()
	ext := env("anthropic", rawParam("context_management", `{"edits":[]}`), "")
	ctx := With(context.Background())
	NoteOutcomes(ctx, ext, false, "first", "model-a") // failover: stripped here…
	NoteOutcomes(ctx, ext, true, "last", "model-b")   // …carried and refused here
	NoteRejection(ctx, "unsupported parameter context_management")
	it := Report(ctx, ext)[0]
	assert.Equal(t, int64(1), it.Rejected)
	assert.Equal(t, []Rejection{{Provider: "last", Model: "model-b", Count: 1}}, it.RejectedBy)

	// An upstream that only stripped the name is never blamed.
	ctx = With(context.Background())
	NoteOutcomes(ctx, ext, false, "first", "model-a")
	NoteRejection(ctx, "unsupported parameter context_management")
	it = Report(ctx, ext)[0]
	assert.Equal(t, int64(1), it.Stripped)
	assert.Zero(t, it.Rejected)
	assert.Nil(t, it.RejectedBy)
}

func TestSplitRejectionField(t *testing.T) {
	t.Parallel()
	// A carried name comes from the client and may contain '|'; provider and
	// model are cut from the right (and are taken not to contain it).
	key, upstream, ok := splitRejectionField("param:a|b|zhipu|glm-5")
	require.True(t, ok)
	assert.Equal(t, "param:a|b", key)
	assert.Equal(t, "zhipu\x1fglm-5", upstream)
	for _, bad := range []string{"", "no-separator", "only|one"} {
		_, _, ok := splitRejectionField(bad)
		assert.False(t, ok, "%q", bad)
	}
}

func TestTopRejections(t *testing.T) {
	t.Parallel()
	assert.Nil(t, topRejections(nil))
	many := map[string]int64{}
	for i := range maxRejectedBy + 3 {
		many[fmt.Sprintf("p%d\x1fm", i)] = int64(i + 1)
	}
	got := topRejections(many)
	require.Len(t, got, maxRejectedBy)
	assert.Equal(t, Rejection{Provider: "p22", Model: "m", Count: 23}, got[0], "the most refusing upstream first")
	assert.Equal(t, Rejection{Provider: "p3", Model: "m", Count: 4}, got[maxRejectedBy-1])
}

func TestRecorder_RefusalsAndRejectionBreakdown(t *testing.T) {
	t.Parallel()
	rec, rdb := newTestRecorder(t)
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	rec.now = func() time.Time { return base }

	refused := Item{Carried: Carried{Key: "param:web_search_options", Name: "web_search_options", Kind: KindParam, Shape: ShapeObject},
		Seen: 1, Refused: 1}
	rejected := func(provider, model string) Item {
		return Item{Carried: Carried{Key: "param:context_management", Name: "context_management", Kind: KindParam, Shape: ShapeObject},
			Seen: 1, Forwarded: 1, Rejected: 1,
			RejectedBy: []Rejection{{Provider: provider, Model: model, Count: 1}}}
	}
	rec.Record([]Item{refused, rejected("an-legacy", "glm-5")})
	rec.Record([]Item{rejected("an-legacy", "glm-5"), rejected("bedrock", "claude")})

	// Two asynchronous records: the second one landing says nothing about the first.
	eventually(t, func() bool {
		return hgetAll(t, rdb, rejectionsKey("20261210"))["param:context_management|bedrock|claude"] == "1" &&
			hgetAll(t, rdb, countsKey("20261210"))["refused|param:web_search_options"] == "1"
	})
	counts := hgetAll(t, rdb, countsKey("20261210"))
	assert.Equal(t, "1", counts["refused|param:web_search_options"])
	assert.Equal(t, "1", counts["seen|param:web_search_options"])
	assert.Equal(t, "3", counts["rejected|param:context_management"], "three rejections across the two records")
	_, leaked := counts["refused|param:context_management"]
	assert.False(t, leaked, "zero counters occupy no field")
	assert.Equal(t, map[string]string{
		"param:context_management|an-legacy|glm-5": "2",
		"param:context_management|bedrock|claude":  "1",
	}, hgetAll(t, rdb, rejectionsKey("20261210")))
	ttl, err := rdb.TTL(t.Context(), rejectionsKey("20261210")).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, 34*24*time.Hour)

	got, err := rec.Summary(t.Context(), 7)
	require.NoError(t, err)
	require.Len(t, got.Params, 2)
	byName := map[string]Item{}
	for _, p := range got.Params {
		byName[p.Name] = p
	}
	assert.Equal(t, int64(1), byName["web_search_options"].Refused)
	assert.Nil(t, byName["web_search_options"].RejectedBy, "a gateway refusal names no upstream")
	cm := byName["context_management"]
	assert.Equal(t, int64(3), cm.Rejected)
	assert.Equal(t, []Rejection{
		{Provider: "an-legacy", Model: "glm-5", Count: 2},
		{Provider: "bedrock", Model: "claude", Count: 1},
	}, cm.RejectedBy)
	assert.Zero(t, cm.Refused)
}
