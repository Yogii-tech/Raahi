package main

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func init() {
	gin.SetMode(gin.TestMode)
}

func TestConfigureTrustedProxies_DefeatsSpoofedXFF(t *testing.T) {
	tests := []struct {
		name       string
		env        string
		remoteAddr string
		xff        string
		xRealIP    string
		wantIP     string
	}{
		{
			name:       "direct untrusted client cannot spoof XFF or X-Real-Ip",
			env:        "",
			remoteAddr: "198.51.100.42:54321",
			xff:        "1.2.3.4",
			xRealIP:    "5.6.7.8",
			wantIP:     "198.51.100.42",
		},
		{
			name:       "Cloud Run link-local proxy ignores leftmost spoofed XFF and extracts real client",
			env:        "",
			remoteAddr: "169.254.1.1:43210",
			xff:        "1.2.3.4, 203.0.113.99",
			xRealIP:    "5.6.7.8",
			wantIP:     "203.0.113.99",
		},
		{
			name:       "Cloud Run plus Google Cloud LB skips trusted GFE hop and picks untrusted client",
			env:        "",
			remoteAddr: "169.254.1.1:43210",
			xff:        "1.2.3.4, 203.0.113.99, 130.211.1.5",
			wantIP:     "203.0.113.99",
		},
		{
			name:       "loopback proxy extracts single client IP",
			env:        "",
			remoteAddr: "127.0.0.1:50000",
			xff:        "203.0.113.77",
			wantIP:     "203.0.113.77",
		},
		{
			name:       "X-Real-Ip fallback is ignored when XFF absent",
			env:        "",
			remoteAddr: "169.254.1.1:43210",
			xRealIP:    "1.2.3.4",
			wantIP:     "169.254.1.1",
		},
		{
			name:       "explicit none disables forwarded headers",
			env:        "none",
			remoteAddr: "127.0.0.1:50000",
			xff:        "203.0.113.77",
			wantIP:     "127.0.0.1",
		},
		{
			name:       "custom CIDR trusts matching hop and rejects unlisted hop",
			env:        "10.10.0.0/16",
			remoteAddr: "10.10.1.5:1234",
			xff:        "9.9.9.9, 198.51.100.12",
			wantIP:     "198.51.100.12",
		},
		{
			name:       "custom CIDR rejects non-matching proxy hop",
			env:        "10.10.0.0/16",
			remoteAddr: "169.254.1.1:1234",
			xff:        "198.51.100.12",
			wantIP:     "169.254.1.1",
		},
		{
			name:       "invalid TRUSTED_PROXIES fails closed to RemoteAddr",
			env:        "not-a-valid-cidr",
			remoteAddr: "169.254.1.1:1234",
			xff:        "198.51.100.12",
			wantIP:     "169.254.1.1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			if err := configureTrustedProxies(r, tc.env); err != nil {
				t.Fatalf("configureTrustedProxies failed: %v", err)
			}
			var gotIP string
			r.GET("/ip", func(c *gin.Context) {
				gotIP = c.ClientIP()
				c.Status(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, "/ip", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			if tc.xRealIP != "" {
				req.Header.Set("X-Real-Ip", tc.xRealIP)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if gotIP != tc.wantIP {
				t.Errorf("ClientIP() = %q, want %q", gotIP, tc.wantIP)
			}
		})
	}
}

func TestGzipMiddleware(t *testing.T) {
	largeJSON := map[string]string{"payload": strings.Repeat("goraahi-ride-data-", 60)}
	smallJSON := map[string]string{"ok": "true"}

	newRouter := func() *gin.Engine {
		r := gin.New()
		r.Use(gzipMiddleware())
		r.GET("/large-json", func(c *gin.Context) {
			c.JSON(http.StatusOK, largeJSON)
		})
		r.GET("/small-json", func(c *gin.Context) {
			c.JSON(http.StatusOK, smallJSON)
		})
		r.GET("/chunked-text", func(c *gin.Context) {
			c.Header("Content-Type", "text/plain; charset=utf-8")
			c.Status(http.StatusOK)
			_, _ = c.Writer.WriteString(strings.Repeat("a", 300))
			_, _ = c.Writer.WriteString(strings.Repeat("b", 300))
		})
		r.GET("/binary", func(c *gin.Context) {
			c.Data(http.StatusOK, "application/octet-stream", []byte(strings.Repeat("X", 1024)))
		})
		r.GET("/sse", func(c *gin.Context) {
			c.Header("Content-Type", "text/event-stream")
			c.Status(http.StatusOK)
			_, _ = c.Writer.WriteString("data: " + strings.Repeat("event-", 120) + "\n\n")
			c.Writer.Flush()
		})
		r.GET("/preencoded", func(c *gin.Context) {
			c.Header("Content-Encoding", "br")
			c.Data(http.StatusOK, "application/json", []byte(strings.Repeat("Z", 1024)))
		})
		r.GET("/nocontent", func(c *gin.Context) {
			c.Status(http.StatusNoContent)
		})
		return r
	}

	t.Run("compresses JSON >= 512B when Accept-Encoding includes gzip", func(t *testing.T) {
		r := newRouter()
		req := httptest.NewRequest(http.MethodGet, "/large-json", nil)
		req.Header.Set("Accept-Encoding", "gzip, deflate")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		if got := w.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want \"gzip\"", got)
		}
		if !strings.Contains(w.Header().Get("Vary"), "Accept-Encoding") {
			t.Errorf("Vary = %q, want Accept-Encoding", w.Header().Get("Vary"))
		}

		gr, err := gzip.NewReader(w.Body)
		if err != nil {
			t.Fatalf("gzip.NewReader failed: %v", err)
		}
		defer gr.Close()
		plain, err := io.ReadAll(gr)
		if err != nil {
			t.Fatalf("decompress failed: %v", err)
		}
		if !strings.Contains(string(plain), largeJSON["payload"]) {
			t.Errorf("decompressed body missing expected payload")
		}
	})

	t.Run("compresses chunked text crossing 512B threshold", func(t *testing.T) {
		r := newRouter()
		req := httptest.NewRequest(http.MethodGet, "/chunked-text", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if got := w.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want \"gzip\"", got)
		}
		gr, err := gzip.NewReader(w.Body)
		if err != nil {
			t.Fatalf("gzip.NewReader failed: %v", err)
		}
		defer gr.Close()
		plain, err := io.ReadAll(gr)
		if err != nil {
			t.Fatalf("decompress failed: %v", err)
		}
		if string(plain) != strings.Repeat("a", 300)+strings.Repeat("b", 300) {
			t.Errorf("unexpected decompressed content length=%d", len(plain))
		}
	})

	t.Run("skips payloads smaller than 512B", func(t *testing.T) {
		r := newRouter()
		req := httptest.NewRequest(http.MethodGet, "/small-json", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if got := w.Header().Get("Content-Encoding"); got != "" {
			t.Errorf("Content-Encoding = %q, want empty for <512B payload", got)
		}
		if !strings.Contains(w.Body.String(), `"ok":"true"`) {
			t.Errorf("unexpected body %q", w.Body.String())
		}
	})

	t.Run("skips when client does not accept gzip or disables gzip with q=0", func(t *testing.T) {
		r := newRouter()
		for _, ae := range []string{"", "br, deflate", "gzip;q=0"} {
			req := httptest.NewRequest(http.MethodGet, "/large-json", nil)
			if ae != "" {
				req.Header.Set("Accept-Encoding", ae)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if got := w.Header().Get("Content-Encoding"); got != "" {
				t.Errorf("Accept-Encoding=%q got Content-Encoding=%q, want empty", ae, got)
			}
		}
	})

	t.Run("skips binary, SSE streams, already-encoded, and 204 responses", func(t *testing.T) {
		r := newRouter()
		for _, tc := range []struct {
			path     string
			wantCode int
			wantCE   string
		}{
			{"/binary", http.StatusOK, ""},
			{"/sse", http.StatusOK, ""},
			{"/preencoded", http.StatusOK, "br"},
			{"/nocontent", http.StatusNoContent, ""},
		} {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != tc.wantCode {
				t.Errorf("%s status = %d, want %d", tc.path, w.Code, tc.wantCode)
			}
			if got := w.Header().Get("Content-Encoding"); got != tc.wantCE {
				t.Errorf("%s Content-Encoding = %q, want %q", tc.path, got, tc.wantCE)
			}
		}
	})

	t.Run("preserves outer Status and compressed Size after middleware unwinds", func(t *testing.T) {
		r := gin.New()
		var loggedStatus, loggedSize int
		r.Use(func(c *gin.Context) {
			c.Next()
			loggedStatus = c.Writer.Status()
			loggedSize = c.Writer.Size()
		})
		r.Use(gzipMiddleware())
		r.GET("/large-json", func(c *gin.Context) {
			c.JSON(http.StatusCreated, largeJSON)
		})

		req := httptest.NewRequest(http.MethodGet, "/large-json", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if loggedStatus != http.StatusCreated {
			t.Errorf("outer logged status = %d, want 201", loggedStatus)
		}
		if loggedSize <= 0 || loggedSize != w.Body.Len() {
			t.Errorf("outer logged size = %d, want compressed body len %d", loggedSize, w.Body.Len())
		}
	})
}

func TestNewHTTPServer_HardenedTimeoutsAndLimits(t *testing.T) {
	srv := newHTTPServer("8080", http.NewServeMux())
	if srv.Addr != ":8080" {
		t.Errorf("Addr = %q, want \":8080\"", srv.Addr)
	}
	if srv.ReadHeaderTimeout != 10*time.Second {
		t.Errorf("ReadHeaderTimeout = %v, want 10s", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 15*time.Second {
		t.Errorf("ReadTimeout = %v, want 15s", srv.ReadTimeout)
	}
	if srv.WriteTimeout != 30*time.Second {
		t.Errorf("WriteTimeout = %v, want 30s", srv.WriteTimeout)
	}
	if srv.IdleTimeout != 60*time.Second {
		t.Errorf("IdleTimeout = %v, want 60s", srv.IdleTimeout)
	}
	if srv.MaxHeaderBytes != 1<<20 {
		t.Errorf("MaxHeaderBytes = %d, want %d", srv.MaxHeaderBytes, 1<<20)
	}
}
