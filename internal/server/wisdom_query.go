package server

import (
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// QueryAssistant and recommendations are derived deterministically from the
// ACTIVE contents of the knowledge bases associated with the assistant, by
// bounded keyword matching: a content scores (2 x title hits + body hits) /
// (3 x query words). Recommendations for a session come from its name and
// description; NotifyRecommendationsReceived removes them from later
// GetRecommendations results.

const (
	wsdmMaxQueryWords = 20
	wsdmExcerptLen    = 300
	wsdmMaxHighlights = 10
	wsdmMaxWordRunes  = 64 // longer query words are ignored, bounding matching work
)

type wsdmHit struct {
	kb    *wsdmKB
	c     *wsdmContent
	score float64
}

// wsdmQueryWords returns the distinct words of text (two letters or more), bounded.
func wsdmQueryWords(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range wsdmWords(text) {
		if len(w) < 2 || utf8.RuneCountInString(w) > wsdmMaxWordRunes || seen[w] || len(out) >= wsdmMaxQueryWords {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

// search scores the active contents of the assistant's knowledge bases.
func (st *wsdmStore) search(a *wsdmAssistant, words []string, now time.Time) []wsdmHit {
	var hits []wsdmHit
	if len(words) == 0 {
		return hits
	}
	for _, as := range a.associations {
		kb := st.kbs[as.kbID]
		if kb == nil {
			continue
		}
		for _, c := range kb.contents {
			if c.status(now) != "ACTIVE" {
				continue
			}
			titleWords := map[string]bool{}
			for _, w := range wsdmWords(c.title) {
				titleWords[w] = true
			}
			score := 0.0
			for _, w := range words {
				if titleWords[w] {
					score += 2
				}
				if c.words[w] {
					score++
				}
			}
			if score > 0 {
				hits = append(hits, wsdmHit{kb, c, math.Round(score/float64(3*len(words))*1000) / 1000})
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].c.id < hits[j].c.id
	})
	return hits
}

// wsdmDocText returns text (cut to wsdmExcerptLen around the first match)
// with highlights for each query word found in it.
//
// Offsets are found by case-folding rune by rune over the very string that
// is sliced: lower-casing can change byte lengths (İ, the Kelvin sign), so
// offsets taken from strings.ToLower(text) would not fit text.
func wsdmDocText(text string, words []string) map[string]any {
	first := -1
	for _, w := range words {
		if i, _ := wsdmIndexFold(text, w); i >= 0 && (first < 0 || i < first) {
			first = i
		}
	}
	start := 0
	if first > wsdmExcerptLen/2 {
		start = min(first-wsdmExcerptLen/4, len(text))
	}
	for start > 0 && start < len(text) && !utf8.RuneStart(text[start]) {
		start--
	}
	end := min(len(text), start+wsdmExcerptLen)
	for end > start && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	excerpt := text[start:end]
	highlights := []any{}
	for _, w := range words {
		if i, j := wsdmIndexFold(excerpt, w); i >= 0 && len(highlights) < wsdmMaxHighlights {
			highlights = append(highlights, map[string]any{"beginOffsetInclusive": float64(i), "endOffsetExclusive": float64(j)})
		}
	}
	return map[string]any{"text": excerpt, "highlights": highlights}
}

// wsdmIndexFold returns the byte span in s of the first case-insensitive
// (simple folding) match of w, or -1, -1.
func wsdmIndexFold(s, w string) (int, int) {
	if w == "" {
		return -1, -1
	}
	for i := range s {
		j, ok := i, true
		for _, wr := range w {
			if j >= len(s) {
				ok = false
				break
			}
			r, size := utf8.DecodeRuneInString(s[j:])
			if !wsdmRuneFold(r, wr) {
				ok = false
				break
			}
			j += size
		}
		if ok {
			return i, j
		}
	}
	return -1, -1
}

func wsdmRuneFold(a, b rune) bool {
	if a == b {
		return true
	}
	for r := unicode.SimpleFold(a); r != a; r = unicode.SimpleFold(r) {
		if r == b {
			return true
		}
	}
	return false
}

func (h wsdmHit) document(words []string) map[string]any {
	excerpt := h.c.text
	if excerpt == "" {
		excerpt = h.c.title
	}
	return map[string]any{
		"contentReference": map[string]any{
			"contentArn": wsdmArn("content", h.kb.id, h.c.id), "contentId": h.c.id,
			"knowledgeBaseArn": wsdmArn("knowledge-base", h.kb.id), "knowledgeBaseId": h.kb.id,
		},
		"title":   wsdmDocText(h.c.title, words),
		"excerpt": wsdmDocText(excerpt, words),
	}
}

func (s *Server) wsdmQueryAssistant(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, e := st.assistant(lcoreStr(req.in, "assistantId"))
	if e != nil {
		return nil, e
	}
	text := lcoreStr(req.in, "queryText")
	words := wsdmQueryWords(text)
	if len(words) == 0 {
		return nil, wsdmInvalid("queryText must contain at least one word")
	}
	hits := st.search(a, words, time.Now())
	start, end, next, e := wsdmPageOf(req.in, len(hits))
	if e != nil {
		return nil, e
	}
	results := []any{}
	for _, h := range hits[start:end] {
		results = append(results, map[string]any{
			"resultId": wsdmUUID("result", a.id, text, h.c.id, h.c.title), "relevanceScore": h.score, "document": h.document(words),
		})
	}
	return map[string]any{"results": results, "nextToken": next}, nil
}

func wsdmRelevance(score float64) string {
	switch {
	case score >= 0.66:
		return "HIGH"
	case score >= 0.33:
		return "MEDIUM"
	}
	return "LOW"
}

// recommendations lists the session's current recommendations, notified
// ones included, and the query text they came from.
func (st *wsdmStore) recommendations(a *wsdmAssistant, se *wsdmSession) ([]wsdmHit, []string, string) {
	text := strings.TrimSpace(se.name + " " + se.description)
	words := wsdmQueryWords(text)
	return st.search(a, words, time.Now()), words, text
}

func wsdmRecID(se *wsdmSession, c *wsdmContent) string {
	return wsdmUUID("recommendation", se.id, c.id)
}

func (s *Server) wsdmGetRecommendations(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, se, e := st.session(req.in)
	if e != nil {
		return nil, e
	}
	limit, ok := lcoreInt(req.in, "maxResults")
	if !ok || limit <= 0 {
		limit = 100
	}
	hits, words, text := st.recommendations(a, se)
	recs, ids := []any{}, []any{}
	for _, h := range hits {
		id := wsdmRecID(se, h.c)
		if se.notified[id] || len(recs) >= limit {
			continue
		}
		recs = append(recs, map[string]any{
			"recommendationId": id, "document": h.document(words), "relevanceScore": h.score,
			"relevanceLevel": wsdmRelevance(h.score), "type": "KNOWLEDGE_CONTENT",
		})
		if len(ids) < 25 {
			ids = append(ids, id)
		}
	}
	triggers := []any{}
	if len(ids) > 0 {
		triggers = append(triggers, map[string]any{
			"id": wsdmUUID("trigger", se.id, text), "type": "QUERY", "source": "OTHER",
			"data": map[string]any{"query": map[string]any{"text": text}}, "recommendationIds": ids,
		})
	}
	return map[string]any{"recommendations": recs, "triggers": triggers}, nil
}

func (s *Server) wsdmNotifyRecommendations(req wsdmReq) (map[string]any, *wsdmErr) {
	st := s.wisdom
	st.mu.Lock()
	defer st.mu.Unlock()
	a, se, e := st.session(req.in)
	if e != nil {
		return nil, e
	}
	hits, _, _ := st.recommendations(a, se)
	current := map[string]bool{}
	for _, h := range hits {
		current[wsdmRecID(se, h.c)] = true
	}
	accepted, errs := []any{}, []any{}
	for _, id := range lcoreStrings(lcoreList(req.in, "recommendationIds")) {
		if !current[id] {
			errs = append(errs, map[string]any{"recommendationId": id, "message": "recommendation " + id + " was not found"})
			continue
		}
		if len(se.notified) >= wsdmMaxNotified {
			se.notified = map[string]bool{}
		}
		se.notified[id] = true
		accepted = append(accepted, id)
	}
	return map[string]any{"recommendationIds": accepted, "errors": errs}, nil
}
