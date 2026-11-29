package services

import (
	"strings"
	"unicode"
)

var adminLocationSynonyms = map[string][]string{
	"reema":       {"rima"},
	"rima":        {"reema"},
	"kotdwar":     {"kotdwara"},
	"kotdwara":    {"kotdwar"},
	"chaukori":    {"chakori"},
	"chakori":     {"chaukori"},
	"gopeshwar":   {"chamoli"},
	"chamoli":     {"gopeshwar"},
	"tehri":       {"new tehri"},
	"new tehri":   {"tehri"},
	"karnaprayag": {"karanprayag"},
	"karanprayag": {"karnaprayag"},
	"munsiyari":   {"munsyari"},
	"munsyari":    {"munsiyari"},
	"joshimath":   {"jyotirmath"},
	"jyotirmath":  {"joshimath"},
	"gurugram":    {"gurgaon"},
	"gurgaon":     {"gurugram"},
	"delhi":       {"new delhi", "ndls"},
	"new delhi":   {"delhi", "ndls"},
	"ndls":        {"delhi", "new delhi"},
	"kathgodam":   {"kgm"},
	"kgm":         {"kathgodam"},
	"dehradun":    {"ddn"},
	"ddn":         {"dehradun"},
	"baijnath":    {"garur"},
	"garur":       {"baijnath"},
	"ramnagar":    {"corbett", "jim corbett"},
	"corbett":     {"ramnagar"},
	"pantnagar":   {"rudrapur"},
	"rudrapur":    {"pantnagar"},
}

