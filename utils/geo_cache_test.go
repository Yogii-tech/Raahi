package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memoryGeoL2 struct {
	mu    sync.Mutex
	items map[string]struct {
		payload []byte
		exp     time.Time
	}
	gets int32
	sets int32
}

func newMemoryGeoL2() *memoryGeoL2 {
	return &memoryGeoL2{
		items: make(map[string]struct {
			payload []byte
			exp     time.Time
		}),
	}
}

func (m *memoryGeoL2) Get(_ context.Context, key string, now time.Time) ([]byte, bool) {
	atomic.AddInt32(&m.gets, 1)
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[key]
	if !ok || now.After(it.exp) {
		return nil, false
	}
	return it.payload, true
}

func (m *memoryGeoL2) Set(_ context.Context, key string, payload []byte, expiresAt time.Time, _ time.Time) {
	atomic.AddInt32(&m.sets, 1)
	m.mu.Lock()
	m.items[key] = struct {
		payload []byte
		exp     time.Time
	}{payload: append([]byte(nil), payload...), exp: expiresAt}
	m.mu.Unlock()
}

func TestLRUTTLCache_EvictionAndTTL(t *testing.T) {
	cache := newLRUTTLCache(3)
	now := time.Now()

	cache.Set("a", 1, time.Minute, now)
	cache.Set("b", 2, time.Minute, now)
	cache.Set("c", 3, time.Minute, now)

	// Touch "a" so "b" becomes LRU
	if v, ok := cache.Get("a", now); !ok || v.(int) != 1 {
		t.Fatalf("expected 'a'=1, got (%v, %v)", v, ok)
	}

	// Inserting "d" must evict only "b", keeping "a" and "c"
	cache.Set("d", 4, time.Minute, now)
	if cache.Len() != 3 {
		t.Fatalf("len = %d, want 3", cache.Len())
	}
	if _, ok := cache.Get("b", now); ok {
		t.Fatalf("expected LRU entry 'b' to be evicted")
	}
	if _, ok := cache.Get("a", now); !ok {
		t.Fatalf("expected 'a' to be retained")
	}

	// TTL expiration
	if _, ok := cache.Get("a", now.Add(2*time.Minute)); ok {
		t.Fatalf("expected 'a' to expire after TTL")
	}
}

