package middleware

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"
)

const (
	numRateLimiterShards = 64
	defaultMaxPerShard   = 2048
	fnvOffset64          = uint64(14695981039346656037)
	fnvPrime64           = uint64(1099511628211)
)

type rateBucket struct {
	timestamps []time.Time
	window     time.Duration
	lastSeen   time.Time
}

type rateShard struct {
	mu      sync.Mutex
	buckets map[string]rateBucket
}

// ShardedRateStore is a bounded, 64-shard sliding-window rate-limiter store.
// Sharding eliminates single-mutex global lock contention across concurrent requests,
// while maxPerShard prevents unbounded memory growth under IP/key floods.
type ShardedRateStore struct {
	shards      [numRateLimiterShards]rateShard
	maxPerShard int
}

// NewShardedRateStore creates a sharded rate limiter store capped at maxPerShard entries per shard.
func NewShardedRateStore(maxPerShard int) *ShardedRateStore {
	if maxPerShard <= 0 {
		maxPerShard = defaultMaxPerShard
	}
	s := &ShardedRateStore{maxPerShard: maxPerShard}
	for i := range s.shards {
		s.shards[i].buckets = make(map[string]rateBucket)
	}
	return s
}

func fnvShardIdx(key string) int {
	h := fnvOffset64
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= fnvPrime64
	}
	return int(h & (numRateLimiterShards - 1))
}

func filterActiveTimestamps(times []time.Time, cutoff time.Time) []time.Time {
	n := 0
	for _, t := range times {
		if t.After(cutoff) {
			times[n] = t
			n++
		}
	}
	// Shrink backing slice if over-allocated to avoid retaining stale capacity
	if n == 0 {
		return nil
	}
	if cap(times) > n*2 && cap(times) > 16 {
		compacted := make([]time.Time, n)
		copy(compacted, times[:n])
		return compacted
	}
	return times[:n]
}

func cleanupShardLocked(sh *rateShard, now time.Time, defaultWindow time.Duration) {
	for k, bucket := range sh.buckets {
		w := bucket.window
		if w <= 0 {
			w = defaultWindow
		}
		active := filterActiveTimestamps(bucket.timestamps, now.Add(-w))
		if len(active) == 0 {
			delete(sh.buckets, k)
		} else {
			bucket.timestamps = active
			sh.buckets[k] = bucket
		}
	}
}

func evictOldestFromShardLocked(sh *rateShard, targetSize int) {
	for len(sh.buckets) >= targetSize {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, b := range sh.buckets {
			if first || b.lastSeen.Before(oldestTime) {
				oldestKey = k
				oldestTime = b.lastSeen
				first = false
			}
		}
		if first {
			break
		}
		delete(sh.buckets, oldestKey)
	}
}

// CheckOnly checks whether key is currently below maxRequests within window without recording a hit.
func (s *ShardedRateStore) CheckOnly(key string, maxRequests int, window time.Duration, now time.Time) bool {
	sh := &s.shards[fnvShardIdx(key)]
	cutoff := now.Add(-window)

	sh.mu.Lock()
	defer sh.mu.Unlock()

	bucket, exists := sh.buckets[key]
	if !exists {
		return true
	}
	active := filterActiveTimestamps(bucket.timestamps, cutoff)
	if len(active) == 0 {
		delete(sh.buckets, key)
		return true
	}
	bucket.timestamps = active
	sh.buckets[key] = bucket
	return len(active) < maxRequests
}

