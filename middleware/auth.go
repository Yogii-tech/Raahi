package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"raahi-backend/config"
	"raahi-backend/utils"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	authCacheTTL         = 10 * time.Second
	numAuthCacheShards   = 64
	maxAuthCachePerShard = 800 // 64 * 800 = 51,200 max cached user entries
)

type authUserState struct {
	TokenVersion int    `bson:"token_version"`
	Role         string `bson:"role"`
}

type authCacheEntry struct {
	state     authUserState
	expiresAt time.Time
}

type authCacheShard struct {
	mu      sync.RWMutex
	entries map[primitive.ObjectID]authCacheEntry
}

type shardedAuthCache struct {
	shards [numAuthCacheShards]authCacheShard
}

func newShardedAuthCache() *shardedAuthCache {
	c := &shardedAuthCache{}
	for i := range c.shards {
		c.shards[i].entries = make(map[primitive.ObjectID]authCacheEntry)
	}
	return c
}

func (c *shardedAuthCache) shardFor(id primitive.ObjectID) *authCacheShard {
	// Distribute using the last byte of ObjectID (counter/random component)
	idx := int(id[11]) & (numAuthCacheShards - 1)
	return &c.shards[idx]
}

func (c *shardedAuthCache) get(id primitive.ObjectID, now time.Time) (authUserState, bool) {
	sh := c.shardFor(id)
	sh.mu.RLock()
	entry, ok := sh.entries[id]
	sh.mu.RUnlock()
	if !ok {
		return authUserState{}, false
	}
	if now.After(entry.expiresAt) {
		sh.mu.Lock()
		if cur, still := sh.entries[id]; still && now.After(cur.expiresAt) {
			delete(sh.entries, id)
		}
		sh.mu.Unlock()
		return authUserState{}, false
	}
	return entry.state, true
}

func (c *shardedAuthCache) set(id primitive.ObjectID, state authUserState, ttl time.Duration, now time.Time) {
	sh := c.shardFor(id)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if _, exists := sh.entries[id]; !exists && len(sh.entries) >= maxAuthCachePerShard {
		// Sweep expired entries first; if still full, evict earliest expiring entry
		for k, v := range sh.entries {
			if now.After(v.expiresAt) {
				delete(sh.entries, k)
			}
		}
		for len(sh.entries) >= maxAuthCachePerShard {
			var oldestKey primitive.ObjectID
			var earliestExp time.Time
			first := true
			for k, v := range sh.entries {
				if first || v.expiresAt.Before(earliestExp) {
					oldestKey = k
					earliestExp = v.expiresAt
					first = false
				}
			}
			if first {
				break
			}
			delete(sh.entries, oldestKey)
		}
	}

	sh.entries[id] = authCacheEntry{
		state:     state,
		expiresAt: now.Add(ttl),
	}
}

func (c *shardedAuthCache) invalidate(id primitive.ObjectID) {
	sh := c.shardFor(id)
	sh.mu.Lock()
	delete(sh.entries, id)
	sh.mu.Unlock()
}

func (c *shardedAuthCache) clear() {
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		sh.entries = make(map[primitive.ObjectID]authCacheEntry)
		sh.mu.Unlock()
	}
}

var (
	authUserCache      = newShardedAuthCache()
	authUserProjection = bson.M{"token_version": 1, "role": 1}
)

func buildAuthUserFindOneOptions() *options.FindOneOptions {
	return options.FindOne().SetProjection(authUserProjection)
}

// InvalidateAuthUserCache evicts a user's cached auth state immediately on logout or role change.
func InvalidateAuthUserCache(userID primitive.ObjectID) {
	if !userID.IsZero() {
		authUserCache.invalidate(userID)
	}
}

// ClearAuthCache clears the L1 auth user cache (for tests or emergency resets).
func ClearAuthCache() {
	authUserCache.clear()
}

var fetchAuthUser = func(ctx context.Context, userID primitive.ObjectID) (authUserState, error) {
	var user authUserState
	if config.Database == nil {
		return user, errors.New("database is not initialized")
	}
	dbCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := config.Database.Collection("users").FindOne(dbCtx, bson.M{"_id": userID}, buildAuthUserFindOneOptions()).Decode(&user)
	return user, err
}

func AuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authorization header missing"})
			c.Abort()
			return
		}

		parts := strings.Split(authHeader, " ")
		if len(parts) != 2 || parts[0] != "Bearer" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid authorization format"})
			c.Abort()
			return
		}

		userId, tokenVersion, err := utils.ValidateJWT(parts[1])
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired token"})
			c.Abort()
			return
		}

		now := time.Now()
		// Fast L1 cache hit only when cached token_version matches the presented token.
		// Mismatches or misses fall through to DB so promotions/refreshes/revocations verify cleanly.
		if cached, ok := authUserCache.get(userId, now); ok && cached.TokenVersion == tokenVersion {
			c.Set("userId", userId)
			c.Set("userRole", cached.Role)
			c.Next()
			return
		}

		// Session Revocation Check: Verify version against DB.
		// Operational DB errors return 503 so clients are not erroneously logged out during failovers.
		user, err := fetchAuthUser(c.Request.Context(), userId)
		if err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "Session revoked or expired"})
			} else {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Authentication service temporarily unavailable"})
			}
			c.Abort()
			return
		}
		if user.TokenVersion != tokenVersion {
			authUserCache.invalidate(userId)
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Session revoked or expired"})
			c.Abort()
			return
		}

		authUserCache.set(userId, user, authCacheTTL, now)
		c.Set("userId", userId)
		c.Set("userRole", user.Role)
		c.Next()
	}
}

func AdminOnlyMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		userIdVal, exists := c.Get("userId")
		if !exists {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			c.Abort()
			return
		}
		userId, ok := userIdVal.(primitive.ObjectID)
		if !ok {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			c.Abort()
			return
		}

		var role string
		if roleVal, hasRole := c.Get("userRole"); hasRole {
			if r, ok := roleVal.(string); ok {
				role = r
			}
		} else {
			user, err := fetchAuthUser(c.Request.Context(), userId)
			if err != nil {
				if errors.Is(err, mongo.ErrNoDocuments) {
					c.JSON(http.StatusUnauthorized, gin.H{"error": "User not found"})
				} else {
					c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Authentication service temporarily unavailable"})
				}
				c.Abort()
				return
			}
			role = user.Role
		}

		if role != "admin" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Forbidden: Requires Admin role"})
			c.Abort()
			return
		}

		c.Next()
	}
}
