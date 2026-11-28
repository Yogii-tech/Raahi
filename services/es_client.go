package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrElasticsearchDisabled = errors.New("elasticsearch is not configured")
	ErrCircuitOpen           = errors.New("elasticsearch circuit breaker is open")
)

const (
	defaultESIndex     = "raahi_locations"
	defaultESTimeoutMs = 1500
	defaultCBThreshold = 3
	defaultCBCooldown  = 30 * time.Second
)

// ESConfig controls the pure-Go Elasticsearch client connection and timeouts.
type ESConfig struct {
	URL       string
	APIKey    string
	Username  string
	Password  string
	Index     string
	Timeout   time.Duration
	IndexBulk time.Duration
}

// LoadESConfigFromEnv builds ESConfig from environment variables.
// When ELASTICSEARCH_URL is empty, Elasticsearch integration stays cleanly disabled.
func LoadESConfigFromEnv() ESConfig {
	rawURL := strings.TrimSpace(os.Getenv("ELASTICSEARCH_URL"))
	rawURL = strings.TrimRight(rawURL, "/")

	index := strings.TrimSpace(os.Getenv("ELASTICSEARCH_INDEX"))
	if index == "" {
		index = defaultESIndex
	}

	timeoutMs := defaultESTimeoutMs
	if rawTimeout := strings.TrimSpace(os.Getenv("ELASTICSEARCH_TIMEOUT_MS")); rawTimeout != "" {
		if parsed, err := strconv.Atoi(rawTimeout); err == nil {
			if parsed < 200 {
				parsed = 200
			} else if parsed > 10000 {
				parsed = 10000
			}
			timeoutMs = parsed
		}
	}

	return ESConfig{
		URL:       rawURL,
		APIKey:    strings.TrimSpace(os.Getenv("ELASTICSEARCH_API_KEY")),
		Username:  strings.TrimSpace(os.Getenv("ELASTICSEARCH_USERNAME")),
		Password:  strings.TrimSpace(os.Getenv("ELASTICSEARCH_PASSWORD")),
		Index:     index,
		Timeout:   time.Duration(timeoutMs) * time.Millisecond,
		IndexBulk: 5 * time.Second,
	}
}

type esCircuitBreaker struct {
	mu           sync.Mutex
	failures     int
	threshold    int
	cooldown     time.Duration
	openUntil    time.Time
	halfOpenBusy bool
	now          func() time.Time
}

func newESCircuitBreaker(threshold int, cooldown time.Duration) *esCircuitBreaker {
	if threshold <= 0 {
		threshold = defaultCBThreshold
	}
	if cooldown <= 0 {
		cooldown = defaultCBCooldown
	}
	return &esCircuitBreaker{
		threshold: threshold,
		cooldown:  cooldown,
		now:       time.Now,
	}
}

func (cb *esCircuitBreaker) Allow() (isHalfOpenProbe bool, allowed bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.openUntil.IsZero() {
		return false, true
	}
	now := cb.now()
	if now.Before(cb.openUntil) {
		return false, false
	}
	if cb.halfOpenBusy {
		return false, false
	}
	cb.halfOpenBusy = true
	return true, true
}

func (cb *esCircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	cb.failures = 0
	cb.openUntil = time.Time{}
	cb.halfOpenBusy = false
	cb.mu.Unlock()
}

func (cb *esCircuitBreaker) RecordFailure(isProbe bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.halfOpenBusy = false
	if isProbe {
		cb.openUntil = cb.now().Add(cb.cooldown)
		return
	}
	cb.failures++
	if cb.failures >= cb.threshold {
		cb.openUntil = cb.now().Add(cb.cooldown)
	}
}

func (cb *esCircuitBreaker) ReleaseProbe(isProbe bool) {
	if !isProbe {
		return
	}
	cb.mu.Lock()
	cb.halfOpenBusy = false
	cb.mu.Unlock()
}

func (cb *esCircuitBreaker) IsOpen() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return !cb.openUntil.IsZero() && cb.now().Before(cb.openUntil)
}

func (cb *esCircuitBreaker) Failures() int {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.failures
}

