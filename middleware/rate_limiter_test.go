package middleware

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestCleanupGlobalLimiterStore_RespectsConfiguredWindow(t *testing.T) {
	now := time.Now()
	longKey := "test:long-window"
	shortKey := "test:short-window"

	globalLimiterStore.SetBucketForTest(longKey, []time.Time{now.Add(-20 * time.Minute)}, 30*time.Minute)
	globalLimiterStore.SetBucketForTest(shortKey, []time.Time{now.Add(-2 * time.Minute)}, 1*time.Minute)
	defer func() {
		globalLimiterStore.DeleteBucketForTest(longKey)
		globalLimiterStore.DeleteBucketForTest(shortKey)
	}()

	cleanupGlobalLimiterStore(now)

	if _, hasLong := globalLimiterStore.GetBucketCountForTest(longKey); !hasLong {
		t.Errorf("expected 30-minute window bucket at 20m age to be retained")
	}
	if _, hasShort := globalLimiterStore.GetBucketCountForTest(shortKey); hasShort {
		t.Errorf("expected 1-minute window bucket at 2m age to be evicted")
	}
}

func TestShardedRateStore_BoundedCapacityAndConcurrency(t *testing.T) {
	store := NewShardedRateStore(16) // 16 per shard max -> max 1024 entries globally
	now := time.Now()

	for i := 0; i < 3000; i++ {
		key := fmt.Sprintf("flood-ip-%d", i)
		store.Allow(key, 5, time.Minute, now.Add(time.Duration(i)*time.Millisecond))
	}

	if total := store.TotalBuckets(); total > 64*16 {
		t.Fatalf("TotalBuckets() = %d exceeded hard cap %d", total, 64*16)
	}
	for i := range store.shards {
		store.shards[i].mu.Lock()
		shardLen := len(store.shards[i].buckets)
		store.shards[i].mu.Unlock()
		if shardLen > 16 {
			t.Fatalf("shard %d exceeded maxPerShard=16: got %d", i, shardLen)
		}
	}

	// Concurrent safety across shards
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			k := fmt.Sprintf("concurrent-user-%d", id)
			for j := 0; j < 20; j++ {
				store.Allow(k, 100, time.Minute, time.Now())
			}
		}(g)
	}
	wg.Wait()
}

func TestNormalizeRateLimitPhone(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"+919876543210", "9876543210"},
		{"+91 98765-43210", "9876543210"},
		{"00919876543210", "9876543210"},
		{"+0091 98765-43210", "9876543210"},
		{"009109876543210", "9876543210"},
		{"919876543210", "9876543210"},
		{"09876543210", "9876543210"},
		{"9876543210", "9876543210"},
		{"9112345678", "9112345678"},
		{"  ", ""},
	}
	for _, tc := range cases {
		if got := normalizeRateLimitPhone(tc.raw); got != tc.want {
			t.Errorf("normalizeRateLimitPhone(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestOTPRateLimiter_NormalizedPhoneBuckets(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.POST("/otp", OTPRateLimiter(), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	// Use unique IP per formatting variant so IP bucket doesn't trip before phone bucket (3 per 10m)
	variants := []struct {
		ip    string
		phone string
		want  int
	}{
		{"10.10.1.1", "+919988776655", http.StatusOK},
		{"10.10.1.2", "91 99887-76655", http.StatusOK},
		{"10.10.1.3", "09988776655", http.StatusOK},
		{"10.10.1.4", "9988776655", http.StatusTooManyRequests},     // 4th attempt on same normalized phone
		{"10.10.1.5", "00919988776655", http.StatusTooManyRequests}, // 0091 variant shares same phone bucket
	}

	defer func() {
		otpLimiterStore.DeleteBucketForTest("otp_phone:9988776655")
		for _, v := range variants {
			otpLimiterStore.DeleteBucketForTest("otp_ip:" + v.ip)
		}
	}()

	for i, v := range variants {
		body := fmt.Sprintf(`{"phone_number":%q}`, v.phone)
		req := httptest.NewRequest(http.MethodPost, "/otp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = v.ip + ":12345"
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != v.want {
			t.Fatalf("attempt %d (%s): got status %d, want %d (%s)", i+1, v.phone, w.Code, v.want, w.Body.String())
		}
	}
}

func TestGlobalRateLimiter_LabelIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	uid := primitive.NewObjectID()
	defer func() {
		globalLimiterStore.DeleteBucketForTest("user:" + uid.Hex() + ":rides")
		globalLimiterStore.DeleteBucketForTest("user:" + uid.Hex() + ":location")
	}()

	r := gin.New()
	injectUser := func(c *gin.Context) {
		c.Set("userId", uid)
		c.Next()
	}
	r.GET("/rides", injectUser, GlobalRateLimiter(3, time.Minute, "rides"), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	r.GET("/location", injectUser, GlobalRateLimiter(2, time.Minute, "location"), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	// Exhaust rides bucket (3 requests)
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/rides", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("rides call %d status = %d, want 200", i+1, w.Code)
		}
	}
	w4 := httptest.NewRecorder()
	r.ServeHTTP(w4, httptest.NewRequest(http.MethodGet, "/rides", nil))
	if w4.Code != http.StatusTooManyRequests {
		t.Fatalf("4th rides call status = %d, want 429", w4.Code)
	}

	// Location bucket must remain completely unaffected!
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/location", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("location call %d status = %d, want 200 (bucket leaked!)", i+1, w.Code)
		}
	}
}