// Allow checks whether key is below maxRequests within window and records now if allowed.
func (s *ShardedRateStore) Allow(key string, maxRequests int, window time.Duration, now time.Time) bool {
	sh := &s.shards[fnvShardIdx(key)]
	cutoff := now.Add(-window)

	sh.mu.Lock()
	defer sh.mu.Unlock()

	bucket, exists := sh.buckets[key]
	if !exists && len(sh.buckets) >= s.maxPerShard {
		cleanupShardLocked(sh, now, 10*time.Minute)
		if len(sh.buckets) >= s.maxPerShard {
			evictOldestFromShardLocked(sh, s.maxPerShard)
		}
	}

	if window > bucket.window {
		bucket.window = window
	}
	active := filterActiveTimestamps(bucket.timestamps, cutoff)
	if len(active) >= maxRequests {
		if len(active) == 0 {
			delete(sh.buckets, key)
		} else {
			bucket.timestamps = active
			sh.buckets[key] = bucket
		}
		return false
	}

	active = append(active, now)
	bucket.timestamps = active
	bucket.lastSeen = now
	sh.buckets[key] = bucket
	return true
}

// Cleanup evicts expired timestamps and empty buckets shard-by-shard without blocking other shards.
func (s *ShardedRateStore) Cleanup(now time.Time, defaultWindow time.Duration) {
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		cleanupShardLocked(sh, now, defaultWindow)
		sh.mu.Unlock()
	}
}

// TotalBuckets returns the total number of active keys across all shards (useful for metrics/tests).
func (s *ShardedRateStore) TotalBuckets() int {
	total := 0
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		total += len(sh.buckets)
		sh.mu.Unlock()
	}
	return total
}

// SetBucketForTest inserts a bucket directly for deterministic unit tests.
func (s *ShardedRateStore) SetBucketForTest(key string, timestamps []time.Time, window time.Duration) {
	sh := &s.shards[fnvShardIdx(key)]
	var last time.Time
	if len(timestamps) > 0 {
		last = timestamps[len(timestamps)-1]
	}
	sh.mu.Lock()
	sh.buckets[key] = rateBucket{
		timestamps: append([]time.Time(nil), timestamps...),
		window:     window,
		lastSeen:   last,
	}
	sh.mu.Unlock()
}

// GetBucketCountForTest returns whether a bucket exists and its remaining timestamp count.
func (s *ShardedRateStore) GetBucketCountForTest(key string) (int, bool) {
	sh := &s.shards[fnvShardIdx(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	b, ok := sh.buckets[key]
	if !ok {
		return 0, false
	}
	return len(b.timestamps), true
}

// DeleteBucketForTest removes a bucket by key.
func (s *ShardedRateStore) DeleteBucketForTest(key string) {
	sh := &s.shards[fnvShardIdx(key)]
	sh.mu.Lock()
	delete(sh.buckets, key)
	sh.mu.Unlock()
}

var (
	otpLimiterStore    = NewShardedRateStore(defaultMaxPerShard)
	globalLimiterStore = NewShardedRateStore(defaultMaxPerShard)
)

func cleanupGlobalLimiterStore(now time.Time) {
	globalLimiterStore.Cleanup(now, 10*time.Minute)
}

func init() {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			otpLimiterStore.Cleanup(time.Now(), 10*time.Minute)
		}
	}()
	go func() {
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			cleanupGlobalLimiterStore(time.Now())
		}
	}()
}

// normalizeRateLimitPhone normalizes Indian/international phone formatting
// (spaces, hyphens, +91, 0091, 91, leading 0) so formatting variants share one rate-limit bucket.
func normalizeRateLimitPhone(raw string) string {
	var digits strings.Builder
	digits.Grow(len(raw))
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsDigit(r) {
			digits.WriteRune(r)
		}
	}
	clean := digits.String()
	if clean == "" {
		return ""
	}
	if len(clean) > 10 && strings.HasPrefix(clean, "0091") {
		clean = clean[4:]
	} else if len(clean) > 10 && strings.HasPrefix(clean, "91") {
		clean = clean[2:]
	}
	if len(clean) == 11 && strings.HasPrefix(clean, "0") {
		clean = clean[1:]
	}
	return clean
}

func maskPhoneNumber(phone string) string {
	clean := strings.TrimSpace(phone)
	if len(clean) <= 4 {
		return "****"
	}
	return clean[:2] + "******" + clean[len(clean)-2:]
}

