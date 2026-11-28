package services

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"raahi-backend/config"
	"raahi-backend/models"
	"raahi-backend/utils"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const maxCatalogEntries = 10000

// BackfillStats summarizes a MongoDB-to-Elasticsearch/catalog backfill run.
type BackfillStats struct {
	RidesScanned     int  `json:"ridesScanned"`
	RecentScanned    int  `json:"recentScanned"`
	UniqueLocations  int  `json:"uniqueLocations"`
	ElasticsearchHit bool `json:"elasticsearchEnabled"`
	IndexedCount     int  `json:"indexedCount"`
}

// NominatimSearchFunc abstracts external Nominatim lookup for testability.
type NominatimSearchFunc func(ctx context.Context, query string) ([]map[string]interface{}, error)

// LocationSearchService coordinates Elasticsearch fuzzy/autocomplete search,
// in-memory Damerau-Levenshtein fallback, Nominatim hybrid enrichment, and MongoDB sync.
type LocationSearchService struct {
	esClient        *ESClient
	nominatimSearch NominatimSearchFunc

	mu      sync.RWMutex
	catalog map[string]*LocationDocument

	initOnce sync.Once
}

var (
	defaultServiceMu sync.RWMutex
	defaultService   = NewLocationSearchService(NewESClient(LoadESConfigFromEnv()), utils.SearchLocationsContext)
)

// NewLocationSearchService constructs a LocationSearchService with curated seed locations preloaded.
func NewLocationSearchService(esClient *ESClient, nominatimFn NominatimSearchFunc) *LocationSearchService {
	if nominatimFn == nil {
		nominatimFn = utils.SearchLocationsContext
	}
	svc := &LocationSearchService{
		esClient:        esClient,
		nominatimSearch: nominatimFn,
		catalog:         make(map[string]*LocationDocument, 256),
	}
	for _, doc := range CuratedRegionalLocations() {
		svc.upsertCatalogLocked(doc)
	}
	return svc
}

// GetLocationSearchService returns the shared LocationSearchService singleton.
func GetLocationSearchService() *LocationSearchService {
	defaultServiceMu.RLock()
	svc := defaultService
	defaultServiceMu.RUnlock()
	return svc
}

// SetLocationSearchServiceForTest swaps the shared LocationSearchService for tests and returns a restore func.
func SetLocationSearchServiceForTest(svc *LocationSearchService) func() {
	defaultServiceMu.Lock()
	prev := defaultService
	defaultService = svc
	defaultServiceMu.Unlock()
	return func() {
		defaultServiceMu.Lock()
		defaultService = prev
		defaultServiceMu.Unlock()
	}
}

// InitializeLocationSearch initializes the global service, registers Nominatim write-through,
// and triggers asynchronous Elasticsearch index setup, seed sync, and MongoDB backfill.
func InitializeLocationSearch() {
	svc := NewLocationSearchService(NewESClient(LoadESConfigFromEnv()), utils.SearchLocationsContext)
	defaultServiceMu.Lock()
	defaultService = svc
	defaultServiceMu.Unlock()

	utils.RegisterLocationSyncHook(func(ctx context.Context, records []utils.ExternalLocationRecord) {
		svc.IndexExternalLocations(ctx, records)
	})

	svc.StartBackgroundBootstrap()
}

// StartBackgroundBootstrap ensures ES index/seed/Mongo backfill run asynchronously without delaying startup.
func (s *LocationSearchService) StartBackgroundBootstrap() {
	s.initOnce.Do(func() {
		utils.SubmitBackgroundTask(func(bgCtx context.Context) {
			bootCtx, cancel := context.WithTimeout(bgCtx, 30*time.Second)
			defer cancel()

			if s.esClient != nil && s.esClient.IsEnabled() {
				if err := s.esClient.EnsureIndex(bootCtx); err != nil {
					log.Printf("[LocationSearch][WARN] Elasticsearch index setup skipped (%v) — using local fuzzy/Nominatim fallback", err)
				} else {
					seedDocs := CuratedRegionalLocations()
					if n, err := s.esClient.BulkUpsertLocations(bootCtx, seedDocs); err != nil {
						log.Printf("[LocationSearch][WARN] Curated seed bulk upsert partial/failed (indexed=%d): %v", n, err)
					} else {
						log.Printf("✅ Elasticsearch location index ready (%s, seeded=%d)", s.esClient.IndexName(), n)
					}
				}
			} else {
				log.Println("ℹ️ ELASTICSEARCH_URL not set — location search running in local fuzzy + Nominatim fallback mode")
			}

			if stats, err := s.BackfillFromMongo(bootCtx); err != nil {
				log.Printf("[LocationSearch][WARN] MongoDB location backfill skipped: %v", err)
			} else if stats.UniqueLocations > 0 {
				log.Printf("✅ Location backfill synced %d unique places (%d rides, %d recent_routes)",
					stats.UniqueLocations, stats.RidesScanned, stats.RecentScanned)
			}
		})
	})
}

