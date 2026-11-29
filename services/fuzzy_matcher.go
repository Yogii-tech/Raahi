package services

import (
	"html"
	"math"
	"sort"
	"strings"
	"unicode"
)

// LocationSearchRequest represents validated query parameters for location autocomplete and search.
type LocationSearchRequest struct {
	Query  string
	Field  string // "pickup", "dropoff", "landmark", or ""
	Role   string // "passenger", "driver", "parceller", "user", or ""
	Lat    float64
	Lng    float64
	HasGeo bool
	Limit  int
}

// LocationSearchResult is a single ranked location hit returned by GET /api/location/search.
type LocationSearchResult struct {
	ID           string   `json:"id"`
	PlaceID      string   `json:"place_id"`
	Name         string   `json:"name"`
	DisplayName  string   `json:"display_name"`
	Subtitle     string   `json:"subtitle"`
	Type         string   `json:"type"`
	Lat          float64  `json:"lat"`
	Lon          float64  `json:"lon"`
	Lng          float64  `json:"lng"`
	Score        float64  `json:"score"`
	DistanceKm   float64  `json:"distanceKm"`
	MatchedField string   `json:"matchedField"`
	Highlights   []string `json:"highlights"`
	Source       string   `json:"source"`
}

// LocationSearchResponse is the envelope returned by GET /api/location/search.
type LocationSearchResponse struct {
	Query   string                 `json:"query"`
	Field   string                 `json:"field"`
	Role    string                 `json:"role"`
	Source  string                 `json:"source"` // "elasticsearch", "hybrid", or "fallback"
	Results []LocationSearchResult `json:"results"`
}

// GeoPoint represents an Elasticsearch geo_point object.
type GeoPoint struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// LocationDocument represents a location indexed in Elasticsearch and the local fallback catalog.
type LocationDocument struct {
	ID               string    `json:"id"`
	PlaceID          string    `json:"place_id,omitempty"`
	Name             string    `json:"name"`
	DisplayName      string    `json:"display_name"`
	Subtitle         string    `json:"subtitle,omitempty"`
	Aliases          []string  `json:"aliases,omitempty"`
	State            string    `json:"state,omitempty"`
	District         string    `json:"district,omitempty"`
	Country          string    `json:"country,omitempty"`
	PlaceType        string    `json:"place_type"`
	Location         *GeoPoint `json:"location,omitempty"`
	Roles            []string  `json:"roles,omitempty"`
	Fields           []string  `json:"fields,omitempty"`
	PickupCount      int64     `json:"pickup_count"`
	DropoffCount     int64     `json:"dropoff_count"`
	DriverRouteCount int64     `json:"driver_route_count"`
	Popularity       float64   `json:"popularity"`
	Sources          []string  `json:"sources,omitempty"`
	UpdatedAt        string    `json:"updated_at,omitempty"`
}

// NormalizeLocationText lowercases, trims, strips basic punctuation, and collapses whitespace.
func NormalizeLocationText(raw string) string {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	lastSpace := false
	for _, r := range trimmed {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if unicode.IsSpace(r) || r == ',' || r == '-' || r == '_' || r == '/' || r == '.' {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// PrimaryLocationName extracts the primary locality before any comma suffix.
func PrimaryLocationName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if idx := strings.Index(trimmed, ","); idx > 0 {
		primary := strings.TrimSpace(trimmed[:idx])
		if primary != "" {
			return primary
		}
	}
	return trimmed
}

// BuildLocationDocID produces a deterministic, URL-safe ID for deduplication across sources.
func BuildLocationDocID(name string) string {
	norm := NormalizeLocationText(PrimaryLocationName(name))
	if norm == "" {
		norm = NormalizeLocationText(name)
	}
	if norm == "" {
		return ""
	}
	slug := strings.ReplaceAll(norm, " ", "_")
	return "loc_" + slug
}

func tokenizeNormalized(norm string) []string {
	if norm == "" {
		return nil
	}
	return strings.Fields(norm)
}

// DamerauLevenshtein computes the optimal string alignment / restricted Damerau-Levenshtein
// edit distance between two strings (handling insertions, deletions, substitutions, and adjacent transpositions).
func DamerauLevenshtein(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}

	cols := lb + 1
	dp := make([]int, (la+1)*cols)
	for i := 0; i <= la; i++ {
		dp[i*cols] = i
	}
	for j := 0; j <= lb; j++ {
		dp[j] = j
	}

	for i := 1; i <= la; i++ {
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := dp[(i-1)*cols+j] + 1
			ins := dp[i*cols+(j-1)] + 1
			sub := dp[(i-1)*cols+(j-1)] + cost
			best := del
			if ins < best {
				best = ins
			}
			if sub < best {
				best = sub
			}
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				trans := dp[(i-2)*cols+(j-2)] + 1
				if trans < best {
					best = trans
				}
			}
			dp[i*cols+j] = best
		}
	}
	return dp[la*cols+lb]
}

