package services

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"raahi-backend/models"
)

func TestDamerauLevenshteinAndFuzzyCatalog(t *testing.T) {
	if d := DamerauLevenshtein("bageswar", "bageshwar"); d != 1 {
		t.Fatalf("DamerauLevenshtein(bageswar, bageshwar) = %d, want 1", d)
	}
	if d := DamerauLevenshtein("almroa", "almora"); d != 1 {
		t.Fatalf("DamerauLevenshtein(almroa, almora) transposition = %d, want 1", d)
	}
	if d := DamerauLevenshtein("haldavani", "haldwani"); d != 2 {
		t.Fatalf("DamerauLevenshtein(haldavani, haldwani) = %d, want 2", d)
	}

	docs := CuratedRegionalLocations()

	cases := []struct {
		query    string
		wantName string
	}{
		{"bageswar", "Bageshwar"},
		{"almroa", "Almora"},
		{"haldavani", "Haldwani"},
		{"naintal", "Nainital"},
		{"kotdwara", "Kotdwar"},
		{"rima", "Reema"},
		{"bag", "Bageshwar"},
		{"kath", "Kathgodam"},
	}

	for _, tc := range cases {
		hits := SearchCatalogFuzzy(docs, LocationSearchRequest{
			Query: tc.query,
			Limit: 5,
		})
		if len(hits) == 0 {
			t.Fatalf("SearchCatalogFuzzy(%q) returned 0 hits, expected %q", tc.query, tc.wantName)
		}
		if hits[0].Name != tc.wantName {
			t.Errorf("SearchCatalogFuzzy(%q) top hit = %q, want %q (all=%v)", tc.query, hits[0].Name, tc.wantName, hits)
		}
		if len(hits[0].Highlights) == 0 || !strings.Contains(hits[0].Highlights[0], "<em>") {
			t.Errorf("SearchCatalogFuzzy(%q) expected <em> highlight on top hit, got %v", tc.query, hits[0].Highlights)
		}
	}

	// Highlight XSS safety
	sanitized := SanitizeHighlightSnippet("<em>Bageshwar</em> <script>alert(1)</script>")
	if strings.Contains(sanitized, "<script>") || !strings.Contains(sanitized, "<em>Bageshwar</em>") || !strings.Contains(sanitized, "&lt;script&gt;") {
		t.Fatalf("SanitizeHighlightSnippet unsafe output: %q", sanitized)
	}
}

func TestFuzzyRankingGeoAndFieldAffinity(t *testing.T) {
	docs := []*LocationDocument{
		{
			ID:           "loc_kota_uk",
			Name:         "Kotabagh",
			DisplayName:  "Kotabagh, Nainital, Uttarakhand",
			PlaceType:    "village",
			Location:     &GeoPoint{Lat: 29.40, Lon: 79.31},
			PickupCount:  50,
			DropoffCount: 5,
			Popularity:   40,
		},
		{
			ID:           "loc_kota_rj",
			Name:         "Kota",
			DisplayName:  "Kota, Rajasthan, India",
			PlaceType:    "city",
			Location:     &GeoPoint{Lat: 25.21, Lon: 75.86},
			PickupCount:  2,
			DropoffCount: 80,
			Popularity:   40,
		},
	}

	// Near Uttarakhand + field=pickup should boost Kotabagh with distanceKm populated
	hits := SearchCatalogFuzzy(docs, LocationSearchRequest{
		Query:  "kot",
		Field:  "pickup",
		Role:   "driver",
		Lat:    29.39,
		Lng:    79.45,
		HasGeo: true,
		Limit:  5,
	})
	if len(hits) != 2 {
		t.Fatalf("expected 2 hits, got %d", len(hits))
	}
	if hits[0].Name != "Kotabagh" {
		t.Errorf("expected geo+pickup bias to rank Kotabagh first, got %q", hits[0].Name)
	}
	if hits[0].DistanceKm <= 0 || hits[0].DistanceKm > 25 {
		t.Errorf("expected Kotabagh distanceKm within ~15km, got %v", hits[0].DistanceKm)
	}
}