var sharedESTransport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
	DialContext: (&net.Dialer{
		Timeout:   2 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          50,
	MaxIdleConnsPerHost:   20,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   2 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

// ESClient is a zero-dependency HTTP/JSON Elasticsearch 8.x client with circuit breaker support.
type ESClient struct {
	cfg        ESConfig
	httpClient *http.Client
	cb         *esCircuitBreaker
}

// NewESClient constructs an ESClient for cfg. When cfg.URL is empty, IsEnabled() returns false.
func NewESClient(cfg ESConfig) *ESClient {
	if cfg.Index == "" {
		cfg.Index = defaultESIndex
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultESTimeoutMs * time.Millisecond
	}
	if cfg.IndexBulk <= 0 {
		cfg.IndexBulk = 5 * time.Second
	}
	return &ESClient{
		cfg: cfg,
		httpClient: &http.Client{
			Transport: sharedESTransport,
			Timeout:   cfg.IndexBulk,
		},
		cb: newESCircuitBreaker(defaultCBThreshold, defaultCBCooldown),
	}
}

// IsEnabled reports whether an Elasticsearch endpoint URL is configured.
func (c *ESClient) IsEnabled() bool {
	return c != nil && strings.TrimSpace(c.cfg.URL) != ""
}

// IndexName returns the configured index or alias name.
func (c *ESClient) IndexName() string {
	if c == nil || c.cfg.Index == "" {
		return defaultESIndex
	}
	return c.cfg.Index
}

type esStatusError struct {
	StatusCode int
	Body       string
}

func (e *esStatusError) Error() string {
	return fmt.Sprintf("elasticsearch HTTP %d: %s", e.StatusCode, e.Body)
}

func isTransientESFailure(err error) bool {
	if err == nil {
		return false
	}
	var stErr *esStatusError
	if errors.As(err, &stErr) {
		return stErr.StatusCode == http.StatusTooManyRequests || stErr.StatusCode >= 500
	}
	return true
}

func (c *ESClient) doRequest(ctx context.Context, method, path, contentType string, body []byte, timeout time.Duration, out interface{}) (int, []byte, error) {
	if !c.IsEnabled() {
		return 0, nil, ErrElasticsearchDisabled
	}
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return 0, nil, ctx.Err()
	}

	isProbe, allowed := c.cb.Allow()
	if !allowed {
		return 0, nil, ErrCircuitOpen
	}

	reqCtx := ctx
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	var cancel context.CancelFunc
	if timeout > 0 {
		reqCtx, cancel = context.WithTimeout(reqCtx, timeout)
		defer cancel()
	}

	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}

	targetURL := strings.TrimRight(c.cfg.URL, "/") + path
	req, err := http.NewRequestWithContext(reqCtx, method, targetURL, bodyReader)
	if err != nil {
		if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
			c.cb.ReleaseProbe(isProbe)
			return 0, nil, err
		}
		c.cb.RecordFailure(isProbe)
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "ApiKey "+c.cfg.APIKey)
	} else if c.cfg.Username != "" {
		req.SetBasicAuth(c.cfg.Username, c.cfg.Password)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
			c.cb.ReleaseProbe(isProbe)
			return 0, nil, err
		}
		c.cb.RecordFailure(isProbe)
		return 0, nil, err
	}
	defer resp.Body.Close()

	respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
			c.cb.ReleaseProbe(isProbe)
			return resp.StatusCode, nil, readErr
		}
		c.cb.RecordFailure(isProbe)
		return resp.StatusCode, nil, readErr
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		stErr := &esStatusError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(respBytes))}
		if isTransientESFailure(stErr) {
			c.cb.RecordFailure(isProbe)
		} else if isProbe {
			// A clean 4xx response proves ES itself is reachable
			c.cb.RecordSuccess()
		}
		return resp.StatusCode, respBytes, stErr
	}

	c.cb.RecordSuccess()
	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return resp.StatusCode, respBytes, fmt.Errorf("decode elasticsearch response: %w", err)
		}
	}
	return resp.StatusCode, respBytes, nil
}

