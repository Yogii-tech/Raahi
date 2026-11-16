package controllers

import (
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"

	"raahi-backend/utils"

	"github.com/gin-gonic/gin"
)

func isValidGeoCoordinate(lat, lon float64) bool {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || math.IsNaN(lon) || math.IsInf(lon, 0) {
		return false
	}
	return lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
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

	results, err := utils.SearchLocationsContext(c.Request.Context(), query)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Geocoding service unavailable"})
		return
	}

	if results == nil {
		results = []map[string]interface{}{}
	}
	c.JSON(http.StatusOK, results)
}
