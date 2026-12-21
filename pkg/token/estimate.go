package token

import "unicode"

// isWide reports whether r belongs to a script written at roughly 1.5
// characters per token (CJK); everything else is counted at 4 per token.
func isWide(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hangul, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hiragana, r)
}

func estimateOf(cjk, ascii int) int {
	// CJK: ~1.5 chars per token, ASCII: ~4 chars per token
	// Use float then round to avoid integer truncation (e.g. 1*2/3 = 0)
	return int(float64(cjk)/1.5+0.5) + ascii/4
}

// Estimate returns a rough token count.
// Uses ~4 chars/token for ASCII text and ~1.5 chars/token for CJK text,
// which better approximates tiktoken behavior for mixed-language content.
func Estimate(text string) int {
	runes := []rune(text)
	cjk := 0
	ascii := 0
	for _, r := range runes {
		if isWide(r) {
			cjk++
		} else {
			ascii++
		}
	}
	return estimateOf(cjk, ascii)
}

// EstimateZeroAlloc returns the same estimate as Estimate without building a
// []rune copy — for large request payloads on the analysis path.
func EstimateZeroAlloc(text string) int {
	cjk, ascii := 0, 0
	for _, r := range text {
		if isWide(r) {
			cjk++
		} else {
			ascii++
		}
	}
	return estimateOf(cjk, ascii)
}

// Tally accumulates the character classes of text seen in pieces — a
// stream's deltas — so the same estimate as Estimate can be taken at the end
// without keeping the text. A nil *Tally counts nothing.
type Tally struct {
	cjk, ascii int
}

// Add counts the characters of one piece of text.
func (t *Tally) Add(text string) {
	if t == nil {
		return
	}
	for _, r := range text {
		if isWide(r) {
			t.cjk++
		} else {
			t.ascii++
		}
	}
}

// Estimate returns the estimate for everything added so far.
func (t *Tally) Estimate() int {
	if t == nil {
		return 0
	}
	return estimateOf(t.cjk, t.ascii)
}
