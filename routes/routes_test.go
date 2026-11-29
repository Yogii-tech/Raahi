package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"raahi-backend/config"

	"github.com/gin-gonic/gin"
)

func TestHealthAndReadyEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterRoutes(r)

	t.Run("GET /health returns 200 without DB", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("GET /health status = %d, want 200 (%s)", w.Code, w.Body.String())
		}
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal /health: %v", err)
		}
		if body["status"] != "ok" {
			t.Fatalf("body = %#v, want status=ok", body)
		}
	})

	t.Run("GET /ready returns 503 when config.Database is nil", func(t *testing.T) {
		origDB := config.Database
		config.Database = nil
		t.Cleanup(func() { config.Database = origDB })

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/ready", nil)
		r.ServeHTTP(w, req)

		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET /ready status = %d, want 503 (%s)", w.Code, w.Body.String())
		}
	})

	t.Run("location search and admin reindex routes are registered behind AuthMiddleware", func(t *testing.T) {
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/api/location/search?q=bageshwar"},
			{http.MethodGet, "/api/location/landmarks?lat=29.8&lon=79.7"},
			{http.MethodPost, "/api/admin/location/reindex"},
		} {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, nil)
			r.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s status = %d, want 401 (unauthenticated)", tc.method, tc.path, w.Code)
			}
		}
	})
}