func (s *LocationSearchService) upsertCatalogLocked(incoming *LocationDocument) {
	if incoming == nil || incoming.ID == "" || strings.TrimSpace(incoming.Name) == "" {
		return
	}

	existing, exists := s.catalog[incoming.ID]
	if !exists {
		if len(s.catalog) >= maxCatalogEntries {
			s.evictLowestPriorityLocked()
		}
		copyDoc := cloneLocationDoc(incoming)
		s.catalog[incoming.ID] = copyDoc
		return
	}

	// Merge without clobbering richer existing coordinates, aliases, or higher counters
	if len(incoming.DisplayName) > len(existing.DisplayName) {
		existing.DisplayName = incoming.DisplayName
	}
	if existing.Subtitle == "" && incoming.Subtitle != "" {
		existing.Subtitle = incoming.Subtitle
	}
	if existing.State == "" && incoming.State != "" {
		existing.State = incoming.State
	}
	if existing.District == "" && incoming.District != "" {
		existing.District = incoming.District
	}
	if existing.PlaceType == "" || existing.PlaceType == "place" {
		if incoming.PlaceType != "" {
			existing.PlaceType = incoming.PlaceType
		}
	}
	if existing.Location == nil && incoming.Location != nil {
		existing.Location = &GeoPoint{Lat: incoming.Location.Lat, Lon: incoming.Location.Lon}
	}
	existing.Aliases = mergeUniqueStrings(existing.Aliases, incoming.Aliases)
	existing.Roles = mergeUniqueStrings(existing.Roles, incoming.Roles)
	existing.Fields = mergeUniqueStrings(existing.Fields, incoming.Fields)
	existing.Sources = mergeUniqueStrings(existing.Sources, incoming.Sources)

	if incoming.PickupCount > existing.PickupCount {
		existing.PickupCount = incoming.PickupCount
	}
	if incoming.DropoffCount > existing.DropoffCount {
		existing.DropoffCount = incoming.DropoffCount
	}
	if incoming.DriverRouteCount > existing.DriverRouteCount {
		existing.DriverRouteCount = incoming.DriverRouteCount
	}
	if incoming.Popularity > existing.Popularity {
		existing.Popularity = incoming.Popularity
	}
	if incoming.UpdatedAt != "" {
		existing.UpdatedAt = incoming.UpdatedAt
	}
}

func (s *LocationSearchService) evictLowestPriorityLocked() {
	var victimID string
	lowestPop := math.MaxFloat64
	for id, doc := range s.catalog {
		if containsString(doc.Sources, "curated") {
			continue
		}
		if doc.Popularity < lowestPop {
			lowestPop = doc.Popularity
			victimID = id
		}
	}
	if victimID != "" {
		delete(s.catalog, victimID)
	}
}

func (s *LocationSearchService) snapshotCatalog() []*LocationDocument {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*LocationDocument, 0, len(s.catalog))
	for _, doc := range s.catalog {
		out = append(out, cloneLocationDoc(doc))
	}
	return out
}

func (s *LocationSearchService) upsertAndSyncDocs(ctx context.Context, docs []*LocationDocument) int {
	if len(docs) == 0 {
		return 0
	}
	merged := make([]*LocationDocument, 0, len(docs))
	s.mu.Lock()
	for _, doc := range docs {
		if doc == nil || doc.ID == "" || strings.TrimSpace(doc.Name) == "" {
			continue
		}
		s.upsertCatalogLocked(doc)
		merged = append(merged, cloneLocationDoc(s.catalog[doc.ID]))
	}
	s.mu.Unlock()

	if s.esClient != nil && s.esClient.IsEnabled() && len(merged) > 0 {
		if err := s.esClient.EnsureIndex(ctx); err != nil {
			log.Printf("[LocationSearch][WARN] ES EnsureIndex skipped during sync: %v", err)
			return 0
		}
		n, err := s.esClient.BulkUpsertLocations(ctx, merged)
		if err != nil {
			log.Printf("[LocationSearch][WARN] ES bulk sync partial/failed (upserted=%d): %v", n, err)
		}
		return n
	}
	return 0
}

