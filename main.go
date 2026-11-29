package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"raahi-backend/config"
	"raahi-backend/controllers"
	"raahi-backend/routes"
	"raahi-backend/services"
	"raahi-backend/utils"

	"github.com/getsentry/sentry-go"
	sentrygin "github.com/getsentry/sentry-go/gin"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
)

func main() {
	// Load .env file for local development (ignored in production where vars are injected by Cloud Run)
	if err := godotenv.Load(); err != nil {
		log.Println("[INFO] No .env file found — using system environment variables")
	}

	appEnv := os.Getenv("APP_ENV")
	isDev := !config.IsProductionEnv(appEnv)

	// Initialize Sentry — DSN must be set as environment variable
	sentryDsn := os.Getenv("SENTRY_DSN")
	if sentryDsn == "" {
		log.Println("[WARN] SENTRY_DSN not set — error tracking disabled")
	}
	tracesSampleRate := 0.1 // 10% sampling in production
	if isDev {
		tracesSampleRate = 1.0 // 100% in dev
	}
	err := sentry.Init(sentry.ClientOptions{
		Dsn:              sentryDsn,
		EnableTracing:    sentryDsn != "",
		TracesSampleRate: tracesSampleRate,
		Environment:      appEnv,
	})
	if err != nil {
		fmt.Printf("Sentry initialization failed: %v\n", err)
	}

	config.ConnectDB()
	if config.Database == nil {
		log.Fatal("FATAL: MongoDB database is not initialized")
	}
	utils.InitFCM()
	controllers.InitializeAuthCollection()
	controllers.InitializeRideCollection()
	controllers.InitializeUserController()
	controllers.InitializeChatCollection()
	controllers.InitializeNotificationCollection()
	controllers.InitializeReviewCollection()
	services.InitializeLocationSearch()
	if err := controllers.InitializeStorage(); err != nil {
		if !isDev {
			log.Fatalf("FATAL: Storage initialization failed in non-development environment (APP_ENV=%q): %v", appEnv, err)
		}
		log.Printf("⚠️ Storage initialization warning (dev mode): %v", err)
	}

	// Always run in release mode unless explicitly in development
	if isDev {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.Default()
	if err := configureTrustedProxies(r, os.Getenv("TRUSTED_PROXIES")); err != nil {
		log.Printf("⚠️ Failed to configure trusted proxies (failing closed): %v", err)
		_ = r.SetTrustedProxies(nil)
	}

	// SECURITY: Set request body size limit (1MB for JSON, uploads have their own 5MB limit)
	r.MaxMultipartMemory = 5 << 20 // 5 MB for file uploads

	// SECURITY: Global security headers middleware
	r.Use(func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("X-XSS-Protection", "1; mode=block")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		if !isDev {
			c.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		c.Next()
	})

	// SECURITY: Global request body size limiter (1MB for non-upload JSON endpoints, 5MB+64KB for uploads)
	r.Use(func(c *gin.Context) {
		if c.Request.URL.Path == "/api/upload" {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, (5<<20)+(64<<10))
			c.Next()
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20) // 1MB
		c.Next()
	})

	// Sentry middleware to capture panics and errors
	r.Use(sentrygin.New(sentrygin.Options{
		Repanic: true,
	}))

	// CORS — only allow known production and local dev origins
	allowedOrigins := []string{
		"http://localhost:3000",
		"https://localhost:3000",
		"http://127.0.0.1:3000",
		"https://127.0.0.1:3000",
		"http://localhost:5173",
		"https://goraahi.in",
		"https://www.goraahi.in",
		"https://raahi-web-v2.web.app",
	}
	// Allow LAN IP only during development
	if isDev {
		if lanIP := os.Getenv("DEV_LAN_ORIGIN"); lanIP != "" {
			allowedOrigins = append(allowedOrigins, lanIP)
		}
	}
	corsConfig := cors.DefaultConfig()
	corsConfig.AllowOrigins = allowedOrigins
	corsConfig.AllowCredentials = true
	corsConfig.AllowHeaders = append(corsConfig.AllowHeaders, "Authorization", "Content-Type")
	corsConfig.AllowMethods = append(corsConfig.AllowMethods, "GET", "POST", "PUT", "DELETE", "PATCH", "OPTIONS")
	// In development the webpack-dev-server proxy forwards requests to the backend
	// without an Origin header (or with Origin: null). gin-cors rejects these as 403.
	// We allow no-origin requests locally so proxied API calls work correctly.
	// In production this flag is false so the origin whitelist is strictly enforced.
	corsConfig.AllowBrowserExtensions = isDev
	r.Use(cors.New(corsConfig))
	r.Use(gzipMiddleware())

	// SECURITY: Serve uploads with security headers and no directory listing.
	// In non-development environments (e.g. production Cloud Run), local ./uploads
	// disk serving is disabled because all uploads live in Cloud Storage.
	// Images are served inline so they can be rendered by browser <img> tags and
	// the React Native Web <Image> component. Non-image files (PDFs etc.) are
	// served as attachments to prevent inline script execution.
	r.GET("/uploads/:filename", func(c *gin.Context) {
		if !isDev {
			c.JSON(http.StatusNotFound, gin.H{"error": "Local disk file serving is disabled in production"})
			return
		}
		filename := c.Param("filename")
		// Prevent path traversal (including Windows backslashes)
		if filename == "" || filename[0] == '.' || len(filename) > 255 || filename != filepath.Base(filename) || strings.ContainsAny(filename, "/\\") {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid filename"})
			return
		}
		ext := strings.ToLower(filepath.Ext(filename))
		imageExts := map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true}
		if imageExts[ext] {
			// Inline disposition lets the browser render the image directly
			// (required for the admin Document Preview modal).
			c.Header("Content-Disposition", "inline; filename=\""+filename+"\"")
		} else {
			// PDFs and other files: force download to prevent XSS via inline execution.
			c.Header("Content-Disposition", "attachment; filename=\""+filename+"\"")
		}
		c.Header("X-Content-Type-Options", "nosniff")
		c.File("./uploads/" + filename)
	})

	routes.RegisterRoutes(r)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	srv := newHTTPServer(port, r)

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("Server listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Server listen error: %v", err)
		}
	}()

	<-sigCtx.Done()
	log.Println("Shutdown signal received — shutting down gracefully...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP server forced to shutdown: %v", err)
	}

	utils.ShutdownBackgroundTasks(shutdownCtx)

	if config.DB != nil {
		disconnectCtx, cancelDisconnect := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelDisconnect()
		if err := config.DB.Disconnect(disconnectCtx); err != nil {
			log.Printf("MongoDB disconnect error: %v", err)
		}
	}

	if err := controllers.CloseStorage(); err != nil {
		log.Printf("GCS storage close error: %v", err)
	}

	sentry.Flush(5 * time.Second)
	log.Println("Server exited cleanly")
}