func TestESClient_MockServer_IndexSearchBulkAndCircuitBreaker(t *testing.T) {
	var headCalls, putIndexCalls, bulkCalls, searchCalls int32
	var capturedAuthHeader string
	var capturedSearchBody map[string]interface{}
	var capturedBulkBody string
	var failMode atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuthHeader = r.Header.Get("Authorization")
		if r.Method == http.MethodPost && r.URL.Path == "/raahi_locations/_search" {
			atomic.AddInt32(&searchCalls, 1)
		}
		if failMode.Load() {
			http.Error(w, "es unavailable", http.StatusServiceUnavailable)
			return
		}

		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/raahi_locations":
			atomic.AddInt32(&headCalls, 1)
			if atomic.LoadInt32(&putIndexCalls) == 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPut && r.URL.Path == "/raahi_locations_v1":
			atomic.AddInt32(&putIndexCalls, 1)
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), "loc_autocomplete") || !strings.Contains(string(raw), "edge_ngram") {
				t.Errorf("index mapping missing loc_autocomplete edge_ngram analyzer: %s", string(raw))
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"acknowledged":true}`))

		case r.Method == http.MethodPost && r.URL.Path == "/_bulk":
			atomic.AddInt32(&bulkCalls, 1)
			raw, _ := io.ReadAll(r.Body)
			capturedBulkBody = string(raw)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"errors":false,"items":[]}`))

		case r.Method == http.MethodPost && r.URL.Path == "/raahi_locations/_search":
			_ = json.NewDecoder(r.Body).Decode(&capturedSearchBody)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"hits": {
					"hits": [
						{
							"_id": "loc_bageshwar",
							"_score": 45.25,
							"_source": {
								"id": "loc_bageshwar",
								"place_id": "loc_bageshwar",
								"name": "Bageshwar",
								"display_name": "Bageshwar, Uttarakhand, India",
								"subtitle": "Uttarakhand, India",
								"place_type": "town",
								"location": {"lat": 29.837, "lon": 79.7713}
							},
							"highlight": {
								"name": ["<em>Bageshwar</em>"]
							}
						}
					]
				}
			}`))

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewESClient(ESConfig{
		URL:       srv.URL,
		APIKey:    "test-api-key",
		Index:     "raahi_locations",
		Timeout:   2 * time.Second,
		IndexBulk: 2 * time.Second,
	})

	if err := client.EnsureIndex(context.Background()); err != nil {
		t.Fatalf("EnsureIndex failed: %v", err)
	}
	if atomic.LoadInt32(&putIndexCalls) != 1 {
		t.Fatalf("expected 1 PUT /raahi_locations_v1, got %d", putIndexCalls)
	}
	if capturedAuthHeader != "ApiKey test-api-key" {
		t.Errorf("Authorization header = %q, want ApiKey test-api-key", capturedAuthHeader)
	}

	// Second EnsureIndex sees 200 HEAD and skips PUT
	if err := client.EnsureIndex(context.Background()); err != nil {
		t.Fatalf("second EnsureIndex failed: %v", err)
	}
	if atomic.LoadInt32(&putIndexCalls) != 1 {
		t.Fatalf("expected second EnsureIndex to skip PUT, got %d", putIndexCalls)
	}

	n, err := client.BulkUpsertLocations(context.Background(), CuratedRegionalLocations()[:5])
	if err != nil || n != 5 {
		t.Fatalf("BulkUpsertLocations = (%d, %v), want (5, nil)", n, err)
	}
	if !strings.Contains(capturedBulkBody, `"doc_as_upsert":true`) {
		t.Errorf("expected NDJSON bulk body to use doc_as_upsert, got: %s", capturedBulkBody)
	}

	svc := NewLocationSearchService(client, func(context.Context, string) ([]map[string]interface{}, error) {
		t.Fatal("Nominatim should not be called when ES returns hits")
		return nil, nil
	})

	resp, err := svc.Search(context.Background(), LocationSearchRequest{
		Query:  "bageswar",
		Field:  "pickup",
		Role:   "driver",
		Lat:    29.80,
		Lng:    79.70,
		HasGeo: true,
		Limit:  5,
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if resp.Source != "elasticsearch" || len(resp.Results) != 1 || resp.Results[0].Name != "Bageshwar" {
		t.Fatalf("unexpected ES search response: %#v", resp)
	}
	if resp.Results[0].DistanceKm <= 0 || resp.Results[0].Highlights[0] != "<em>Bageshwar</em>" {
		t.Errorf("unexpected distance/highlight in ES response: %#v", resp.Results[0])
	}
	rawDSL, _ := json.Marshal(capturedSearchBody)
	if !strings.Contains(string(rawDSL), `"fuzziness":"AUTO"`) ||
		!strings.Contains(string(rawDSL), `"gauss"`) ||
		!strings.Contains(string(rawDSL), `"exists":{"field":"location"}`) {
		t.Errorf("ES search query missing fuzziness, gauss geo boost, or location exists filter: %s", string(rawDSL))
	}

	// Circuit breaker trips after 3 consecutive transient 503 failures
	now := time.Now()
	client.cb.now = func() time.Time { return now }
	failMode.Store(true)

	callsBefore := atomic.LoadInt32(&searchCalls)
	for i := 0; i < 3; i++ {
		_, sErr := client.Search(context.Background(), map[string]interface{}{"query": map[string]interface{}{"match_all": map[string]interface{}{}}})
		if sErr == nil {
			t.Fatalf("expected failure #%d", i+1)
		}
	}
	if !client.cb.IsOpen() {
		t.Fatalf("expected circuit breaker to be open after 3 consecutive failures")
	}

	// 4th call must short-circuit without making HTTP call
	_, cbErr := client.Search(context.Background(), map[string]interface{}{})
	if !errors.Is(cbErr, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen, got %v", cbErr)
	}
	if got := atomic.LoadInt32(&searchCalls); got != callsBefore+3 {
		t.Fatalf("expected circuit breaker to block 4th HTTP request, searchCalls=%d", got)
	}

	// Advance clock past cooldown & restore server -> half-open probe succeeds and closes breaker
	failMode.Store(false)
	now = now.Add(defaultCBCooldown + time.Second)
	hits, recErr := client.Search(context.Background(), map[string]interface{}{})
	if recErr != nil || len(hits) != 1 {
		t.Fatalf("expected half-open probe recovery, got (%d hits, %v)", len(hits), recErr)
	}
	if client.cb.IsOpen() {
		t.Fatalf("expected circuit breaker to close after successful half-open probe")
	}
}

func TestESClient_CallerCancelDoesNotTripCircuitBreaker(t *testing.T) {
	var blockSearch atomic.Bool
	blockSearch.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/raahi_locations/_search" {
			if blockSearch.Load() {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"hits":{"hits":[{"_id":"loc_almora","_score":10,"_source":{"id":"loc_almora","name":"Almora"}}]}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client := NewESClient(ESConfig{
		URL:       srv.URL,
		Index:     "raahi_locations",
		Timeout:   2 * time.Second,
		IndexBulk: 2 * time.Second,
	})
	now := time.Now()
	client.cb.now = func() time.Time { return now }

	// 5 rapid caller-canceled requests must NOT increment failure counter or trip breaker
	for i := 0; i < 5; i++ {
		reqCtx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancel()
		}()
		_, err := client.Search(reqCtx, map[string]interface{}{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled call #%d err = %v, want context.Canceled", i+1, err)
		}
	}
	if client.cb.IsOpen() || client.cb.Failures() != 0 {
		t.Fatalf("caller cancellations should not trip breaker or increment failures (open=%v, failures=%d)", client.cb.IsOpen(), client.cb.Failures())
	}

	// Even during half-open recovery, canceling the probe must release halfOpenBusy cleanly
	client.cb.RecordFailure(false)
	client.cb.RecordFailure(false)
	client.cb.RecordFailure(false)
	if !client.cb.IsOpen() {
		t.Fatalf("expected breaker open after 3 non-canceled failures")
	}
	now = now.Add(defaultCBCooldown + time.Second)

	probeCtx, cancelProbe := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancelProbe()
	}()
	_, err := client.Search(probeCtx, map[string]interface{}{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled half-open probe err = %v, want context.Canceled", err)
	}

	// Unblock mock ES and confirm follow-up probe is allowed immediately and closes the breaker
	blockSearch.Store(false)
	hits, err := client.Search(context.Background(), map[string]interface{}{})
	if err != nil || len(hits) != 1 {
		t.Fatalf("expected follow-up probe after canceled probe to succeed, got (%d hits, %v)", len(hits), err)
	}
	if client.cb.IsOpen() {
		t.Fatalf("expected breaker to close after successful follow-up probe")
	}
}

func TestLocationSearchService_FallbackHybridAndWriteThrough(t *testing.T) {
	var bulkReqs int32
	var esReturnEmpty atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/_bulk":
			atomic.AddInt32(&bulkReqs, 1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"errors":false,"items":[]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/raahi_locations/_search":
			if esReturnEmpty.Load() {
				_, _ = w.Write([]byte(`{"hits":{"hits":[]}}`))
				return
			}
			http.Error(w, "down", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewESClient(ESConfig{URL: srv.URL, Index: "raahi_locations", Timeout: time.Second, IndexBulk: time.Second})
	var nominatimCalls int32
	svc := NewLocationSearchService(client, func(_ context.Context, q string) ([]map[string]interface{}, error) {
		atomic.AddInt32(&nominatimCalls, 1)
		if strings.Contains(strings.ToLower(q), "jaipur") {
			return []map[string]interface{}{
				{"place_id": 12345, "lat": "26.9124", "lon": "75.7873", "display_name": "Jaipur, Rajasthan, India", "type": "city"},
			}, nil
		}
		return nil, errors.New("nominatim unreachable")
	})

	// 1. ES down (500) -> falls back gracefully to local Damerau-Levenshtein for "bageswar" without failing
	resp, err := svc.Search(context.Background(), LocationSearchRequest{Query: "bageswar", Field: "pickup", Role: "passenger", Limit: 5})
	if err != nil {
		t.Fatalf("expected fallback to succeed for bageswar when ES 500s, got %v", err)
	}
	if resp.Source != "fallback" || len(resp.Results) == 0 || resp.Results[0].Name != "Bageshwar" {
		t.Fatalf("unexpected fallback result: %#v", resp)
	}

	// 2. ES returns 0 hits for unknown city -> hybrid Nominatim lookup + async write-through
	esReturnEmpty.Store(true)
	// Reset circuit breaker state for clean hybrid check
	client.cb.RecordSuccess()
	hybridResp, err := svc.Search(context.Background(), LocationSearchRequest{Query: "Jaipur", Limit: 5})
	if err != nil {
		t.Fatalf("expected hybrid search to succeed, got %v", err)
	}
	if hybridResp.Source != "hybrid" || len(hybridResp.Results) == 0 || hybridResp.Results[0].Name != "Jaipur" {
		t.Fatalf("unexpected hybrid response: %#v", hybridResp)
	}
	if atomic.LoadInt32(&nominatimCalls) == 0 {
		t.Errorf("expected Nominatim to be queried on unknown ES miss")
	}

	// 3. Write-through from ride & recent route updates local catalog and sends ES _bulk
	svc.IndexRideLocations(context.Background(), models.Ride{
		Pickup:  "Kapkot",
		Dropoff: "Haldwani",
		Route:   []string{"Kapkot", "Sama Village", "Haldwani"},
		DiscoveredStops: []models.StopInfo{
			{Name: "Sama Village", Lat: 29.96, Lon: 79.95},
		},
	}, 29.94, 79.90, true, 29.21, 79.51, true)
	svc.IndexRecentRoute(context.Background(), "Tejam", "Bageshwar", "seat")

	// Wait briefly for async Nominatim write-through if needed
	time.Sleep(50 * time.Millisecond)
	if atomic.LoadInt32(&bulkReqs) < 2 {
		t.Errorf("expected ride + recent write-through to invoke ES _bulk, got %d", bulkReqs)
	}

	// Verify newly indexed ride stop "Sama Village" is now searchable via local fuzzy fallback!
	disabledSvc := NewLocationSearchService(NewESClient(ESConfig{}), func(context.Context, string) ([]map[string]interface{}, error) {
		return nil, errors.New("should not call nominatim for indexed stop")
	})
	disabledSvc.IndexRideLocations(context.Background(), models.Ride{
		Pickup:  "Bageshwar",
		Dropoff: "Haldwani",
		Route:   []string{"Bageshwar", "Sama Village", "Haldwani"},
		DiscoveredStops: []models.StopInfo{
			{Name: "Sama Village", Lat: 29.96, Lon: 79.95},
		},
	}, 29.83, 79.77, true, 29.21, 79.51, true)

	stopResp, err := disabledSvc.Search(context.Background(), LocationSearchRequest{Query: "sama vilage", Limit: 5})
	if err != nil || len(stopResp.Results) == 0 || stopResp.Results[0].Name != "Sama Village" {
		t.Fatalf("expected newly indexed stop 'Sama Village' to fuzzy-match, got (%#v, %v)", stopResp, err)
	}

	// 4. All providers failing for unknown gibberish returns error (so controller emits 503)
	failSvc := NewLocationSearchService(NewESClient(ESConfig{}), func(context.Context, string) ([]map[string]interface{}, error) {
		return nil, errors.New("upstream down")
	})
	if _, failErr := failSvc.Search(context.Background(), LocationSearchRequest{Query: "qqqqzzzzxxxx", Limit: 5}); failErr == nil {
		t.Fatalf("expected error when no local fuzzy hits and nominatim fails")
	}
}
