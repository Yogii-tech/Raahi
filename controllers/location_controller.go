package controllers

import (
	"context"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"raahi-backend/services"
	"raahi-backend/utils"

	"github.com/gin-gonic/gin"
)

func isValidGeoCoordinate(lat, lon float64) bool {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || math.IsNaN(lon) || math.IsInf(lon, 0) {
		return false
	}
	return lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
}

func normalizeSearchField(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pickup":
		return "pickup"
	case "dropoff", "drop":
		return "dropoff"
	case "landmark", "landmarks":
		return "landmark"
	default:
		return ""
	}
}

func normalizeSearchRole(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "driver":
		return "driver"
	case "passenger", "rider":
		return "passenger"
	case "parceller", "sender":
		return "parceller"
	case "user":
		return "user"
	default:
		return ""
	}
}

func parseLocationSearchLimit(raw string) int {
	const (
		defaultLimit = 8
		maxLimit     = 20
	)
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultLimit
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil {
		return defaultLimit
	}
	if parsed < 1 {
		return 1
	}
	if parsed > maxLimit {
		return maxLimit
	}
	return parsed
}

func parseOptionalGeoBias(c *gin.Context) (lat, lng float64, hasGeo bool, errMsg string) {
	latStr := strings.TrimSpace(c.Query("lat"))
	lngStr := strings.TrimSpace(c.Query("lng"))
	if lngStr == "" {
		lngStr = strings.TrimSpace(c.Query("lon"))
	}
	if latStr == "" && lngStr == "" {
		return 0, 0, false, ""
	}
	if latStr == "" || lngStr == "" {
		return 0, 0, false, "Both lat and lng parameters are required together"
	}

	parsedLat, errLat := strconv.ParseFloat(latStr, 64)
	parsedLng, errLng := strconv.ParseFloat(lngStr, 64)
	if errLat != nil || errLng != nil || !isValidGeoCoordinate(parsedLat, parsedLng) {
		return 0, 0, false, "Invalid lat/lng parameters"
	}
	return parsedLat, parsedLng, true, ""
}

func GetNearbyLandmarks(c *gin.Context) {
	latStr := c.Query("lat")
	lonStr := c.Query("lon")

	lat, errLat := strconv.ParseFloat(latStr, 64)
	lon, errLon := strconv.ParseFloat(lonStr, 64)

	if errLat != nil || errLon != nil || !isValidGeoCoordinate(lat, lon) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid or missing lat/lon parameters"})
		return
	}

	landmarks, err := utils.GetNearbyLandmarksContext(c.Request.Context(), lat, lon)
	if err != nil {
		log.Printf("❌ Failed to fetch landmarks from Overpass: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to fetch nearby landmarks"})
		return
	}

	if landmarks == nil {
		landmarks = []utils.Landmark{} // ensure array is never null in JSON
	}

	c.JSON(http.StatusOK, landmarks)
}

func SearchLocations(c *gin.Context) {
	query := strings.TrimSpace(c.Query("q"))
	if query == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Query parameter 'q' is required"})
		return
	}

	// SECURITY: Limit query length to prevent abuse
	if len(query) > 200 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Search query too long"})
		return
	}

	lat, lng, hasGeo, geoErr := parseOptionalGeoBias(c)
	if geoErr != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": geoErr})
		return
	}

	req := services.LocationSearchRequest{
		Query:  query,
		Field:  normalizeSearchField(c.Query("field")),
		Role:   normalizeSearchRole(c.Query("role")),
		Lat:    lat,
		Lng:    lng,
		HasGeo: hasGeo,
		Limit:  parseLocationSearchLimit(c.Query("limit")),
	}

	svc := services.GetLocationSearchService()
	resp, err := svc.Search(c.Request.Context(), req)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Location search service unavailable"})
		return
	}
	if resp.Results == nil {
		resp.Results = []services.LocationSearchResult{}
	}

	if strings.EqualFold(strings.TrimSpace(c.Query("format")), "legacy") {
		c.JSON(http.StatusOK, resp.Results)
		return
	}

	c.JSON(http.StatusOK, resp)
}

// AdminReindexLocations triggers an on-demand MongoDB-to-Elasticsearch/catalog backfill.
func AdminReindexLocations(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
	defer cancel()

	stats, err := services.GetLocationSearchService().BackfillFromMongo(ctx)
	if err != nil {
		log.Printf("❌ AdminReindexLocations failed: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to reindex locations"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message": "Location index synchronized",
		"stats":   stats,
	})
}