// BuildElasticsearchSearchQuery constructs the Elasticsearch query DSL with prefix autocomplete,
// Damerau-Levenshtein fuzziness, role/field/popularity scoring, optional geo decay, and highlighting.
func BuildElasticsearchSearchQuery(req LocationSearchRequest) map[string]interface{} {
	qTrim := strings.TrimSpace(req.Query)
	qLower := strings.ToLower(qTrim)
	limit := req.Limit
	if limit <= 0 {
		limit = 8
	}
	fetchSize := limit * 2
	if fetchSize < 15 {
		fetchSize = 15
	}

	prefixLength := 1
	if len([]rune(qLower)) >= 6 {
		prefixLength = 0
	}

	shouldClauses := []interface{}{
		map[string]interface{}{
			"term": map[string]interface{}{
				"name.keyword": map[string]interface{}{
					"value": qLower,
					"boost": 12.0,
				},
			},
		},
		map[string]interface{}{
			"prefix": map[string]interface{}{
				"name.keyword": map[string]interface{}{
					"value": qLower,
					"boost": 6.5,
				},
			},
		},
		map[string]interface{}{
			"multi_match": map[string]interface{}{
				"query":       qTrim,
				"fields":      []string{"name^4.5", "aliases^3.5", "display_name^2.0"},
				"type":        "best_fields",
				"tie_breaker": 0.3,
				"boost":       2.5,
			},
		},
		map[string]interface{}{
			"multi_match": map[string]interface{}{
				"query":               qTrim,
				"fields":              []string{"name.fuzzy^3.5", "aliases.fuzzy^3.0", "display_name.fuzzy^1.5"},
				"type":                "best_fields",
				"fuzziness":           "AUTO",
				"prefix_length":       prefixLength,
				"fuzzy_transpositions": true,
				"max_expansions":      50,
				"tie_breaker":         0.3,
				"boost":               1.8,
			},
		},
	}

	functions := []interface{}{
		map[string]interface{}{
			"field_value_factor": map[string]interface{}{
				"field":    "popularity",
				"factor":   0.25,
				"modifier": "log1p",
				"missing":  0,
			},
		},
	}

	switch req.Field {
	case "pickup":
		functions = append(functions, map[string]interface{}{
			"field_value_factor": map[string]interface{}{
				"field":    "pickup_count",
				"factor":   0.3,
				"modifier": "log1p",
				"missing":  0,
			},
		})
	case "dropoff":
		functions = append(functions, map[string]interface{}{
			"field_value_factor": map[string]interface{}{
				"field":    "dropoff_count",
				"factor":   0.3,
				"modifier": "log1p",
				"missing":  0,
			},
		})
	case "landmark":
		functions = append(functions, map[string]interface{}{
			"filter": map[string]interface{}{
				"term": map[string]interface{}{"place_type": "landmark"},
			},
			"weight": 1.6,
		})
	}

	if req.Role == "driver" {
		functions = append(functions,
			map[string]interface{}{
				"filter": map[string]interface{}{
					"term": map[string]interface{}{"roles": "driver"},
				},
				"weight": 1.25,
			},
			map[string]interface{}{
				"field_value_factor": map[string]interface{}{
					"field":    "driver_route_count",
					"factor":   0.25,
					"modifier": "log1p",
					"missing":  0,
				},
			},
		)
	} else if req.Role == "passenger" || req.Role == "parceller" || req.Role == "user" {
		functions = append(functions, map[string]interface{}{
			"filter": map[string]interface{}{
				"term": map[string]interface{}{"roles": req.Role},
			},
			"weight": 1.15,
		})
	}

	if req.HasGeo {
		functions = append(functions, map[string]interface{}{
			"filter": map[string]interface{}{
				"exists": map[string]interface{}{"field": "location"},
			},
			"gauss": map[string]interface{}{
				"location": map[string]interface{}{
					"origin": map[string]float64{"lat": req.Lat, "lon": req.Lng},
					"scale":  "35km",
					"offset": "5km",
					"decay":  0.5,
				},
			},
			"weight": 3.0,
		})
	}

	return map[string]interface{}{
		"size": fetchSize,
		"query": map[string]interface{}{
			"function_score": map[string]interface{}{
				"query": map[string]interface{}{
					"bool": map[string]interface{}{
						"should":               shouldClauses,
						"minimum_should_match": 1,
					},
				},
				"functions":  functions,
				"score_mode": "sum",
				"boost_mode": "sum",
			},
		},
		"highlight": map[string]interface{}{
			"pre_tags":  []string{"<em>"},
			"post_tags": []string{"</em>"},
			"fields": map[string]interface{}{
				"name":         map[string]interface{}{"number_of_fragments": 1},
				"name.fuzzy":   map[string]interface{}{"number_of_fragments": 1},
				"aliases":      map[string]interface{}{"number_of_fragments": 1},
				"display_name": map[string]interface{}{"number_of_fragments": 1},
			},
		},
	}
}