func OTPRateLimiter() gin.HandlerFunc {
	return func(c *gin.Context) {
		clientIP := c.ClientIP()

		// Read body to extract phone number if present (bounded to 1MB for safety)
		var bodyBytes []byte
		if c.Request.Body != nil {
			bodyBytes, _ = io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
			// Restore body so downstream handlers can read it
			c.Request.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))
		}

		var req struct {
			PhoneNumber string `json:"phone_number"`
		}
		if len(bodyBytes) > 0 {
			_ = json.Unmarshal(bodyBytes, &req)
		}

		rawPhone := strings.TrimSpace(req.PhoneNumber)
		normPhone := normalizeRateLimitPhone(rawPhone)
		now := time.Now()
		const otpWindow = 10 * time.Minute

		ipKey := "otp_ip:" + clientIP
		if !otpLimiterStore.CheckOnly(ipKey, 5, otpWindow, now) {
			log.Printf("[OTP RATE LIMIT EXCEEDED] IP: %s | Path: %s | Exceeded IP limit (5 per 10 mins)", clientIP, c.Request.URL.Path)
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":       "Too many OTP requests from your IP address. Please try again after 10 minutes.",
				"retry_after": 600,
			})
			c.Abort()
			return
		}

		if normPhone != "" {
			phoneKey := "otp_phone:" + normPhone
			if !otpLimiterStore.Allow(phoneKey, 3, otpWindow, now) {
				masked := maskPhoneNumber(normPhone)
				log.Printf("[OTP RATE LIMIT EXCEEDED] IP: %s | Phone: %s | Path: %s | Exceeded Phone limit (3 per 10 mins)", clientIP, masked, c.Request.URL.Path)
				c.JSON(http.StatusTooManyRequests, gin.H{
					"error":       "Too many OTP requests for this phone number. Please try again after 10 minutes.",
					"retry_after": 600,
				})
				c.Abort()
				return
			}
		}

		// Record IP hit after passing both checks
		if !otpLimiterStore.Allow(ipKey, 5, otpWindow, now) {
			log.Printf("[OTP RATE LIMIT EXCEEDED] IP: %s | Path: %s | Exceeded IP limit (5 per 10 mins)", clientIP, c.Request.URL.Path)
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":       "Too many OTP requests from your IP address. Please try again after 10 minutes.",
				"retry_after": 600,
			})
			c.Abort()
			return
		}

		masked := "N/A"
		if normPhone != "" {
			masked = maskPhoneNumber(normPhone)
		}
		log.Printf("[OTP API LOG] Time: %s | IP: %s | Phone: %s | Path: %s | UserAgent: %s",
			now.Format("2006-01-02 15:04:05"), clientIP, masked, c.Request.URL.Path, c.Request.UserAgent())

		c.Next()
	}
}

// GlobalRateLimiter limits authenticated users to maxRequests per window.
// It keys on the "userId" set by AuthMiddleware. If userId is not set
// (unauthenticated route), it falls back to client IP.
// label separates route-group buckets so endpoints don't collide on one shared bucket.
func GlobalRateLimiter(maxRequests int, window time.Duration, label ...string) gin.HandlerFunc {
	suffix := ""
	if len(label) > 0 && label[0] != "" {
		suffix = ":" + label[0]
	}
	return func(c *gin.Context) {
		base := c.ClientIP()
		if uid, exists := c.Get("userId"); exists {
			if hexer, ok := uid.(interface{ Hex() string }); ok {
				base = "user:" + hexer.Hex()
			} else if s, ok := uid.(string); ok && s != "" {
				base = "user:" + s
			}
		}
		key := base + suffix

		if !globalLimiterStore.Allow(key, maxRequests, window, time.Now()) {
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":       "Rate limit exceeded. Please slow down.",
				"retry_after": int(window.Seconds()),
			})
			c.Abort()
			return
		}

		c.Next()
	}
}