func containsDigit(s string) bool {
	for _, r := range s {
		if unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func collapseAlnumLower(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

type preparedAdminField struct {
	rawLower string
	alnum    string
	norm     string
	tokens   []string
}

func prepareAdminField(raw string) preparedAdminField {
	lower := strings.ToLower(strings.TrimSpace(raw))
	norm := NormalizeLocationText(lower)
	return preparedAdminField{
		rawLower: lower,
		alnum:    collapseAlnumLower(lower),
		norm:     norm,
		tokens:   tokenizeNormalized(norm),
	}
}

func tokenizeAdminQuery(rawQuery string) []string {
	trimmed := strings.ToLower(strings.TrimSpace(rawQuery))
	if trimmed == "" {
		return nil
	}
	wsTokens := strings.Fields(trimmed)
	tokens := make([]string, 0, len(wsTokens))
	for _, wt := range wsTokens {
		if containsDigit(wt) {
			// Keep IDs, phone numbers, BIDs, and plates intact so digits never split or fuzzy-match
			if clean := strings.Trim(wt, ",.;:()[]{}"); clean != "" {
				tokens = append(tokens, clean)
			}
			continue
		}
		norm := NormalizeLocationText(wt)
		if norm == "" {
			continue
		}
		tokens = append(tokens, strings.Fields(norm)...)
	}
	return tokens
}

func scoreTokenAgainstField(tok string, f preparedAdminField) float64 {
	if tok == "" || f.rawLower == "" {
		return 0
	}

	// Exact or raw substring match always takes precedence
	if strings.Contains(f.rawLower, tok) {
		for _, ct := range f.tokens {
			if ct == tok {
				return 100.0
			}
		}
		return 92.0
	}

	// Guard numeric/ID/plate tokens: allow punctuation-insensitive substring only, never edit distance
	if containsDigit(tok) {
		tokAlnum := collapseAlnumLower(tok)
		if len(tokAlnum) >= 2 && strings.Contains(f.alnum, tokAlnum) {
			return 88.0
		}
		return 0
	}

	// Prefix match on candidate tokens
	for _, ct := range f.tokens {
		if strings.HasPrefix(ct, tok) {
			return 82.0
		}
	}

	// Synonym / alias match (e.g., "rima" <-> "reema", "kotdwara" <-> "kotdwar")
	if syns, ok := adminLocationSynonyms[tok]; ok {
		for _, syn := range syns {
			if strings.Contains(f.norm, syn) {
				return 78.0
			}
			for _, ct := range f.tokens {
				if strings.HasPrefix(ct, syn) {
					return 74.0
				}
			}
		}
	}

	tokRunes := []rune(tok)
	tokLen := len(tokRunes)

	// Substring match inside normalized text for 3+ char tokens
	if tokLen >= 3 && strings.Contains(f.norm, tok) {
		return 70.0
	}

	maxEdits := MaxFuzzyEdits(tokLen)
	if maxEdits == 0 {
		return 0
	}

	best := 0.0
	for _, ct := range f.tokens {
		if containsDigit(ct) {
			continue
		}
		ctRunes := []rune(ct)
		ctLen := len(ctRunes)
		if absInt(ctLen-tokLen) <= maxEdits {
			dist := DamerauLevenshtein(tok, ct)
			if dist <= maxEdits {
				sim := 1.0 - float64(dist)/float64(maxInt(tokLen, ctLen))
				s := 54.0 + 22.0*sim
				if dist == 1 {
					s += 4.0
				}
				if s > best {
					best = s
				}
			}
		}
		// Partial long-word typing with a typo (e.g. "bagesw" vs "bageshwar")
		if tokLen >= 4 && ctLen > tokLen {
			dist := DamerauLevenshtein(tok, string(ctRunes[:tokLen]))
			if dist <= 1 {
				s := 52.0 + 14.0*(1.0-float64(dist)/float64(tokLen))
				if s > best {
					best = s
				}
			}
		}
	}

	return best
}

// ScoreAdminQuery evaluates a search query against one or more record fields using
// exact substring preservation, numeric/ID guards, location aliases, and Damerau-Levenshtein
// fuzzy matching. Multi-token queries require every token to match at least one field.
func ScoreAdminQuery(query string, fields ...string) (bool, float64) {
	qLower := strings.ToLower(strings.TrimSpace(query))
	if qLower == "" {
		return true, 1.0
	}

	prepared := make([]preparedAdminField, 0, len(fields))
	hasFullSubstr := false
	qAlnum := collapseAlnumLower(qLower)
	qHasDigits := containsDigit(qLower)

	for _, raw := range fields {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		pf := prepareAdminField(raw)
		prepared = append(prepared, pf)
		if strings.Contains(pf.rawLower, qLower) {
			hasFullSubstr = true
		} else if qHasDigits && len(qAlnum) >= 2 && strings.Contains(pf.alnum, qAlnum) {
			hasFullSubstr = true
		}
	}
	if len(prepared) == 0 {
		return false, 0
	}

	tokens := tokenizeAdminQuery(qLower)
	if len(tokens) == 0 {
		if hasFullSubstr {
			return true, 95.0
		}
		return false, 0
	}

	// Also check multi-word synonym phrases (e.g., "new tehri" <-> "tehri", "new delhi" <-> "delhi")
	normFull := NormalizeLocationText(qLower)
	if syns, ok := adminLocationSynonyms[normFull]; ok {
		for _, syn := range syns {
			for _, pf := range prepared {
				if strings.Contains(pf.norm, syn) {
					return true, 84.0
				}
			}
		}
	}

	totalScore := 0.0
	for _, tok := range tokens {
		bestForTok := 0.0
		for _, pf := range prepared {
			if s := scoreTokenAgainstField(tok, pf); s > bestForTok {
				bestForTok = s
			}
		}
		if bestForTok <= 0 {
			return false, 0
		}
		totalScore += bestForTok
	}

	avgScore := totalScore / float64(len(tokens))
	if hasFullSubstr {
		avgScore += 20.0
	}
	return true, avgScore
}

// MatchesAdminQuery reports whether query matches across fields with admin fuzzy tolerance.
func MatchesAdminQuery(query string, fields ...string) bool {
	matched, _ := ScoreAdminQuery(query, fields...)
	return matched
}