func newHTTPServer(port string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1 MiB
	}
}

var defaultCloudRunTrustedProxies = []string{
	"127.0.0.0/8",
	"::1/128",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"100.64.0.0/10",
	"169.254.0.0/16",
	"130.211.0.0/22",
	"35.191.0.0/16",
	"fc00::/7",
	"fe80::/10",
}

// parseTrustedProxies resolves TRUSTED_PROXIES into an explicit CIDR/IP allowlist.
// Empty input defaults to Cloud Run GFE/VPC internal hops; "none"/"off"/"false"/"disabled"
// or an all-invalid custom value fails closed to trusting no proxy headers.
func parseTrustedProxies(rawEnv string) ([]string, bool) {
	trimmed := strings.TrimSpace(rawEnv)
	if trimmed == "" {
		proxies := make([]string, len(defaultCloudRunTrustedProxies))
		copy(proxies, defaultCloudRunTrustedProxies)
		return proxies, false
	}
	switch strings.ToLower(trimmed) {
	case "none", "off", "false", "disabled":
		return nil, true
	}

	parts := strings.Split(trimmed, ",")
	valid := make([]string, 0, len(parts))
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if net.ParseIP(entry) != nil {
			valid = append(valid, entry)
			continue
		}
		if _, _, err := net.ParseCIDR(entry); err == nil {
			valid = append(valid, entry)
			continue
		}
		log.Printf("⚠️ Ignoring invalid TRUSTED_PROXIES entry %q", entry)
	}
	if len(valid) == 0 {
		log.Printf("⚠️ TRUSTED_PROXIES=%q contained no valid IP/CIDR; failing closed to direct RemoteAddr", trimmed)
		return nil, true
	}
	return valid, false
}

func configureTrustedProxies(r *gin.Engine, rawEnv string) error {
	proxies, disabled := parseTrustedProxies(rawEnv)
	if disabled {
		return r.SetTrustedProxies(nil)
	}
	// Restrict forwarded IP resolution to X-Forwarded-For so fallback headers like
	// X-Real-Ip cannot override Cloud Run GFE's rightmost trusted proxy chain.
	r.RemoteIPHeaders = []string{"X-Forwarded-For"}
	return r.SetTrustedProxies(proxies)
}

const gzipMinBytes = 512

var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

func acceptsGzip(acceptEncoding string) bool {
	if acceptEncoding == "" {
		return false
	}
	for _, part := range strings.Split(acceptEncoding, ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		if part == "" {
			continue
		}
		name := part
		allowed := true
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			name = strings.TrimSpace(part[:semi])
			for _, param := range strings.Split(part[semi+1:], ";") {
				param = strings.TrimSpace(param)
				if strings.HasPrefix(param, "q=") {
					if q, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64); err == nil && q <= 0 {
						allowed = false
					}
				}
			}
		}
		if (name == "gzip" || name == "x-gzip") && allowed {
			return true
		}
	}
	return false
}

func isCompressibleContentType(contentType string) bool {
	mediaType := strings.TrimSpace(strings.ToLower(strings.SplitN(contentType, ";", 2)[0]))
	if mediaType == "" || mediaType == "text/event-stream" {
		return false
	}
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/json",
		"application/problem+json",
		"application/javascript",
		"application/ecmascript",
		"application/xml",
		"application/xhtml+xml",
		"image/svg+xml":
		return true
	}
	return strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
}

