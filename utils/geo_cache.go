package utils

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"raahi-backend/config"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/sync/singleflight"
)

// sharedExternalTransport pools TCP/TLS connections across all outbound
// OSM Nominatim, OSRM, and Overpass HTTP calls instead of relying on
// http.DefaultTransport's MaxIdleConnsPerHost=2.
var sharedExternalTransport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
	DialContext: (&net.Dialer{
		Timeout:   3 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          100,
	MaxIdleConnsPerHost:   20,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   3 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

var (
	externalClient3s = &http.Client{Transport: sharedExternalTransport, Timeout: 3 * time.Second}
	externalClient4s = &http.Client{Transport: sharedExternalTransport, Timeout: 4 * time.Second}
	externalClient5s = &http.Client{Transport: sharedExternalTransport, Timeout: 5 * time.Second}
)

func getExternalHTTPClient(timeout time.Duration) *http.Client {
	switch timeout {
	case 3 * time.Second:
		return externalClient3s
	case 4 * time.Second:
		return externalClient4s
	case 5 * time.Second:
		return externalClient5s
	default:
		return &http.Client{Transport: sharedExternalTransport, Timeout: timeout}
	}
}

type lruCacheItem struct {
	key       string
	value     interface{}
	expiresAt time.Time
}

// lruTTLCache is a bounded, thread-safe L1 LRU cache with per-entry TTL.
type lruTTLCache struct {
	mu         sync.Mutex
	maxEntries int
	ll         *list.List
	items      map[string]*list.Element
}

func newLRUTTLCache(maxEntries int) *lruTTLCache {
	if maxEntries <= 0 {
		maxEntries = 1024
	}
	return &lruTTLCache{
		maxEntries: maxEntries,
		ll:         list.New(),
		items:      make(map[string]*list.Element, maxEntries),
	}
}

func (c *lruTTLCache) Get(key string, now time.Time) (interface{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	item := el.Value.(*lruCacheItem)
	if !item.expiresAt.IsZero() && now.After(item.expiresAt) {
		c.ll.Remove(el)
		delete(c.items, key)
		return nil, false
	}
	c.ll.MoveToFront(el)
	return item.value, true
}

func (c *lruTTLCache) Set(key string, value interface{}, ttl time.Duration, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var exp time.Time
	if ttl > 0 {
		exp = now.Add(ttl)
	}

	if el, ok := c.items[key]; ok {
		item := el.Value.(*lruCacheItem)
		item.value = value
		item.expiresAt = exp
		c.ll.MoveToFront(el)
		return
	}

	// Evict expired tail items first if full, then true LRU tail.
	for c.ll.Len() >= c.maxEntries {
		tail := c.ll.Back()
		if tail == nil {
			break
		}
		tailItem := tail.Value.(*lruCacheItem)
		c.ll.Remove(tail)
		delete(c.items, tailItem.key)
	}

	el := c.ll.PushFront(&lruCacheItem{
		key:       key,
		value:     value,
		expiresAt: exp,
	})
	c.items[key] = el
}

func (c *lruTTLCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}

func (c *lruTTLCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ll.Init()
	c.items = make(map[string]*list.Element, c.maxEntries)
}

type geoL2Store interface {
	Get(ctx context.Context, key string, now time.Time) ([]byte, bool)
	Set(ctx context.Context, key string, payload []byte, expiresAt time.Time, now time.Time)
}

type mongoGeoL2Store struct{}

type geoCacheDocument struct {
	Key       string    `bson:"key"`
	Data      []byte    `bson:"data"`
	ExpiresAt time.Time `bson:"expiresAt"`
	UpdatedAt time.Time `bson:"updatedAt"`
}

func (mongoGeoL2Store) Get(ctx context.Context, key string, now time.Time) ([]byte, bool) {
	col := config.GetGeoCacheCollection()
	if col == nil {
		return nil, false
	}
	dbCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	var doc geoCacheDocument
	err := col.FindOne(
		dbCtx,
		bson.M{"key": key, "expiresAt": bson.M{"$gt": now}},
		options.FindOne().SetProjection(bson.M{"data": 1}),
	).Decode(&doc)
	if err != nil {
		if !errors.Is(err, mongo.ErrNoDocuments) {
			log.Printf("[GeoCache][WARN] L2 lookup failed for %q: %v", key, err)
		}
		return nil, false
	}
	if len(doc.Data) == 0 {
		return nil, false
	}
	return doc.Data, true
}

func (mongoGeoL2Store) Set(ctx context.Context, key string, payload []byte, expiresAt time.Time, now time.Time) {
	col := config.GetGeoCacheCollection()
	if col == nil || len(payload) == 0 {
		return
	}
	dbCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	_, err := col.UpdateOne(
		dbCtx,
		bson.M{"key": key},
		bson.M{
			"$set": bson.M{
				"key":       key,
				"data":      payload,
				"expiresAt": expiresAt,
				"updatedAt": now,
			},
		},
		options.Update().SetUpsert(true),
	)
	if err != nil {
		log.Printf("[GeoCache][WARN] L2 upsert failed for %q: %v", key, err)
	}
}

const (
	geoL1MaxEntries      = 4096
	overpassL1MaxEntries = 1024

	geocodeL1TTL  = 6 * time.Hour
	geocodeL2TTL  = 7 * 24 * time.Hour
	revGeoL1TTL   = 6 * time.Hour
	revGeoL2TTL   = 7 * 24 * time.Hour
	osrmL1TTL     = 2 * time.Hour
	osrmL2TTL     = 24 * time.Hour
	searchL1TTL   = 30 * time.Minute
	searchL2TTL   = 6 * time.Hour
	overpassL1TTL = 1 * time.Hour
	overpassL2TTL = 12 * time.Hour
)

var (
	geoL1Cache      = newLRUTTLCache(geoL1MaxEntries)
	overpassL1Cache = newLRUTTLCache(overpassL1MaxEntries)
	geoFlight       singleflight.Group
	activeGeoL2     geoL2Store = mongoGeoL2Store{}
	geoNow                     = time.Now
)

// fetchWithGeoCache checks L1 LRU/TTL cache, then deduplicates misses across concurrent
// callers with singleflight (checking L2 Mongo geo_cache before invoking fetchFn).
func fetchWithGeoCache[T any](
	ctx context.Context,
	key string,
	l1 *lruTTLCache,
	l1TTL, l2TTL time.Duration,
	sfTimeout time.Duration,
	fetchFn func(context.Context) (T, error),
) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}

	now := geoNow()
	if val, ok := l1.Get(key, now); ok {
		if typed, okType := val.(T); okType {
			return typed, nil
		}
	}

	if ctx.Err() != nil {
		return zero, ctx.Err()
	}

	ch := geoFlight.DoChan(key, func() (interface{}, error) {
		nowInner := geoNow()
		if val, ok := l1.Get(key, nowInner); ok {
			if typed, okType := val.(T); okType {
				return typed, nil
			}
		}

		sfCtx, cancel := context.WithTimeout(context.Background(), sfTimeout)
		defer cancel()

		if raw, ok := activeGeoL2.Get(sfCtx, key, nowInner); ok {
			var decoded T
			if err := json.Unmarshal(raw, &decoded); err == nil {
				l1.Set(key, decoded, l1TTL, nowInner)
				return decoded, nil
			}
		}

		fresh, err := fetchFn(sfCtx)
		if err != nil {
			return nil, err
		}

		writeNow := geoNow()
		l1.Set(key, fresh, l1TTL, writeNow)
		if payload, mErr := json.Marshal(fresh); mErr == nil {
			activeGeoL2.Set(sfCtx, key, payload, writeNow.Add(l2TTL), writeNow)
		}
		return fresh, nil
	})

	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return zero, res.Err
		}
		typed, ok := res.Val.(T)
		if !ok {
			return zero, errors.New("unexpected cache entry type")
		}
		return typed, nil
	}
}
