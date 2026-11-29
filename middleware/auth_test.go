package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"raahi-backend/utils"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

func TestAuthMiddleware_DBErrorMappingAndRolePropagation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("JWT_SECRET", "test-middleware-secret-1234567890")

	origFetch := fetchAuthUser
	t.Cleanup(func() { fetchAuthUser = origFetch })

	userID := primitive.NewObjectID()
	token, err := utils.GenerateJWT(userID, 3)
	if err != nil {
		t.Fatalf("GenerateJWT failed: %v", err)
	}

	t.Run("returns 401 when user document is missing", func(t *testing.T) {
		fetchAuthUser = func(ctx context.Context, id primitive.ObjectID) (authUserState, error) {
			return authUserState{}, mongo.ErrNoDocuments
		}

		r := gin.New()
		r.Use(AuthMiddleware())
		r.GET("/me", func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected status 401, got %d (%s)", w.Code, w.Body.String())
		}
	})

	t.Run("returns 503 on database timeout or unavailability", func(t *testing.T) {
		fetchAuthUser = func(ctx context.Context, id primitive.ObjectID) (authUserState, error) {
			return authUserState{}, context.DeadlineExceeded
		}

		r := gin.New()
		r.Use(AuthMiddleware())
		r.GET("/me", func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected status 503, got %d (%s)", w.Code, w.Body.String())
		}
	})

	t.Run("returns 401 on token version mismatch", func(t *testing.T) {
		fetchAuthUser = func(ctx context.Context, id primitive.ObjectID) (authUserState, error) {
			return authUserState{TokenVersion: 4, Role: "passenger"}, nil
		}

		r := gin.New()
		r.Use(AuthMiddleware())
		r.GET("/me", func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, "/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected status 401, got %d (%s)", w.Code, w.Body.String())
		}
	})

	t.Run("passes userRole to AdminOnlyMiddleware without second DB query", func(t *testing.T) {
		calls := 0
		fetchAuthUser = func(ctx context.Context, id primitive.ObjectID) (authUserState, error) {
			calls++
			return authUserState{TokenVersion: 3, Role: "admin"}, nil
		}

		r := gin.New()
		r.Use(AuthMiddleware(), AdminOnlyMiddleware())
		r.GET("/admin", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"role": c.GetString("userRole")})
		})

		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("expected status 200, got %d (%s)", w.Code, w.Body.String())
		}
		if calls != 1 {
			t.Fatalf("expected exactly 1 DB fetch across Auth+Admin middlewares, got %d", calls)
		}
	})
}

func TestAdminOnlyMiddleware_FallbackErrorMapping(t *testing.T) {
	gin.SetMode(gin.TestMode)

	origFetch := fetchAuthUser
	t.Cleanup(func() { fetchAuthUser = origFetch })

	userID := primitive.NewObjectID()

	t.Run("forbids non-admin role from context without DB lookup", func(t *testing.T) {
		fetchAuthUser = func(ctx context.Context, id primitive.ObjectID) (authUserState, error) {
			t.Fatal("fetchAuthUser should not be called when userRole is already on context")
			return authUserState{}, nil
		}

		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userId", userID)
			c.Set("userRole", "driver")
			c.Next()
		}, AdminOnlyMiddleware())
		r.GET("/admin", func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Fatalf("expected status 403, got %d", w.Code)
		}
	})

	t.Run("maps fallback DB outage to 503", func(t *testing.T) {
		fetchAuthUser = func(ctx context.Context, id primitive.ObjectID) (authUserState, error) {
			return authUserState{}, errors.Join(context.DeadlineExceeded)
		}

		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userId", userID)
			c.Next()
		}, AdminOnlyMiddleware())
		r.GET("/admin", func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected status 503, got %d", w.Code)
		}
	})

	t.Run("maps missing user on fallback to 401", func(t *testing.T) {
		fetchAuthUser = func(ctx context.Context, id primitive.ObjectID) (authUserState, error) {
			return authUserState{}, mongo.ErrNoDocuments
		}

		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userId", userID)
			c.Next()
		}, AdminOnlyMiddleware())
		r.GET("/admin", func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusUnauthorized {
			t.Fatalf("expected status 401, got %d", w.Code)
		}
	})
}

