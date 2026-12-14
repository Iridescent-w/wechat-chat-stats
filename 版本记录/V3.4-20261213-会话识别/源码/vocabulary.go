package main

import (
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/go-ego/gse"
)

var vocabularySegmenter struct {
	sync.Once
	sync.Mutex
	seg gse.Segmenter
	err error
}

var vocabularyNoise = regexp.MustCompile(`(?i)https?://[^\s<>]+|www\.[^\s<>]+|\[[^\]\r\n]{1,40}\]|<[^>]*>`)
var phraseBreaks = regexp.MustCompile(`[\s\p{P}\p{S}]+`)

type termCount struct {
	Term     string `json:"term"`
	Count    int64  `json:"count"`
	Messages int64  `json:"messages"`
}

type termCounts map[string]*termCount

func (c termCounts) add(term string, seen map[string]bool) {
	v := c[term]
	if v == nil {
		v = &termCount{Term: term}
		c[term] = v
	}
	v.Count++
	if !seen[term] {
		v.Messages++
		seen[term] = true
	}
}

func (c termCounts) top(n int, minimum int64) []termCount {
	result := make([]termCount, 0, len(c))
	for _, v := range c {
		if v.Count >= minimum {
			result = append(result, *v)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Count != result[j].Count {
			return result[i].Count > result[j].Count
		}
		return result[i].Term < result[j].Term
	})
	if len(result) > n {
		result = result[:n]
	}
	return result
}

func (c termCounts) pairs(n int, minimum int64) [][2]interface{} {
	out := make([][2]interface{}, 0)
	for _, v := range c.top(n, minimum) {
		out = append(out, [2]interface{}{v.Term, v.Count})
	}
	return out
}

func mergedTerms(a, b termCounts) termCounts {
	out := termCounts{}
	for _, source := range []termCounts{a, b} {
		for k, v := range source {
			if out[k] == nil {
				out[k] = &termCount{Term: k}
			}
			out[k].Count += v.Count
			out[k].Messages += v.Messages
		}
	}
	return out
}

type lexicon struct {
	words, replies, phrases, characters termCounts
	messages                            int64
}

func newLexicon() *lexicon {
	return &lexicon{
		words: termCounts{}, replies: termCounts{},
		phrases: termCounts{}, characters: termCounts{},
	}
}

func cleanVocabulary(s string) string {
	// Keep boundaries when removing URLs and inline WeChat emoji labels.
	return vocabularyNoise.ReplaceAllString(strings.ToLower(s), " ")
}

func ensureVocabularySegmenter() error {
	vocabularySegmenter.Do(func() {
		vocabularySegmenter.err = vocabularySegmenter.seg.LoadDictEmbed("zh_s")
	})
	return vocabularySegmenter.err
}

func vocabularyTokens(s string) []string {
	if ensureVocabularySegmenter() != nil {
		return nil
	}
	vocabularySegmenter.Lock()
	defer vocabularySegmenter.Unlock()
	return vocabularySegmenter.seg.Cut(s, true)
}

func lexicalTerm(s string) bool {
	if utf8.RuneCountInString(s) < 2 || stopWords[s] {
		return false
	}
	hasLetter := false
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
		hasLetter = hasLetter || unicode.IsLetter(r)
	}
	return hasLetter
}

func (l *lexicon) addCharacters(s string) {
	seen := map[string]bool{}
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			l.characters.add(string(r), seen)
		}
	}
}

func (l *lexicon) add(raw string) {
	l.messages++
	s := cleanVocabulary(raw)
	l.addCharacters(s)
	reply := strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
	})
	if rr := []rune(reply); len(rr) == 1 && unicode.Is(unicode.Han, rr[0]) {
		l.replies.add(reply, map[string]bool{})
	}
	seenWords, seenPhrases := map[string]bool{}, map[string]bool{}
	for _, w := range vocabularyTokens(s) {
		w = strings.TrimSpace(w)
		if lexicalTerm(w) {
			l.words.add(w, seenWords)
		}
	}
	// Count repeated complete short clauses, rather than arbitrary substrings.
	// The phrase list deliberately retains stop words and conversational replies.
	for _, phrase := range phraseBreaks.Split(s, -1) {
		n := utf8.RuneCountInString(phrase)
		if n >= 2 && n <= 12 && strings.IndexFunc(phrase, unicode.IsLetter) >= 0 {
			l.phrases.add(phrase, seenPhrases)
		}
	}
}

func lexiconReport(a, b *lexicon) map[string]interface{} {
	out := map[string]interface{}{
		"self_texts": a.messages, "other_texts": b.messages,
		"texts": a.messages + b.messages, "scope": "conversation",
		"segmentation_ok": ensureVocabularySegmenter() == nil,
	}
	for _, metric := range []struct {
		name    string
		a, b    termCounts
		minimum int64
	}{
		{"words", a.words, b.words, 1},
		{"replies", a.replies, b.replies, 1},
		{"phrases", a.phrases, b.phrases, 2},
		{"characters", a.characters, b.characters, 1},
	} {
		out[metric.name] = map[string]interface{}{
			"self":  metric.a.top(40, metric.minimum),
			"other": metric.b.top(40, metric.minimum),
			"all":   mergedTerms(metric.a, metric.b).top(40, metric.minimum),
		}
	}
	return out
}

// GlobalCharacters counts every imported text message, without segmentation or sampling.
func (d *DB) GlobalCharacters() map[string]interface{} {
	d.mu.RLock()
	defer d.mu.RUnlock()
	rows, err := d.conn.Query("SELECT is_self, content FROM msgs WHERE type='文本'")
	if err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	defer rows.Close()
	a, b := newLexicon(), newLexicon()
	for rows.Next() {
		var self int
		var content string
		if err := rows.Scan(&self, &content); err != nil {
			return map[string]interface{}{"error": err.Error()}
		}
		target := b
		if self == 1 {
			target = a
		}
		target.messages++
		target.addCharacters(cleanVocabulary(content))
	}
	if err := rows.Err(); err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	return map[string]interface{}{
		"scope": "database", "texts": a.messages + b.messages,
		"self_texts": a.messages, "other_texts": b.messages,
		"characters": map[string]interface{}{
			"self": a.characters.top(40, 1), "other": b.characters.top(40, 1),
			"all": mergedTerms(a.characters, b.characters).top(40, 1),
		},
	}
}