// BuildLocationIndexDefinition returns the Elasticsearch 8.x index settings, mappings, and alias config.
func BuildLocationIndexDefinition(aliasName string) map[string]interface{} {
	return map[string]interface{}{
		"settings": map[string]interface{}{
			"number_of_shards":     1,
			"auto_expand_replicas": "0-1",
			"index.max_ngram_diff": 18,
			"analysis": map[string]interface{}{
				"filter": map[string]interface{}{
					"loc_edge_ngram": map[string]interface{}{
						"type":     "edge_ngram",
						"min_gram": 2,
						"max_gram": 20,
					},
				},
				"normalizer": map[string]interface{}{
					"lowercase_normalizer": map[string]interface{}{
						"type":   "custom",
						"filter": []string{"lowercase", "asciifolding"},
					},
				},
				"analyzer": map[string]interface{}{
					"loc_autocomplete": map[string]interface{}{
						"type":      "custom",
						"tokenizer": "standard",
						"filter":    []string{"lowercase", "asciifolding", "loc_edge_ngram"},
					},
					"loc_search": map[string]interface{}{
						"type":      "custom",
						"tokenizer": "standard",
						"filter":    []string{"lowercase", "asciifolding"},
					},
					"loc_fuzzy": map[string]interface{}{
						"type":      "custom",
						"tokenizer": "standard",
						"filter":    []string{"lowercase", "asciifolding"},
					},
				},
			},
		},
		"mappings": map[string]interface{}{
			"properties": map[string]interface{}{
				"id":       map[string]interface{}{"type": "keyword"},
				"place_id": map[string]interface{}{"type": "keyword"},
				"name": map[string]interface{}{
					"type":            "text",
					"analyzer":        "loc_autocomplete",
					"search_analyzer": "loc_search",
					"fields": map[string]interface{}{
						"keyword": map[string]interface{}{
							"type":       "keyword",
							"normalizer": "lowercase_normalizer",
						},
						"fuzzy": map[string]interface{}{
							"type":     "text",
							"analyzer": "loc_fuzzy",
						},
					},
				},
				"display_name": map[string]interface{}{
					"type":            "text",
					"analyzer":        "loc_autocomplete",
					"search_analyzer": "loc_search",
					"fields": map[string]interface{}{
						"fuzzy": map[string]interface{}{
							"type":     "text",
							"analyzer": "loc_fuzzy",
						},
					},
				},
				"subtitle": map[string]interface{}{
					"type":     "text",
					"analyzer": "loc_search",
				},
				"aliases": map[string]interface{}{
					"type":            "text",
					"analyzer":        "loc_autocomplete",
					"search_analyzer": "loc_search",
					"fields": map[string]interface{}{
						"fuzzy": map[string]interface{}{
							"type":     "text",
							"analyzer": "loc_fuzzy",
						},
					},
				},
				"state":              map[string]interface{}{"type": "keyword"},
				"district":           map[string]interface{}{"type": "keyword"},
				"country":            map[string]interface{}{"type": "keyword"},
				"place_type":         map[string]interface{}{"type": "keyword"},
				"location":           map[string]interface{}{"type": "geo_point", "ignore_malformed": true},
				"roles":              map[string]interface{}{"type": "keyword"},
				"fields":             map[string]interface{}{"type": "keyword"},
				"pickup_count":       map[string]interface{}{"type": "integer"},
				"dropoff_count":      map[string]interface{}{"type": "integer"},
				"driver_route_count": map[string]interface{}{"type": "integer"},
				"popularity":         map[string]interface{}{"type": "float"},
				"sources":            map[string]interface{}{"type": "keyword"},
				"updated_at":         map[string]interface{}{"type": "date"},
			},
		},
		"aliases": map[string]interface{}{
			aliasName: map[string]interface{}{},
		},
	}
}