// Search executes Elasticsearch fuzzy/autocomplete search with hybrid Nominatim enrichment
// and graceful local Damerau-Levenshtein + Nominatim fallback when ES is disabled or unavailable.
func (s *LocationSearchService) Search(ctx context.Context, req LocationSearchRequest) (LocationSearchResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Limit <= 0 {
		req.Limit = 8
	}
	if req.Limit > 20 {
		req.Limit = 20
	}

	resp := LocationSearchResponse{
		Query:   req.Query,
		Field:   req.Field,
		Role:    req.Role,
		Source:  "fallback",
		Results: []LocationSearchResult{},
	}

	var esHits []LocationSearchResult
	esSucceeded := false

	if s.esClient != nil && s.esClient.IsEnabled() {
		dsl := BuildElasticsearchSearchQuery(req)
		rawHits, err := s.esClient.Search(ctx, dsl)
		if err != nil {
			log.Printf("[LocationSearch][WARN] ES search failed (%v) — falling back to local fuzzy + Nominatim", err)
		} else {
			esSucceeded = true
			esHits = s.convertESHits(rawHits, req)
			if len(esHits) > 0 {
				if len(esHits) > req.Limit {
					esHits = esHits[:req.Limit]
				}
				resp.Source = "elasticsearch"
				resp.Results = esHits
				return resp, nil
			}
		}
	}

	// Local in-memory Damerau-Levenshtein fuzzy search
	catalogSnap := s.snapshotCatalog()
	localHits := SearchCatalogFuzzy(catalogSnap, req)

	// Merge ES hits (if ES succeeded) and local hits
	combined := mergeLocationResults(esHits, localHits)
	usedNominatim := false
	var nominatimErr error

	bestLocalScore := 0.0
	if len(combined) > 0 {
		bestLocalScore = combined[0].Score
	}

	// Enrich via Nominatim only when local/ES found nothing or only weak matches (<75) for >=2-char queries
	needNominatim := len(combined) == 0 || (len(combined) < 2 && bestLocalScore < 75.0)
	if needNominatim && len([]rune(strings.TrimSpace(req.Query))) >= 2 && s.nominatimSearch != nil {
		nomCtx, cancel := context.WithTimeout(ctx, 2800*time.Millisecond)
		rawNom, err := s.nominatimSearch(nomCtx, req.Query)
		cancel()
		if err != nil {
			nominatimErr = err
		} else if len(rawNom) > 0 {
			usedNominatim = true
			nomDocs := convertNominatimToDocs(rawNom)
			// Persist Nominatim hits into local catalog & ES asynchronously
			if len(nomDocs) > 0 {
				docsCopy := append([]*LocationDocument(nil), nomDocs...)
				utils.SubmitBackgroundTask(func(bgCtx context.Context) {
					syncCtx, syncCancel := context.WithTimeout(bgCtx, 5*time.Second)
					defer syncCancel()
					s.upsertAndSyncDocs(syncCtx, docsCopy)
				})
			}
			nomResults := scoreNominatimDocs(nomDocs, req)
			combined = mergeLocationResults(combined, nomResults)
		}
	}

	if len(combined) == 0 && !esSucceeded && nominatimErr != nil {
		return resp, nominatimErr
	}

	if len(combined) > req.Limit {
		combined = combined[:req.Limit]
	}
	resp.Results = combined
	switch {
	case esSucceeded && usedNominatim:
		resp.Source = "hybrid"
	case esSucceeded:
		resp.Source = "elasticsearch"
	default:
		resp.Source = "fallback"
	}
	return resp, nil
}