func TestAuthMiddleware_ProjectionCacheAndInvalidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("JWT_SECRET", "test-middleware-secret-1234567890")
	ClearAuthCache()
	t.Cleanup(ClearAuthCache)

	// 1. Verify Mongo projection only requests token_version and role
	opts := buildAuthUserFindOneOptions()
	proj, ok := opts.Projection.(bson.M)
	if !ok {
		t.Fatalf("expected bson.M projection, got %T", opts.Projection)
	}
	if proj["token_version"] != 1 || proj["role"] != 1 || len(proj) != 2 {
		t.Fatalf("unexpected auth projection: %#v", proj)
	}

	origFetch := fetchAuthUser
	t.Cleanup(func() { fetchAuthUser = origFetch })

	userID := primitive.NewObjectID()
	tokenV1, err := utils.GenerateJWT(userID, 1)
	if err != nil {
		t.Fatalf("GenerateJWT v1: %v", err)
	}
	tokenV2, err := utils.GenerateJWT(userID, 2)
	if err != nil {
		t.Fatalf("GenerateJWT v2: %v", err)
	}

	dbCalls := 0
	currentVersion := 1
	currentRole := "driver"
	fetchAuthUser = func(ctx context.Context, id primitive.ObjectID) (authUserState, error) {
		dbCalls++
		return authUserState{TokenVersion: currentVersion, Role: currentRole}, nil
	}

	r := gin.New()
	r.Use(AuthMiddleware())
	r.GET("/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"role": c.GetString("userRole")})
	})

	// First request populates cache (1 DB call); next 4 requests hit L1 cache (still 1 DB call)
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodGet, "/ping", nil)
		req.Header.Set("Authorization", "Bearer "+tokenV1)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("req %d status = %d, want 200", i+1, w.Code)
		}
	}
	if dbCalls != 1 {
		t.Fatalf("expected 1 DB call across 5 cached requests, got %d", dbCalls)
	}

	// Simulate Logout incrementing token_version + invalidating local cache
	currentVersion = 2
	InvalidateAuthUserCache(userID)

	reqRevoked := httptest.NewRequest(http.MethodGet, "/ping", nil)
	reqRevoked.Header.Set("Authorization", "Bearer "+tokenV1)
	wRevoked := httptest.NewRecorder()
	r.ServeHTTP(wRevoked, reqRevoked)
	if wRevoked.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after InvalidateAuthUserCache + version bump, got %d", wRevoked.Code)
	}
	if dbCalls != 2 {
		t.Fatalf("expected DB call after invalidation, got %d", dbCalls)
	}

	// Valid new token v2 succeeds and caches v2
	currentRole = "admin"
	reqV2 := httptest.NewRequest(http.MethodGet, "/ping", nil)
	reqV2.Header.Set("Authorization", "Bearer "+tokenV2)
	wV2 := httptest.NewRecorder()
	r.ServeHTTP(wV2, reqV2)
	if wV2.Code != http.StatusOK {
		t.Fatalf("expected 200 for v2 token, got %d", wV2.Code)
	}
	if dbCalls != 3 {
		t.Fatalf("expected 3rd DB call for v2 token, got %d", dbCalls)
	}

	// Bounded shard capacity check
	cache := newShardedAuthCache()
	now := time.Now()
	for i := 0; i < 2000; i++ {
		id := primitive.NewObjectID()
		cache.set(id, authUserState{TokenVersion: 1, Role: "passenger"}, authCacheTTL, now.Add(time.Duration(i)*time.Millisecond))
	}
	for i := range cache.shards {
		cache.shards[i].mu.RLock()
		n := len(cache.shards[i].entries)
		cache.shards[i].mu.RUnlock()
		if n > maxAuthCachePerShard {
			t.Fatalf("shard %d exceeded maxAuthCachePerShard=%d: got %d", i, maxAuthCachePerShard, n)
		}
	}
}