func addVaryHeader(h http.Header, token string) {
	for _, existing := range h.Values("Vary") {
		for _, item := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(item), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}

type gzipResponseWriter struct {
	gin.ResponseWriter
	buf        []byte
	gz         *gzip.Writer
	decided    bool
	compressed bool
	status     int
}

func newGzipResponseWriter(w gin.ResponseWriter) *gzipResponseWriter {
	return &gzipResponseWriter{
		ResponseWriter: w,
		status:         http.StatusOK,
	}
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if code > 0 && w.status != code {
		if w.Written() {
			return
		}
		w.status = code
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *gzipResponseWriter) Status() int {
	if w.status != 0 {
		return w.status
	}
	return w.ResponseWriter.Status()
}

func (w *gzipResponseWriter) Written() bool {
	return len(w.buf) > 0 || w.ResponseWriter.Written()
}

func (w *gzipResponseWriter) Size() int {
	if !w.decided && len(w.buf) > 0 {
		return len(w.buf)
	}
	return w.ResponseWriter.Size()
}

func (w *gzipResponseWriter) WriteHeaderNow() {
	if !w.decided {
		_ = w.commitUncompressed()
	}
	w.ResponseWriter.WriteHeaderNow()
}

func (w *gzipResponseWriter) Flush() {
	if !w.decided {
		_ = w.commitUncompressed()
	} else if w.compressed && w.gz != nil {
		_ = w.gz.Flush()
	}
	w.ResponseWriter.Flush()
}

func (w *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if !w.decided {
		_ = w.commitUncompressed()
	}
	return w.ResponseWriter.Hijack()
}

func (w *gzipResponseWriter) commitUncompressed() error {
	w.decided = true
	w.compressed = false
	if len(w.buf) == 0 {
		return nil
	}
	buf := w.buf
	w.buf = nil
	_, err := w.ResponseWriter.Write(buf)
	return err
}

func (w *gzipResponseWriter) shouldBypassCompression() bool {
	if w.status == http.StatusNoContent || w.status == http.StatusNotModified || (w.status >= 100 && w.status < 200) {
		return true
	}
	if w.Header().Get("Content-Encoding") != "" {
		return true
	}
	if ct := w.Header().Get("Content-Type"); ct != "" && !isCompressibleContentType(ct) {
		return true
	}
	if clRaw := w.Header().Get("Content-Length"); clRaw != "" {
		if cl, err := strconv.ParseInt(strings.TrimSpace(clRaw), 10, 64); err == nil && cl < gzipMinBytes {
			return true
		}
	}
	return false
}

func (w *gzipResponseWriter) startGzip() {
	w.decided = true
	w.compressed = true
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Encoding", "gzip")
	addVaryHeader(w.Header(), "Accept-Encoding")
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(w.ResponseWriter)
	w.gz = gz
}

func (w *gzipResponseWriter) Write(data []byte) (int, error) {
	if w.decided {
		if w.compressed {
			return w.gz.Write(data)
		}
		return w.ResponseWriter.Write(data)
	}

	if w.shouldBypassCompression() {
		if err := w.commitUncompressed(); err != nil {
			return 0, err
		}
		return w.ResponseWriter.Write(data)
	}

	if len(w.buf)+len(data) < gzipMinBytes {
		w.buf = append(w.buf, data...)
		return len(data), nil
	}

	ct := w.Header().Get("Content-Type")
	if ct == "" {
		sample := make([]byte, 0, gzipMinBytes)
		sample = append(sample, w.buf...)
		need := gzipMinBytes - len(sample)
		if need > len(data) {
			need = len(data)
		}
		sample = append(sample, data[:need]...)
		ct = http.DetectContentType(sample)
	}
	if !isCompressibleContentType(ct) {
		if err := w.commitUncompressed(); err != nil {
			return 0, err
		}
		return w.ResponseWriter.Write(data)
	}

	w.startGzip()
	if len(w.buf) > 0 {
		buf := w.buf
		w.buf = nil
		if _, err := w.gz.Write(buf); err != nil {
			return 0, err
		}
	}
	return w.gz.Write(data)
}

func (w *gzipResponseWriter) WriteString(s string) (int, error) {
	if w.decided && !w.compressed {
		return w.ResponseWriter.WriteString(s)
	}
	return w.Write([]byte(s))
}

func (w *gzipResponseWriter) finalize() {
	if w.decided {
		if w.compressed && w.gz != nil {
			_ = w.gz.Close()
			w.gz.Reset(io.Discard)
			gzipWriterPool.Put(w.gz)
			w.gz = nil
		}
		return
	}
	_ = w.commitUncompressed()
}

func gzipMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodHead ||
			strings.EqualFold(c.GetHeader("Connection"), "upgrade") ||
			c.GetHeader("Upgrade") != "" ||
			!acceptsGzip(c.GetHeader("Accept-Encoding")) {
			c.Next()
			return
		}

		origWriter := c.Writer
		gzWriter := newGzipResponseWriter(origWriter)
		c.Writer = gzWriter
		defer func() {
			gzWriter.finalize()
			c.Writer = origWriter
		}()
		c.Next()
	}
}