// MaxFuzzyEdits returns the tolerated edit distance for a query token length.
func MaxFuzzyEdits(runeLen int) int {
	switch {
	case runeLen <= 2:
		return 0
	case runeLen <= 5:
		return 1
	default:
		return 2
	}
}

func scoreFieldMatch(normQuery string, queryTokens []string, rawCandidate string) (score float64, matchedToken string) {
	normCand := NormalizeLocationText(rawCandidate)
	if normQuery == "" || normCand == "" {
		return 0, ""
	}

	if normCand == normQuery {
		return 100.0, rawCandidate
	}

	if strings.HasPrefix(normCand, normQuery) {
		lenRatio := float64(len([]rune(normQuery))) / float64(len([]rune(normCand)))
		return 82.0 + 12.0*lenRatio, normQuery
	}

	candTokens := tokenizeNormalized(normCand)

	// Word-boundary prefix match across candidate tokens
	for _, ct := range candTokens {
		if strings.HasPrefix(ct, normQuery) {
			return 76.0, ct
		}
	}

	// Substring match
	if strings.Contains(normCand, normQuery) && len([]rune(normQuery)) >= 2 {
		return 64.0, normQuery
	}

	// Multi-token exact/prefix/fuzzy coverage
	if len(queryTokens) > 1 {
		matchedCount := 0
		totalTokenScore := 0.0
		var bestTok string
		for _, qt := range queryTokens {
			qLen := len([]rune(qt))
			maxEdits := MaxFuzzyEdits(qLen)
			bestForQ := 0.0
			for _, ct := range candTokens {
				if ct == qt {
					bestForQ = 1.0
					bestTok = ct
					break
				}
				if strings.HasPrefix(ct, qt) {
					if 0.85 > bestForQ {
						bestForQ = 0.85
						bestTok = ct
					}
					continue
				}
				if maxEdits > 0 {
					dist := DamerauLevenshtein(qt, ct)
					if dist <= maxEdits {
						sim := 1.0 - float64(dist)/float64(maxInt(qLen, len([]rune(ct))))
						if sim > bestForQ {
							bestForQ = sim
							bestTok = ct
						}
					}
				}
			}
			if bestForQ >= 0.5 {
				matchedCount++
				totalTokenScore += bestForQ
			}
		}
		if matchedCount > 0 {
			coverage := float64(matchedCount) / float64(len(queryTokens))
			avgSim := totalTokenScore / float64(len(queryTokens))
			if coverage >= 0.5 {
				return 40.0 + 38.0*avgSim, bestTok
			}
		}
	}

	// Single-token or full-string fuzzy edit-distance match
	qRuneLen := len([]rune(normQuery))
	maxEdits := MaxFuzzyEdits(qRuneLen)
	if maxEdits == 0 {
		return 0, ""
	}

	bestScore := 0.0
	// Full string distance (handles spaces/single-word places like "bageswar" -> "bageshwar")
	if absInt(len([]rune(normCand))-qRuneLen) <= maxEdits+2 {
		dist := DamerauLevenshtein(normQuery, normCand)
		if dist <= maxEdits {
			maxLen := maxInt(qRuneLen, len([]rune(normCand)))
			sim := 1.0 - float64(dist)/float64(maxLen)
			s := 48.0 + 32.0*sim
			if dist == 1 {
				s += 6.0
			}
			if s > bestScore {
				bestScore = s
				matchedToken = rawCandidate
			}
		}
	}

	// Token-level fuzzy match + prefix-fuzzy match (typing a long word with a typo)
	for _, ct := range candTokens {
		ctRunes := []rune(ct)
		ctLen := len(ctRunes)
		if absInt(ctLen-qRuneLen) <= maxEdits {
			dist := DamerauLevenshtein(normQuery, ct)
			if dist <= maxEdits {
				sim := 1.0 - float64(dist)/float64(maxInt(qRuneLen, ctLen))
				s := 44.0 + 30.0*sim
				if dist == 1 {
					s += 5.0
				}
				if s > bestScore {
					bestScore = s
					matchedToken = ct
				}
			}
		}
		if qRuneLen >= 4 && ctLen > qRuneLen {
			prefix := string(ctRunes[:qRuneLen])
			dist := DamerauLevenshtein(normQuery, prefix)
			if dist <= 1 {
				s := 46.0 + 20.0*(1.0-float64(dist)/float64(qRuneLen))
				if s > bestScore {
					bestScore = s
					matchedToken = ct
				}
			}
		}
	}

	return bestScore, matchedToken
}

func computeHaversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const earthRadiusKm = 6371.0
	dLat := (lat2 - lat1) * (math.Pi / 180.0)
	dLon := (lon2 - lon1) * (math.Pi / 180.0)
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*(math.Pi/180.0))*math.Cos(lat2*(math.Pi/180.0))*
			math.Sin(dLon/2)*math.Sin(dLon/2)
	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
	return earthRadiusKm * c
}

// SanitizeHighlightSnippet escapes any HTML characters while preserving safe <em> and </em> highlight tags.
func SanitizeHighlightSnippet(raw string) string {
	if raw == "" {
		return ""
	}
	const openSentinel = "\x00OPEN_EM\x00"
	const closeSentinel = "\x00CLOSE_EM\x00"
	s := strings.ReplaceAll(raw, "<em>", openSentinel)
	s = strings.ReplaceAll(s, "</em>", closeSentinel)
	s = html.EscapeString(s)
	s = strings.ReplaceAll(s, openSentinel, "<em>")
	s = strings.ReplaceAll(s, closeSentinel, "</em>")
	return s
}

// BuildHighlightSnippet generates an HTML-safe <em>...</em> highlight string for local/fuzzy matches.
func BuildHighlightSnippet(text, query, matchedToken string) string {
	trimmedText := strings.TrimSpace(text)
	if trimmedText == "" {
		return ""
	}
	lowerText := strings.ToLower(trimmedText)

	candidates := []string{strings.TrimSpace(query), strings.TrimSpace(matchedToken)}
	for _, needle := range candidates {
		if needle == "" {
			continue
		}
		lowerNeedle := strings.ToLower(needle)
		if idx := strings.Index(lowerText, lowerNeedle); idx >= 0 {
			end := idx + len(needle)
			if end > len(trimmedText) {
				end = len(trimmedText)
			}
			prefix := html.EscapeString(trimmedText[:idx])
			match := html.EscapeString(trimmedText[idx:end])
			suffix := html.EscapeString(trimmedText[end:])
			return prefix + "<em>" + match + "</em>" + suffix
		}
	}

	// If fuzzy match hit a word without exact substring match, highlight the best matching word.
	normQ := NormalizeLocationText(query)
	words := strings.Fields(trimmedText)
	if normQ != "" && len(words) > 0 {
		bestIdx := -1
		bestDist := math.MaxInt32
		for i, w := range words {
			nw := NormalizeLocationText(w)
			if nw == "" {
				continue
			}
			d := DamerauLevenshtein(normQ, nw)
			if d < bestDist {
				bestDist = d
				bestIdx = i
			}
		}
		if bestIdx >= 0 && bestDist <= MaxFuzzyEdits(len([]rune(normQ)))+1 {
			var parts []string
			for i, w := range words {
				escaped := html.EscapeString(w)
				if i == bestIdx {
					parts = append(parts, "<em>"+escaped+"</em>")
				} else {
					parts = append(parts, escaped)
				}
			}
			return strings.Join(parts, " ")
		}
	}

	return html.EscapeString(trimmedText)
}