func TestGeoCaching_SingleflightAndL2ReadThrough(t *testing.T) {
	origNom := nominatimBaseURL
	origOSRM := osrmBaseURL
	origOverpass := overpassAPIURL
	origL2 := activeGeoL2
	t.Cleanup(func() {
		nominatimBaseURL = origNom
		osrmBaseURL = origOSRM
		overpassAPIURL = origOverpass
		activeGeoL2 = origL2
		geoL1Cache.Clear()
		overpassL1Cache.Clear()
	})

	geoL1Cache.Clear()
	overpassL1Cache.Clear()
	memL2 := newMemoryGeoL2()
	activeGeoL2 = memL2

	var geocodeCalls, reverseCalls, osrmCalls, searchCalls, overpassCalls int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			time.Sleep(15 * time.Millisecond)
			q := r.URL.Query().Get("q")
			if q == "Haldwani" {
				atomic.AddInt32(&searchCalls, 1)
				_ = json.NewEncoder(w).Encode([]map[string]interface{}{
					{"lat": "29.2183", "lon": "79.5130", "display_name": "Haldwani, Uttarakhand, India"},
				})
				return
			}
			atomic.AddInt32(&geocodeCalls, 1)
			_ = json.NewEncoder(w).Encode([]map[string]interface{}{
				{"lat": "29.8370", "lon": "79.7713", "display_name": "Bageshwar", "type": "town", "class": "place"},
			})
		case "/reverse":
			atomic.AddInt32(&reverseCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"address": map[string]string{"town": "Almora"},
			})
		case "/route/v1/driving/79.771300,29.837000;79.513000,29.218300":
			atomic.AddInt32(&osrmCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"routes": []map[string]interface{}{
					{"geometry": "_p~iF~ps|U_ulLnnqC_mqNvxq`@", "distance": 95000.0},
				},
			})
		case "/api/interpreter":
			atomic.AddInt32(&overpassCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"elements": []map[string]interface{}{
					{"type": "node", "id": 1, "lat": 40.7, "lon": -120.95, "tags": map[string]string{"name": "MidStop", "place": "town"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	nominatimBaseURL = srv.URL
	osrmBaseURL = srv.URL
	overpassAPIURL = srv.URL + "/api/interpreter"

	// 1. 16 concurrent GeocodeContext calls coalesce to exactly 1 HTTP request
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lat, lon, err := GeocodeContext(context.Background(), "Bageshwar")
			if err != nil || lat == 0 || lon == 0 {
				t.Errorf("GeocodeContext failed: (%v, %v, %v)", lat, lon, err)
			}
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt32(&geocodeCalls); got != 1 {
		t.Fatalf("expected 1 singleflight geocode HTTP call for 16 concurrent callers, got %d", got)
	}

	// 2. Clearing L1 should still hit L2 without calling Nominatim HTTP again
	geoL1Cache.Clear()
	lat, lon, err := GeocodeContext(context.Background(), "Bageshwar")
	if err != nil || lat != 29.837 || lon != 79.7713 {
		t.Fatalf("L2 read-through geocode returned (%v, %v, %v)", lat, lon, err)
	}
	if got := atomic.LoadInt32(&geocodeCalls); got != 1 {
		t.Fatalf("expected L2 hit to avoid HTTP call, got %d", got)
	}

	// 3. ReverseGeocode quantization: coords within 4 decimals hit same cache key
	name1, err := ReverseGeocodeContext(context.Background(), 29.59712, 79.65912)
	if err != nil || name1 != "Almora" {
		t.Fatalf("ReverseGeocode 1 = (%q, %v)", name1, err)
	}
	name2, err := ReverseGeocodeContext(context.Background(), 29.59714, 79.65914)
	if err != nil || name2 != "Almora" {
		t.Fatalf("ReverseGeocode 2 = (%q, %v)", name2, err)
	}
	if got := atomic.LoadInt32(&reverseCalls); got != 1 {
		t.Fatalf("expected quantized ReverseGeocode to share cache key (1 HTTP call), got %d", got)
	}

	// 4. SearchLocationsContext caches repeated search queries
	for i := 0; i < 5; i++ {
		res, sErr := SearchLocationsContext(context.Background(), "Haldwani")
		if sErr != nil || len(res) != 1 {
			t.Fatalf("SearchLocationsContext #%d failed: (%v, %v)", i, res, sErr)
		}
	}
	if got := atomic.LoadInt32(&searchCalls); got != 1 {
		t.Fatalf("expected 1 search HTTP call across 5 calls, got %d", got)
	}

	// 5. OSRM + Overpass caching
	coords, dist, err := GetRouteFromOSRMContext(context.Background(), 29.8370, 79.7713, 29.2183, 79.5130)
	if err != nil || len(coords) != 3 || dist != 95000 {
		t.Fatalf("GetRouteFromOSRMContext = (%d coords, %v dist, %v)", len(coords), dist, err)
	}
	_, _, err = GetRouteFromOSRMContext(context.Background(), 29.83701, 79.77131, 29.21831, 79.51301)
	if err != nil {
		t.Fatalf("second OSRM call failed: %v", err)
	}
	if got := atomic.LoadInt32(&osrmCalls); got != 1 {
		t.Fatalf("expected 1 OSRM call with quantized key, got %d", got)
	}

	lm1, err := GetNearbyLandmarksContext(context.Background(), 29.837, 79.771)
	if err != nil || len(lm1) != 1 {
		t.Fatalf("GetNearbyLandmarksContext failed: (%v, %v)", lm1, err)
	}
	_, err = GetNearbyLandmarksContext(context.Background(), 29.837, 79.771)
	if err != nil {
		t.Fatalf("cached GetNearbyLandmarksContext failed: %v", err)
	}
	if got := atomic.LoadInt32(&overpassCalls); got != 1 {
		t.Fatalf("expected 1 Overpass call across 2 requests, got %d", got)
	}
	if fmt.Sprintf("%.3f", lm1[0].Lat) != "40.700" {
		t.Errorf("unexpected landmark lat: %v", lm1[0].Lat)
	}
}
