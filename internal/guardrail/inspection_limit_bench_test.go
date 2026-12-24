package guardrail

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// benchInspectionContent is clean text of the given rune count: English
// prose and code-like lines with a share of Chinese, the shape of a long
// agent context. It holds nothing any engine matches.
func benchInspectionContent(runes int) string {
	rng := rand.New(rand.NewSource(20261223))
	words := strings.Fields("the service reads a request and writes an answer every handler checks the token before it runs a query rows are joined on the user identifier and sorted by time this function returns a pointer to the next node or nil when the list is empty errors are wrapped so the caller can see the cause config values are loaded once and refreshed on signal the stream is closed after the last frame is written")
	code := []string{"func (s *Store) Get(ctx context.Context, id string) (*Item, error) {", "if err := rows.Err(); err != nil { return nil, fmt.Errorf(\"scan: %w\", err) }", "SELECT id, name, created_at FROM items WHERE team_id = $1 ORDER BY created_at DESC", "for i := 0; i < len(items); i++ { total += items[i].Price }", "return &Item{ID: id, Name: name, Tags: tags}, nil"}
	zh := []string{"网关把请求转发给上游模型，并把用量写进账本。", "这条规则只对请求方向生效，响应方向另有配置。", "缓存命中的请求不计入上游调用的次数。", "先校验令牌，再读取该团队的配额与预算。", "日志里的来源地址应当是访问者的地址，而不是代理的地址。"}

	var b strings.Builder
	b.Grow(runes * 2)
	n := 0
	for n < runes {
		var line string
		switch rng.Intn(10) {
		case 0, 1:
			line = code[rng.Intn(len(code))]
		case 2:
			line = zh[rng.Intn(len(zh))]
		default:
			w := make([]string, 8+rng.Intn(14))
			for i := range w {
				w[i] = words[rng.Intn(len(words))]
			}
			line = strings.Join(w, " ") + "."
		}
		b.WriteString(line)
		b.WriteByte('\n')
		n += len([]rune(line)) + 1
	}
	return string([]rune(b.String())[:runes])
}

// BenchmarkInspection is what one pass of each local engine costs on clean
// content, by size — the measurement behind maxLinearCheckRunes.
//
//	go test -run '^$' -bench 'BenchmarkInspection' -benchmem ./internal/guardrail/
func BenchmarkInspection(b *testing.B) {
	blocklist := make([]string, 200)
	patterns := make([]string, 50)
	for i := range blocklist {
		blocklist[i] = fmt.Sprintf("forbiddenterm%03d", i)
	}
	for i := range patterns {
		patterns[i] = fmt.Sprintf(`\bzbtterm%03d[a-z0-9]*\b`, i)
	}
	marshal := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			b.Fatal(err)
		}
		return raw
	}
	engines := []struct{ name, ruleType string }{
		{"credential_detection", "credential_detection"},
		{"keyword_words_case_insensitive", "keyword_filter"},
		{"keyword_words_case_sensitive", "keyword_filter"},
		{"keyword_regex_case_insensitive", "keyword_filter"},
		{"content_length", "content_length"},
	}
	configs := map[string]json.RawMessage{
		"credential_detection":           marshal(credentialConfig{}),
		"keyword_words_case_insensitive": marshal(keywordConfig{Blocklist: blocklist}),
		"keyword_words_case_sensitive":   marshal(keywordConfig{Blocklist: blocklist, CaseSensitive: true}),
		"keyword_regex_case_insensitive": marshal(keywordConfig{Blocklist: patterns, UseRegex: true}),
		"content_length":                 marshal(lengthConfig{}),
	}
	for _, e := range engines {
		for _, runes := range []int{100_000, 500_000, 1_000_000, 5_000_000} {
			eng, err := CreateEngine(e.ruleType, configs[e.name])
			if err != nil {
				b.Fatal(err)
			}
			content := benchInspectionContent(runes)
			b.Run(fmt.Sprintf("%s/%dK", e.name, runes/1000), func(b *testing.B) {
				b.SetBytes(int64(len(content)))
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if _, err := eng.Check(context.Background(), content, DirectionRequest, "m"); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkInspectionTenThousandWords is what the units of maxLinearCheckRunes
// are against: one 10,000-word list is 50 units, and costs this much per
// check already at the base limit — uncancellable. So it keeps the base limit.
//
//	go test -run '^$' -bench 'BenchmarkInspectionTenThousandWords' ./internal/guardrail/
func BenchmarkInspectionTenThousandWords(b *testing.B) {
	blocklist := make([]string, 10000)
	for i := range blocklist {
		blocklist[i] = fmt.Sprintf("forbiddenterm%05d", i)
	}
	config, err := json.Marshal(keywordConfig{Blocklist: blocklist})
	if err != nil {
		b.Fatal(err)
	}
	eng, err := CreateEngine("keyword_filter", config)
	if err != nil {
		b.Fatal(err)
	}
	content := benchInspectionContent(500_000)
	b.SetBytes(int64(len(content)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := eng.Check(context.Background(), content, DirectionRequest, "m"); err != nil {
			b.Fatal(err)
		}
	}
}