// SearchCatalogFuzzy runs local Damerau-Levenshtein + prefix/token + geo + field/role ranking over docs.
func SearchCatalogFuzzy(docs []*LocationDocument, req LocationSearchRequest) []LocationSearchResult {
	normQuery := NormalizeLocationText(req.Query)
	if normQuery == "" {
		return []LocationSearchResult{}
	}
	queryTokens := tokenizeNormalized(normQuery)
	limit := req.Limit
	if limit <= 0 {
		limit = 8
	}

	type scoredHit struct {
		result LocationSearchResult
		score  float64
	}
	hits := make([]scoredHit, 0, len(docs))

	for _, doc := range docs {
		if doc == nil || strings.TrimSpace(doc.Name) == "" {
			continue
		}

		bestTextScore := 0.0
		matchedField := "name"
		matchedToken := ""

		if s, tok := scoreFieldMatch(normQuery, queryTokens, doc.Name); s > bestTextScore {
			bestTextScore = s
			matchedField = "name"
			matchedToken = tok
		}
		for _, alias := range doc.Aliases {
			if s, tok := scoreFieldMatch(normQuery, queryTokens, alias); s*0.95 > bestTextScore {
				bestTextScore = s * 0.95
				matchedField = "aliases"
				matchedToken = tok
			}
		}
		if doc.DisplayName != "" && !strings.EqualFold(doc.DisplayName, doc.Name) {
			if s, tok := scoreFieldMatch(normQuery, queryTokens, doc.DisplayName); s*0.85 > bestTextScore {
				bestTextScore = s * 0.85
				matchedField = "display_name"
				matchedToken = tok
			}
		}

		if bestTextScore <= 0 {
			continue
		}

		score := bestTextScore
		// Popularity & field/role boosts
		score += math.Log1p(math.Max(0, doc.Popularity)) * 2.2
		switch req.Field {
		case "pickup":
			score += math.Log1p(float64(maxInt64(0, doc.PickupCount))) * 2.5
		case "dropoff":
			score += math.Log1p(float64(maxInt64(0, doc.DropoffCount))) * 2.5
		case "landmark":
			if strings.EqualFold(doc.PlaceType, "landmark") {
				score += 8.0
			}
		}
		if req.Role == "driver" {
			score += math.Log1p(float64(maxInt64(0, doc.DriverRouteCount))) * 2.2
		}

		var lat, lon, distKm float64
		if doc.Location != nil {
			lat = doc.Location.Lat
			lon = doc.Location.Lon
			if req.HasGeo && (lat != 0 || lon != 0) {
				distKm = math.Round(computeHaversineKm(req.Lat, req.Lng, lat, lon)*100) / 100
				// Smooth geo proximity bonus up to +18 points near caller
				geoBonus := 18.0 * math.Exp(-(distKm*distKm)/(2*45.0*45.0))
				score += geoBonus
			}
		}

		displayName := strings.TrimSpace(doc.DisplayName)
		if displayName == "" {
			displayName = doc.Name
		}
		subtitle := strings.TrimSpace(doc.Subtitle)
		if subtitle == "" {
			subtitle = extractSubtitle(displayName, doc.Name)
		}

		snippetTarget := doc.Name
		if matchedField == "display_name" {
			snippetTarget = displayName
		}
		highlight := BuildHighlightSnippet(snippetTarget, req.Query, matchedToken)
		highlights := []string{}
		if highlight != "" {
			highlights = []string{highlight}
		}

		placeID := doc.PlaceID
		if placeID == "" {
			placeID = doc.ID
		}

		hits = append(hits, scoredHit{
			score: score,
			result: LocationSearchResult{
				ID:           doc.ID,
				PlaceID:      placeID,
				Name:         doc.Name,
				DisplayName:  displayName,
				Subtitle:     subtitle,
				Type:         defaultPlaceType(doc.PlaceType),
				Lat:          lat,
				Lon:          lon,
				Lng:          lon,
				Score:        math.Round(score*100) / 100,
				DistanceKm:   distKm,
				MatchedField: matchedField,
				Highlights:   highlights,
				Source:       "fallback",
			},
		})
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].result.Name < hits[j].result.Name
	})

	if len(hits) > limit {
		hits = hits[:limit]
	}

	out := make([]LocationSearchResult, len(hits))
	for i := range hits {
		out[i] = hits[i].result
	}
	return out
}

func extractSubtitle(displayName, primaryName string) string {
	trimmedDisp := strings.TrimSpace(displayName)
	trimmedPrimary := strings.TrimSpace(primaryName)
	if trimmedDisp == "" {
		return ""
	}
	if idx := strings.Index(trimmedDisp, ","); idx >= 0 && idx+1 < len(trimmedDisp) {
		rest := strings.TrimSpace(trimmedDisp[idx+1:])
		if rest != "" {
			return rest
		}
	}
	if strings.EqualFold(trimmedDisp, trimmedPrimary) {
		return ""
	}
	return ""
}

func defaultPlaceType(pt string) string {
	trimmed := strings.TrimSpace(pt)
	if trimmed == "" {
		return "place"
	}
	return trimmed
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