func (s *LocationSearchService) convertESHits(rawHits []esSearchHit, req LocationSearchRequest) []LocationSearchResult {
	out := make([]LocationSearchResult, 0, len(rawHits))
	seen := make(map[string]bool, len(rawHits))

	for _, hit := range rawHits {
		doc := hit.Source
		if strings.TrimSpace(doc.Name) == "" {
			continue
		}
		if doc.ID == "" {
			doc.ID = hit.ID
		}
		normKey := BuildLocationDocID(doc.Name)
		if seen[normKey] {
			continue
		}
		seen[normKey] = true

		var lat, lon, distKm float64
		if doc.Location != nil {
			lat = doc.Location.Lat
			lon = doc.Location.Lon
			if req.HasGeo && (lat != 0 || lon != 0) {
				distKm = math.Round(computeHaversineKm(req.Lat, req.Lng, lat, lon)*100) / 100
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

		matchedField, highlights := extractESHighlights(hit.Highlight, doc.Name, displayName, req.Query)
		placeID := doc.PlaceID
		if placeID == "" {
			placeID = doc.ID
		}

		out = append(out, LocationSearchResult{
			ID:           doc.ID,
			PlaceID:      placeID,
			Name:         doc.Name,
			DisplayName:  displayName,
			Subtitle:     subtitle,
			Type:         defaultPlaceType(doc.PlaceType),
			Lat:          lat,
			Lon:          lon,
			Lng:          lon,
			Score:        math.Round(hit.Score*100) / 100,
			DistanceKm:   distKm,
			MatchedField: matchedField,
			Highlights:   highlights,
			Source:       "elasticsearch",
		})
	}
	return out
}

func extractESHighlights(hl map[string][]string, name, displayName, query string) (string, []string) {
	priority := []struct {
		key   string
		field string
	}{
		{"name", "name"},
		{"name.fuzzy", "name"},
		{"aliases", "aliases"},
		{"display_name", "display_name"},
	}
	for _, p := range priority {
		if vals := hl[p.key]; len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
			clean := SanitizeHighlightSnippet(vals[0])
			if clean != "" {
				return p.field, []string{clean}
			}
		}
	}

	fallback := BuildHighlightSnippet(name, query, "")
	if fallback != "" {
		return "name", []string{fallback}
	}
	if displayName != "" {
		return "display_name", []string{SanitizeHighlightSnippet(displayName)}
	}
	return "name", []string{}
}

func convertNominatimToDocs(raw []map[string]interface{}) []*LocationDocument {
	now := time.Now().UTC().Format(time.RFC3339)
	docs := make([]*LocationDocument, 0, len(raw))

	for _, item := range raw {
		displayName, _ := item["display_name"].(string)
		displayName = strings.TrimSpace(displayName)
		if displayName == "" {
			continue
		}
		primary := PrimaryLocationName(displayName)
		if primary == "" {
			continue
		}
		lat := parseAnyFloat(item["lat"])
		lon := parseAnyFloat(item["lon"])
		placeType, _ := item["type"].(string)
		if placeType == "" {
			placeType = "place"
		}
		placeID := fmt.Sprintf("%v", item["place_id"])
		if placeID == "<nil>" || placeID == "" {
			placeID = BuildLocationDocID(primary)
		}

		var geo *GeoPoint
		if lat != 0 || lon != 0 {
			geo = &GeoPoint{Lat: lat, Lon: lon}
		}

		id := BuildLocationDocID(primary)
		docs = append(docs, &LocationDocument{
			ID:          id,
			PlaceID:     placeID,
			Name:        primary,
			DisplayName: displayName,
			Subtitle:    extractSubtitle(displayName, primary),
			PlaceType:   placeType,
			Location:    geo,
			Roles:       []string{"passenger", "driver", "parceller", "user"},
			Fields:      []string{"pickup", "dropoff"},
			Popularity:  25,
			Sources:     []string{"nominatim"},
			UpdatedAt:   now,
		})
	}
	return docs
}

func scoreNominatimDocs(docs []*LocationDocument, req LocationSearchRequest) []LocationSearchResult {
	// Score with fuzzy matcher first; keep any remaining Nominatim hits in upstream order if exact token wasn't matched.
	fuzzyScored := SearchCatalogFuzzy(docs, req)
	seen := make(map[string]bool, len(fuzzyScored))
	for i := range fuzzyScored {
		fuzzyScored[i].Source = "nominatim"
		seen[fuzzyScored[i].ID] = true
	}
	for i, doc := range docs {
		if seen[doc.ID] {
			continue
		}
		seen[doc.ID] = true
		var lat, lon, distKm float64
		if doc.Location != nil {
			lat = doc.Location.Lat
			lon = doc.Location.Lon
			if req.HasGeo && (lat != 0 || lon != 0) {
				distKm = math.Round(computeHaversineKm(req.Lat, req.Lng, lat, lon)*100) / 100
			}
		}
		hl := BuildHighlightSnippet(doc.DisplayName, req.Query, "")
		highlights := []string{}
		if hl != "" {
			highlights = []string{hl}
		}
		fuzzyScored = append(fuzzyScored, LocationSearchResult{
			ID:           doc.ID,
			PlaceID:      doc.PlaceID,
			Name:         doc.Name,
			DisplayName:  doc.DisplayName,
			Subtitle:     doc.Subtitle,
			Type:         defaultPlaceType(doc.PlaceType),
			Lat:          lat,
			Lon:          lon,
			Lng:          lon,
			Score:        math.Max(10, 35.0-float64(i)*2.0),
			DistanceKm:   distKm,
			MatchedField: "display_name",
			Highlights:   highlights,
			Source:       "nominatim",
		})
	}
	return fuzzyScored
}

func mergeLocationResults(primary, secondary []LocationSearchResult) []LocationSearchResult {
	merged := make([]LocationSearchResult, 0, len(primary)+len(secondary))
	seenID := make(map[string]bool, len(primary)+len(secondary))
	seenName := make(map[string]bool, len(primary)+len(secondary))

	add := func(item LocationSearchResult) {
		normName := NormalizeLocationText(PrimaryLocationName(item.Name))
		if item.ID != "" && seenID[item.ID] {
			return
		}
		if normName != "" && seenName[normName] {
			return
		}
		if item.ID != "" {
			seenID[item.ID] = true
		}
		if normName != "" {
			seenName[normName] = true
		}
		if item.Highlights == nil {
			item.Highlights = []string{}
		}
		merged = append(merged, item)
	}

	for _, item := range primary {
		add(item)
	}
	for _, item := range secondary {
		add(item)
	}
	return merged
}

// IndexRideLocationsAsync asynchronously indexes a newly posted ride's pickup, dropoff, route,
// and discovered stops into the local catalog and Elasticsearch.
func IndexRideLocationsAsync(ride models.Ride, pickupLat, pickupLon float64, hasPickupGeo bool, dropoffLat, dropoffLon float64, hasDropoffGeo bool) {
	svc := GetLocationSearchService()
	if svc == nil {
		return
	}
	utils.SubmitBackgroundTask(func(bgCtx context.Context) {
		ctx, cancel := context.WithTimeout(bgCtx, 5*time.Second)
		defer cancel()
		svc.IndexRideLocations(ctx, ride, pickupLat, pickupLon, hasPickupGeo, dropoffLat, dropoffLon, hasDropoffGeo)
	})
}

// IndexRideLocations indexes a ride's locations synchronously into the catalog and Elasticsearch.
func (s *LocationSearchService) IndexRideLocations(ctx context.Context, ride models.Ride, pickupLat, pickupLon float64, hasPickupGeo bool, dropoffLat, dropoffLon float64, hasDropoffGeo bool) {
	now := time.Now().UTC().Format(time.RFC3339)
	acc := make(map[string]*LocationDocument)

	addStop := func(rawName string, lat, lon float64, hasGeo bool, field string, isDriver bool, src string) {
		clean := strings.TrimSpace(rawName)
		if clean == "" {
			return
		}
		primary := PrimaryLocationName(clean)
		id := BuildLocationDocID(primary)
		if id == "" {
			return
		}
		doc, ok := acc[id]
		if !ok {
			doc = &LocationDocument{
				ID:          id,
				PlaceID:     id,
				Name:        primary,
				DisplayName: clean,
				Subtitle:    extractSubtitle(clean, primary),
				PlaceType:   "stop",
				Roles:       []string{"passenger", "driver", "parceller", "user"},
				Fields:      []string{"pickup", "dropoff"},
				Popularity:  30,
				Sources:     []string{src},
				UpdatedAt:   now,
			}
			acc[id] = doc
		}
		if hasGeo && (lat != 0 || lon != 0) && doc.Location == nil {
			doc.Location = &GeoPoint{Lat: lat, Lon: lon}
		}
		if field == "pickup" {
			doc.PickupCount++
		} else if field == "dropoff" {
			doc.DropoffCount++
		}
		if isDriver {
			doc.DriverRouteCount++
		}
		doc.Popularity += 2
	}

	addStop(ride.Pickup, pickupLat, pickupLon, hasPickupGeo, "pickup", true, "ride")
	addStop(ride.Dropoff, dropoffLat, dropoffLon, hasDropoffGeo, "dropoff", true, "ride")
	for _, stopName := range ride.Route {
		addStop(stopName, 0, 0, false, "", true, "ride")
	}
	for _, stop := range ride.DiscoveredStops {
		addStop(stop.Name, stop.Lat, stop.Lon, stop.Lat != 0 || stop.Lon != 0, "", true, "discovered_stop")
	}

	docs := make([]*LocationDocument, 0, len(acc))
	for _, doc := range acc {
		docs = append(docs, doc)
	}
	s.upsertAndSyncDocs(ctx, docs)
}

// IndexRecentRouteAsync asynchronously indexes a user's recent pickup/dropoff pair.
func IndexRecentRouteAsync(pickup, dropoff, rideType string) {
	svc := GetLocationSearchService()
	if svc == nil {
		return
	}
	utils.SubmitBackgroundTask(func(bgCtx context.Context) {
		ctx, cancel := context.WithTimeout(bgCtx, 5*time.Second)
		defer cancel()
		svc.IndexRecentRoute(ctx, pickup, dropoff, rideType)
	})
}

// IndexRecentRoute indexes a recent_route pickup/dropoff pair synchronously.
func (s *LocationSearchService) IndexRecentRoute(ctx context.Context, pickup, dropoff, rideType string) {
	now := time.Now().UTC().Format(time.RFC3339)
	role := "passenger"
	if strings.EqualFold(strings.TrimSpace(rideType), "parcel") {
		role = "parceller"
	}
	var docs []*LocationDocument
	for _, pair := range []struct {
		raw   string
		field string
	}{
		{pickup, "pickup"},
		{dropoff, "dropoff"},
	} {
		clean := strings.TrimSpace(pair.raw)
		if clean == "" {
			continue
		}
		primary := PrimaryLocationName(clean)
		id := BuildLocationDocID(primary)
		if id == "" {
			continue
		}
		doc := &LocationDocument{
			ID:          id,
			PlaceID:     id,
			Name:        primary,
			DisplayName: clean,
			Subtitle:    extractSubtitle(clean, primary),
			PlaceType:   "stop",
			Roles:       []string{role, "user"},
			Fields:      []string{pair.field},
			Popularity:  20,
			Sources:     []string{"recent_route"},
			UpdatedAt:   now,
		}
		if pair.field == "pickup" {
			doc.PickupCount = 1
		} else {
			doc.DropoffCount = 1
		}
		docs = append(docs, doc)
	}
	s.upsertAndSyncDocs(ctx, docs)
}

// IndexExternalLocations indexes freshly discovered Nominatim/geocoding records.
func (s *LocationSearchService) IndexExternalLocations(ctx context.Context, records []utils.ExternalLocationRecord) {
	if len(records) == 0 {
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	docs := make([]*LocationDocument, 0, len(records))
	seen := make(map[string]bool, len(records))

	for _, rec := range records {
		name := strings.TrimSpace(rec.Name)
		if name == "" {
			name = PrimaryLocationName(rec.DisplayName)
		}
		if name == "" {
			continue
		}
		id := BuildLocationDocID(name)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true

		disp := strings.TrimSpace(rec.DisplayName)
		if disp == "" {
			disp = name
		}
		placeID := strings.TrimSpace(rec.PlaceID)
		if placeID == "" {
			placeID = id
		}
		var geo *GeoPoint
		if rec.Lat != 0 || rec.Lon != 0 {
			geo = &GeoPoint{Lat: rec.Lat, Lon: rec.Lon}
		}
		src := strings.TrimSpace(rec.Source)
		if src == "" {
			src = "nominatim"
		}
		docs = append(docs, &LocationDocument{
			ID:          id,
			PlaceID:     placeID,
			Name:        name,
			DisplayName: disp,
			Subtitle:    extractSubtitle(disp, name),
			PlaceType:   defaultPlaceType(rec.PlaceType),
			Location:    geo,
			Roles:       []string{"passenger", "driver", "parceller", "user"},
			Fields:      []string{"pickup", "dropoff"},
			Popularity:  25,
			Sources:     []string{src},
			UpdatedAt:   now,
		})
	}
	s.upsertAndSyncDocs(ctx, docs)
}

// BackfillFromMongo aggregates distinct locations from MongoDB `rides` and `recent_routes`
// and syncs them into the in-memory fuzzy catalog and Elasticsearch.
func (s *LocationSearchService) BackfillFromMongo(ctx context.Context) (BackfillStats, error) {
	var stats BackfillStats
	if s.esClient != nil && s.esClient.IsEnabled() {
		stats.ElasticsearchHit = true
	}
	if config.Database == nil {
		return stats, nil
	}

	now := time.Now().UTC().Format(time.RFC3339)
	agg := make(map[string]*LocationDocument)
	for _, seed := range CuratedRegionalLocations() {
		agg[seed.ID] = cloneLocationDoc(seed)
	}

	ensureDoc := func(raw string, lat, lon float64, src string) *LocationDocument {
		clean := strings.TrimSpace(raw)
		if clean == "" {
			return nil
		}
		primary := PrimaryLocationName(clean)
		id := BuildLocationDocID(primary)
		if id == "" {
			return nil
		}
		doc, ok := agg[id]
		if !ok {
			doc = &LocationDocument{
				ID:          id,
				PlaceID:     id,
				Name:        primary,
				DisplayName: clean,
				Subtitle:    extractSubtitle(clean, primary),
				PlaceType:   "stop",
				Roles:       []string{"passenger", "driver", "parceller", "user"},
				Fields:      []string{"pickup", "dropoff"},
				Popularity:  20,
				Sources:     []string{src},
				UpdatedAt:   now,
			}
			agg[id] = doc
		} else {
			doc.Sources = mergeUniqueStrings(doc.Sources, []string{src})
		}
		if doc.Location == nil && (lat != 0 || lon != 0) {
			doc.Location = &GeoPoint{Lat: lat, Lon: lon}
		}
		return doc
	}

	ridesCol := config.SecondaryCollection("rides")
	if ridesCol == nil {
		ridesCol = config.Database.Collection("rides")
	}
	if ridesCol != nil {
		cursor, err := ridesCol.Find(
			ctx,
			bson.M{},
			options.Find().
				SetProjection(bson.M{"pickup": 1, "dropoff": 1, "route": 1, "discoveredStops": 1}).
				SetSort(bson.D{{Key: "createdAt", Value: -1}}).
				SetLimit(2000),
		)
		if err != nil {
			return stats, fmt.Errorf("query rides for location backfill: %w", err)
		}
		defer cursor.Close(ctx)

		for cursor.Next(ctx) {
			var ride models.Ride
			if err := cursor.Decode(&ride); err != nil {
				continue
			}
			stats.RidesScanned++

			if doc := ensureDoc(ride.Pickup, 0, 0, "ride"); doc != nil {
				doc.PickupCount++
				doc.DriverRouteCount++
				doc.Popularity += 2
			}
			if doc := ensureDoc(ride.Dropoff, 0, 0, "ride"); doc != nil {
				doc.DropoffCount++
				doc.DriverRouteCount++
				doc.Popularity += 2
			}
			for _, stopName := range ride.Route {
				if doc := ensureDoc(stopName, 0, 0, "ride"); doc != nil {
					doc.DriverRouteCount++
					doc.Popularity += 0.5
				}
			}
			for _, stop := range ride.DiscoveredStops {
				if doc := ensureDoc(stop.Name, stop.Lat, stop.Lon, "discovered_stop"); doc != nil {
					doc.DriverRouteCount++
					doc.Popularity += 0.5
				}
			}
		}
		if err := cursor.Err(); err != nil {
			return stats, fmt.Errorf("iterate rides for location backfill: %w", err)
		}
	}

	recentCol := config.SecondaryCollection("recent_routes")
	if recentCol == nil {
		recentCol = config.Database.Collection("recent_routes")
	}
	if recentCol != nil {
		rCursor, err := recentCol.Find(
			ctx,
			bson.M{},
			options.Find().
				SetProjection(bson.M{"pickup": 1, "dropoff": 1, "rideType": 1}).
				SetSort(bson.D{{Key: "createdAt", Value: -1}}).
				SetLimit(2000),
		)
		if err != nil {
			return stats, fmt.Errorf("query recent_routes for location backfill: %w", err)
		}
		defer rCursor.Close(ctx)

		for rCursor.Next(ctx) {
			var rec struct {
				Pickup   string `bson:"pickup"`
				Dropoff  string `bson:"dropoff"`
				RideType string `bson:"rideType"`
			}
			if err := rCursor.Decode(&rec); err != nil {
				continue
			}
			stats.RecentScanned++

			if doc := ensureDoc(rec.Pickup, 0, 0, "recent_route"); doc != nil {
				doc.PickupCount++
				doc.Popularity += 1
			}
			if doc := ensureDoc(rec.Dropoff, 0, 0, "recent_route"); doc != nil {
				doc.DropoffCount++
				doc.Popularity += 1
			}
		}
		if err := rCursor.Err(); err != nil {
			return stats, fmt.Errorf("iterate recent_routes for location backfill: %w", err)
		}
	}

	docs := make([]*LocationDocument, 0, len(agg))
	for _, doc := range agg {
		docs = append(docs, doc)
	}
	sort.Slice(docs, func(i, j int) bool {
		return docs[i].Popularity > docs[j].Popularity
	})
	stats.UniqueLocations = len(docs)
	stats.IndexedCount = s.upsertAndSyncDocs(ctx, docs)
	return stats, nil
}

func cloneLocationDoc(src *LocationDocument) *LocationDocument {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Location != nil {
		gp := *src.Location
		cp.Location = &gp
	}
	if src.Aliases != nil {
		cp.Aliases = append([]string(nil), src.Aliases...)
	}
	if src.Roles != nil {
		cp.Roles = append([]string(nil), src.Roles...)
	}
	if src.Fields != nil {
		cp.Fields = append([]string(nil), src.Fields...)
	}
	if src.Sources != nil {
		cp.Sources = append([]string(nil), src.Sources...)
	}
	return &cp
}

func mergeUniqueStrings(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, item := range base {
		trimmed := strings.TrimSpace(item)
		key := strings.ToLower(trimmed)
		if trimmed != "" && !seen[key] {
			seen[key] = true
			out = append(out, trimmed)
		}
	}
	for _, item := range extra {
		trimmed := strings.TrimSpace(item)
		key := strings.ToLower(trimmed)
		if trimmed != "" && !seen[key] {
			seen[key] = true
			out = append(out, trimmed)
		}
	}
	return out
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}

func parseAnyFloat(v interface{}) float64 {
	switch val := v.(type) {
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return 0
		}
		return val
	case float32:
		f := float64(val)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0
		}
		return f
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
			return 0
		}
		return parsed
	default:
		return 0
	}
}