// EnsureIndex checks whether the index or alias exists and creates `<index>_v1` with alias `<index>` if absent.
func (c *ESClient) EnsureIndex(ctx context.Context) error {
	if !c.IsEnabled() {
		return ErrElasticsearchDisabled
	}

	alias := c.IndexName()
	status, _, err := c.doRequest(ctx, http.MethodHead, "/"+alias, "", nil, c.cfg.IndexBulk, nil)
	if err == nil && status >= 200 && status < 300 {
		return nil
	}
	var stErr *esStatusError
	if err != nil && (!errors.As(err, &stErr) || stErr.StatusCode != http.StatusNotFound) {
		return err
	}

	physicalIndex := alias + "_v1"
	payload, mErr := json.Marshal(BuildLocationIndexDefinition(alias))
	if mErr != nil {
		return mErr
	}

	_, respBody, putErr := c.doRequest(ctx, http.MethodPut, "/"+physicalIndex, "application/json", payload, c.cfg.IndexBulk, nil)
	if putErr != nil {
		if errors.As(putErr, &stErr) && strings.Contains(strings.ToLower(string(respBody)), "resource_already_exists_exception") {
			return nil
		}
		return putErr
	}
	return nil
}

// BulkUpsertLocations upserts documents in batches using Elasticsearch `_bulk` update+doc_as_upsert.
func (c *ESClient) BulkUpsertLocations(ctx context.Context, docs []*LocationDocument) (int, error) {
	if !c.IsEnabled() {
		return 0, ErrElasticsearchDisabled
	}
	if len(docs) == 0 {
		return 0, nil
	}

	const batchSize = 200
	index := c.IndexName()
	upserted := 0

	for start := 0; start < len(docs); start += batchSize {
		end := start + batchSize
		if end > len(docs) {
			end = len(docs)
		}
		var buf bytes.Buffer
		countInBatch := 0
		for _, doc := range docs[start:end] {
			if doc == nil || doc.ID == "" || strings.TrimSpace(doc.Name) == "" {
				continue
			}
			metaLine, err := json.Marshal(map[string]interface{}{
				"update": map[string]interface{}{
					"_index": index,
					"_id":    doc.ID,
				},
			})
			if err != nil {
				continue
			}
			docLine, err := json.Marshal(map[string]interface{}{
				"doc":           doc,
				"doc_as_upsert": true,
			})
			if err != nil {
				continue
			}
			buf.Write(metaLine)
			buf.WriteByte('\n')
			buf.Write(docLine)
			buf.WriteByte('\n')
			countInBatch++
		}
		if countInBatch == 0 {
			continue
		}

		var bulkResp struct {
			Errors bool `json:"errors"`
			Items  []map[string]struct {
				Status int `json:"status"`
				Error  *struct {
					Type   string `json:"type"`
					Reason string `json:"reason"`
				} `json:"error,omitempty"`
			} `json:"items"`
		}
		if _, _, err := c.doRequest(ctx, http.MethodPost, "/_bulk", "application/x-ndjson", buf.Bytes(), c.cfg.IndexBulk, &bulkResp); err != nil {
			return upserted, err
		}
		if bulkResp.Errors {
			failed := 0
			for _, item := range bulkResp.Items {
				for _, action := range item {
					if action.Error != nil {
						failed++
					}
				}
			}
			upserted += countInBatch - failed
			if failed > 0 {
				return upserted, fmt.Errorf("elasticsearch bulk completed with %d item error(s)", failed)
			}
		} else {
			upserted += countInBatch
		}
	}
	return upserted, nil
}

type esSearchHit struct {
	ID        string              `json:"_id"`
	Score     float64             `json:"_score"`
	Source    LocationDocument    `json:"_source"`
	Highlight map[string][]string `json:"highlight,omitempty"`
}

type esSearchResponse struct {
	Hits struct {
		Hits []esSearchHit `json:"hits"`
	} `json:"hits"`
}

// Search executes a raw Elasticsearch `_search` payload against the locations alias/index.
func (c *ESClient) Search(ctx context.Context, queryPayload map[string]interface{}) ([]esSearchHit, error) {
	if !c.IsEnabled() {
		return nil, ErrElasticsearchDisabled
	}

	raw, err := json.Marshal(queryPayload)
	if err != nil {
		return nil, err
	}

	var resp esSearchResponse
	path := "/" + c.IndexName() + "/_search"
	if _, _, err := c.doRequest(ctx, http.MethodPost, path, "application/json", raw, c.cfg.Timeout, &resp); err != nil {
		return nil, err
	}
	return resp.Hits.Hits, nil
}
