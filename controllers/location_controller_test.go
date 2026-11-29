package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"raahi-backend/config"
	"raahi-backend/middleware"
	"raahi-backend/services"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestSearchLocationsController_ValidationAndContract(t *testing.T) {
	gin.SetMode(gin.TestMode)

	esSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/raahi_locations/_search" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"hits": {
					"hits": [
						{
							"_id": "loc_bageshwar",
							"_score": 51.4,
							"_source": {
								"id": "loc_bageshwar",
								"place_id": "loc_bageshwar",
								"name": "Bageshwar",
								"display_name": "Bageshwar, Uttarakhand, India",
								"subtitle": "Uttarakhand, India",
								"place_type": "town",
								"location": {"lat": 29.837, "lon": 79.7713}
							},
							"highlight": {"name": ["<em>Bageshwar</em>"]}
						}
					]
				}
			}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer esSrv.Close()

	esClient := services.NewESClient(services.ESConfig{
		URL:       esSrv.URL,
		Index:     "raahi_locations",
		Timeout:   2 * time.Second,
		IndexBulk: 2 * time.Second,
	})
	testSvc := services.NewLocationSearchService(esClient, func(context.Context, string) ([]map[string]interface{}, error) {
		return nil, errors.New("nominatim should not be called")
	})
	restore := services.SetLocationSearchServiceForTest(testSvc)
	defer restore()

	r := gin.New()
	r.GET("/api/location/search", SearchLocations)

	// 1. Validation failures -> 400
	badURLs := []string{
		"/api/location/search",
		"/api/location/search?q=",
		"/api/location/search?q=" + strings.Repeat("a", 201),
		"/api/location/search?q=almora&lat=29.5",
		"/api/location/search?q=almora&lng=79.6",
		"/api/location/search?q=almora&lat=95&lng=79.6",
		"/api/location/search?q=almora&lat=NaN&lng=79.6",
		"/api/location/search?q=almora&lat=29.5&lng=abc",
	}
	for _, u := range badURLs {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, u, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("GET %s status = %d, want 400 (%s)", u, w.Code, w.Body.String())
		}
	}

	// 2. Valid envelope response with role/field/geo params
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/location/search?q=bageswar&field=pickup&role=rider&lat=29.80&lng=79.75&limit=5", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET envelope status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	var env services.LocationSearchResponse
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if env.Query != "bageswar" || env.Field != "pickup" || env.Role != "passenger" || env.Source != "elasticsearch" {
		t.Fatalf("unexpected envelope metadata: %#v", env)
	}
	if len(env.Results) != 1 || env.Results[0].Name != "Bageshwar" || env.Results[0].Lat != 29.837 || env.Results[0].Lng != 79.7713 || env.Results[0].Lon != 79.7713 {
		t.Fatalf("unexpected result item: %#v", env.Results)
	}
	if env.Results[0].DistanceKm <= 0 || env.Results[0].Highlights[0] != "<em>Bageshwar</em>" {
		t.Errorf("unexpected distanceKm/highlights: %#v", env.Results[0])
	}

	// 3. Legacy format compatibility returns flat array
	wLeg := httptest.NewRecorder()
	r.ServeHTTP(wLeg, httptest.NewRequest(http.MethodGet, "/api/location/search?q=bageswar&format=legacy", nil))
	if wLeg.Code != http.StatusOK {
		t.Fatalf("GET legacy status = %d, want 200 (%s)", wLeg.Code, wLeg.Body.String())
	}
	var legArr []services.LocationSearchResult
	if err := json.Unmarshal(wLeg.Body.Bytes(), &legArr); err != nil {
		t.Fatalf("unmarshal legacy array: %v", err)
	}
	if len(legArr) != 1 || legArr[0].Name != "Bageshwar" {
		t.Fatalf("unexpected legacy array: %#v", legArr)
	}

	// 4. Fallback mode when ES is disabled/down + driver role + lon alias
	fallbackSvc := services.NewLocationSearchService(services.NewESClient(services.ESConfig{}), func(context.Context, string) ([]map[string]interface{}, error) {
		return nil, errors.New("nominatim down")
	})
	restoreFallback := services.SetLocationSearchServiceForTest(fallbackSvc)
	defer restoreFallback()

	wFb := httptest.NewRecorder()
	r.ServeHTTP(wFb, httptest.NewRequest(http.MethodGet, "/api/location/search?q=almroa&field=drop&role=driver&lat=29.60&lon=79.66", nil))
	if wFb.Code != http.StatusOK {
		t.Fatalf("GET fallback status = %d, want 200 (%s)", wFb.Code, wFb.Body.String())
	}
	var fbEnv services.LocationSearchResponse
	if err := json.Unmarshal(wFb.Body.Bytes(), &fbEnv); err != nil {
		t.Fatalf("unmarshal fallback envelope: %v", err)
	}
	if fbEnv.Source != "fallback" || fbEnv.Field != "dropoff" || fbEnv.Role != "driver" {
		t.Fatalf("unexpected fallback metadata: %#v", fbEnv)
	}
	if len(fbEnv.Results) == 0 || fbEnv.Results[0].Name != "Almora" {
		t.Fatalf("expected fallback fuzzy match Almora, got %#v", fbEnv.Results)
	}

	// 5. All providers fail with no local match -> 503
	w503 := httptest.NewRecorder()
	r.ServeHTTP(w503, httptest.NewRequest(http.MethodGet, "/api/location/search?q=zzzzxxxxqqqq", nil))
	if w503.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET unresolvable query when Nominatim fails status = %d, want 503", w503.Code)
	}
}

func TestLocationSearchRateLimitAndAdminReindex(t *testing.T) {
	gin.SetMode(gin.TestMode)

	uid := primitive.NewObjectID()
	r := gin.New()
	injectUser := func(c *gin.Context) {
		c.Set("userId", uid)
		c.Next()
	}
	r.GET("/api/location/search", injectUser, middleware.GlobalRateLimiter(120, time.Minute, "location_search"), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	for i := 0; i < 40; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/location/search?q=almora", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("typeahead request #%d hit rate limit prematurely: status=%d", i+1, w.Code)
		}
	}

	// AdminReindexLocations succeeds gracefully when config.Database is nil in unit tests
	origDB := config.Database
	config.Database = nil
	t.Cleanup(func() { config.Database = origDB })

	wReidx := httptest.NewRecorder()
	cReidx, _ := gin.CreateTestContext(wReidx)
	cReidx.Request = httptest.NewRequest(http.MethodPost, "/api/admin/location/reindex", nil)
	AdminReindexLocations(cReidx)
	if wReidx.Code != http.StatusOK {
		t.Fatalf("AdminReindexLocations status = %d, want 200 (%s)", wReidx.Code, wReidx.Body.String())
	}
}
