package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"raahi-backend/models"
)

// ExternalLocationRecord represents a place resolved from an external geocoding provider
// (e.g. Nominatim) that can be written through to search indexes asynchronously.
type ExternalLocationRecord struct {
	PlaceID     string
	Name        string
	DisplayName string
	PlaceType   string
	Lat         float64
	Lon         float64
	Source      string
}

var (
	locationSyncHookMu sync.RWMutex
	locationSyncHook   func(context.Context, []ExternalLocationRecord)
)

// RegisterLocationSyncHook registers a callback invoked asynchronously when external
// geocoding or location search discovers fresh places.
func RegisterLocationSyncHook(fn func(context.Context, []ExternalLocationRecord)) {
	locationSyncHookMu.Lock()
	locationSyncHook = fn
	locationSyncHookMu.Unlock()
}

func notifyLocationSyncHook(records []ExternalLocationRecord) {
	if len(records) == 0 {
		return
	}
	locationSyncHookMu.RLock()
	hook := locationSyncHook
	locationSyncHookMu.RUnlock()
	if hook == nil {
		return
	}
	copied := append([]ExternalLocationRecord(nil), records...)
	SubmitBackgroundTask(func(bgCtx context.Context) {
		ctx, cancel := context.WithTimeout(bgCtx, 5*time.Second)
		defer cancel()
		hook(ctx, copied)
	})
}

var (
	nominatimBaseURL = "https://nominatim.openstreetmap.org"
	osrmBaseURL      = "http://router.project-osrm.org"
)

type osrmRouteResult struct {
	Coords    [][2]float64 `json:"coords"`
	DistanceM float64      `json:"distanceM"`
}

// CacheGeocode allows external controllers to seed the bounded L1 geocode cache.
func CacheGeocode(location string, lat, lon float64) {
	cleanLoc := strings.ToLower(strings.TrimSpace(location))
	if cleanLoc == "" {
		return
	}
	geoL1Cache.Set("geocode:"+cleanLoc, [2]float64{lat, lon}, geocodeL1TTL, geoNow())
}

// HaversineKm calculates the distance between two points in kilometers.
func HaversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const R = 6371.0 // Earth's radius in km
	dLat := (lat2 - lat1) * (math.Pi / 180.0)
	dLon := (lon2 - lon1) * (math.Pi / 180.0)
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*(math.Pi/180.0))*math.Cos(lat2*(math.Pi/180.0))*
			math.Sin(dLon/2)*math.Sin(dLon/2)
	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
	return R * c
}

// GetRouteFromOSRM fetches road geometry coordinates from OSRM.
func GetRouteFromOSRM(startLat, startLon, endLat, endLon float64) ([][2]float64, float64, error) {
	return GetRouteFromOSRMContext(context.Background(), startLat, startLon, endLat, endLon)
}

// GetRouteFromOSRMContext fetches road geometry coordinates from OSRM using
// L1/L2 caching, singleflight deduplication, and pooled HTTP transport.
func GetRouteFromOSRMContext(ctx context.Context, startLat, startLon, endLat, endLon float64) ([][2]float64, float64, error) {
	cacheKey := fmt.Sprintf("osrm:%.4f,%.4f:%.4f,%.4f", startLat, startLon, endLat, endLon)

	res, err := fetchWithGeoCache(
		ctx,
		cacheKey,
		geoL1Cache,
		osrmL1TTL,
		osrmL2TTL,
		6*time.Second,
		func(fetchCtx context.Context) (osrmRouteResult, error) {
			return fetchOSRMRouteUncached(fetchCtx, startLat, startLon, endLat, endLon)
		},
	)
	if err != nil {
		return nil, 0, err
	}
	copied := make([][2]float64, len(res.Coords))
	copy(copied, res.Coords)
	return copied, res.DistanceM, nil
}

func fetchOSRMRouteUncached(ctx context.Context, startLat, startLon, endLat, endLon float64) (osrmRouteResult, error) {
	osrmURL := fmt.Sprintf("%s/route/v1/driving/%.6f,%.6f;%.6f,%.6f?overview=full&geometries=polyline",
		strings.TrimRight(osrmBaseURL, "/"), startLon, startLat, endLon, endLat)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, osrmURL, nil)
	if err != nil {
		return osrmRouteResult{}, err
	}
	req.Header.Set("User-Agent", "RaahiApp/1.0 (contact@raahi.com)")

	resp, err := getExternalHTTPClient(4 * time.Second).Do(req)
	if err != nil {
		return osrmRouteResult{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return osrmRouteResult{}, fmt.Errorf("OSRM status %d", resp.StatusCode)
	}

	var result struct {
		Routes []struct {
			Geometry string  `json:"geometry"`
			Distance float64 `json:"distance"` // in meters
		} `json:"routes"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&result); err != nil {
		return osrmRouteResult{}, err
	}

	if len(result.Routes) == 0 {
		return osrmRouteResult{}, fmt.Errorf("no route found")
	}

	coords := decodePolyline(result.Routes[0].Geometry)
	return osrmRouteResult{
		Coords:    coords,
		DistanceM: result.Routes[0].Distance,
	}, nil
}

func decodePolyline(encoded string) [][2]float64 {
	var coords [][2]float64
	var index, lat, lon int

	for index < len(encoded) {
		var b, shift, result int
		incomplete := false
		for {
			if index >= len(encoded) {
				incomplete = true
				break
			}
			b = int(encoded[index]) - 63
			index++
			result |= (b & 0x1f) << shift
			shift += 5
			if b < 0x20 {
				break
			}
		}
		if incomplete {
			break
		}
		if result&1 != 0 {
			lat += ^(result >> 1)
		} else {
			lat += result >> 1
		}

		shift, result = 0, 0
		for {
			if index >= len(encoded) {
				incomplete = true
				break
			}
			b = int(encoded[index]) - 63
			index++
			result |= (b & 0x1f) << shift
			shift += 5
			if b < 0x20 {
				break
			}
		}
		if incomplete {
			break
		}
		if result&1 != 0 {
			lon += ^(result >> 1)
		} else {
			lon += result >> 1
		}

		coords = append(coords, [2]float64{float64(lat) / 1e5, float64(lon) / 1e5})
	}
	return coords
}

// ReverseGeocode turns lat/lon into a location name using Nominatim (OSM).
func ReverseGeocode(lat, lon float64) (string, error) {
	return ReverseGeocodeContext(context.Background(), lat, lon)
}

// ReverseGeocodeContext resolves lat/lon to a stop name using quantized (~11m)
// 4-decimal L1/L2 caching and singleflight deduplication.
func ReverseGeocodeContext(ctx context.Context, lat, lon float64) (string, error) {
	cacheKey := fmt.Sprintf("revgeo:%.4f,%.4f", lat, lon)
	return fetchWithGeoCache(
		ctx,
		cacheKey,
		geoL1Cache,
		revGeoL1TTL,
		revGeoL2TTL,
		6*time.Second,
		func(fetchCtx context.Context) (string, error) {
			return fetchReverseGeocodeUncached(fetchCtx, lat, lon)
		},
	)
}

func fetchReverseGeocodeUncached(ctx context.Context, lat, lon float64) (string, error) {
	nominatimURL := fmt.Sprintf("%s/reverse?format=json&lat=%.6f&lon=%.6f&zoom=14&addressdetails=1",
		strings.TrimRight(nominatimBaseURL, "/"), lat, lon)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nominatimURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "RaahiApp/1.0 (contact@raahi.com)")

	resp, err := getExternalHTTPClient(5 * time.Second).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("nominatim reverse status %d", resp.StatusCode)
	}

	var result struct {
		DisplayName string `json:"display_name"`
		Address     struct {
			Village string `json:"village"`
			Town    string `json:"town"`
			City    string `json:"city"`
			Suburb  string `json:"suburb"`
			State   string `json:"state"`
		} `json:"address"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return "", err
	}

	if result.Address.Village != "" {
		notifyLocationSyncHook([]ExternalLocationRecord{{
			Name:        result.Address.Village,
			DisplayName: result.DisplayName,
			PlaceType:   "village",
			Lat:         lat,
			Lon:         lon,
			Source:      "nominatim_reverse",
		}})
		return result.Address.Village, nil
	}
	if result.Address.Town != "" {
		notifyLocationSyncHook([]ExternalLocationRecord{{
			Name:        result.Address.Town,
			DisplayName: result.DisplayName,
			PlaceType:   "town",
			Lat:         lat,
			Lon:         lon,
			Source:      "nominatim_reverse",
		}})
		return result.Address.Town, nil
	}
	if result.Address.City != "" {
		notifyLocationSyncHook([]ExternalLocationRecord{{
			Name:        result.Address.City,
			DisplayName: result.DisplayName,
			PlaceType:   "city",
			Lat:         lat,
			Lon:         lon,
			Source:      "nominatim_reverse",
		}})
		return result.Address.City, nil
	}
	if result.Address.Suburb != "" {
		notifyLocationSyncHook([]ExternalLocationRecord{{
			Name:        result.Address.Suburb,
			DisplayName: result.DisplayName,
			PlaceType:   "suburb",
			Lat:         lat,
			Lon:         lon,
			Source:      "nominatim_reverse",
		}})
		return result.Address.Suburb, nil
	}

	parts := strings.Split(result.DisplayName, ",")
	if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
		name := strings.TrimSpace(parts[0])
		notifyLocationSyncHook([]ExternalLocationRecord{{
			Name:        name,
			DisplayName: result.DisplayName,
			PlaceType:   "place",
			Lat:         lat,
			Lon:         lon,
			Source:      "nominatim_reverse",
		}})
		return name, nil
	}

	return "Unknown Stop", nil
}

// Geocode turns a location name into lat/lon using Nominatim (OSM).
func Geocode(location string) (float64, float64, error) {
	return GeocodeContext(context.Background(), location)
}

// GeocodeContext resolves a location string to coordinates using bounded L1/L2 caching
// and singleflight deduplication.
func GeocodeContext(ctx context.Context, location string) (float64, float64, error) {
	cleanLoc := strings.ToLower(strings.TrimSpace(location))
	if cleanLoc == "" {
		return 0, 0, fmt.Errorf("empty location")
	}

	// Hardcoded fix for common local villages missing in OSM/Nominatim
	knownLocations := map[string][2]float64{
		"reema": {29.833, 79.800},
		"rima":  {29.833, 79.800},
	}
	if coords, ok := knownLocations[cleanLoc]; ok {
		return coords[0], coords[1], nil
	}

	coords, err := fetchWithGeoCache(
		ctx,
		"geocode:"+cleanLoc,
		geoL1Cache,
		geocodeL1TTL,
		geocodeL2TTL,
		8*time.Second,
		func(fetchCtx context.Context) ([2]float64, error) {
			lat, lon, gErr := fetchGeocodeUncached(fetchCtx, location, 0)
			if gErr != nil {
				return [2]float64{}, gErr
			}
			return [2]float64{lat, lon}, nil
		},
	)
	if err != nil {
		return 0, 0, err
	}
	return coords[0], coords[1], nil
}

func fetchGeocodeUncached(ctx context.Context, location string, depth int) (float64, float64, error) {
	if depth > 2 {
		return 0, 0, fmt.Errorf("location not found: %s", location)
	}

	query := location
	if !strings.Contains(strings.ToLower(location), "india") {
		query = location + ", Uttarakhand, India"
	}

	nominatimURL := fmt.Sprintf("%s/search?format=json&q=%s&limit=5",
		strings.TrimRight(nominatimBaseURL, "/"), url.QueryEscape(query))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nominatimURL, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("User-Agent", "RaahiApp/1.0 (contact@raahi.com)")

	resp, err := getExternalHTTPClient(3 * time.Second).Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, 0, fmt.Errorf("nominatim geocode status %d", resp.StatusCode)
	}

	var results []struct {
		Lat         string `json:"lat"`
		Lon         string `json:"lon"`
		DisplayName string `json:"display_name"`
		Type        string `json:"type"`
		Class       string `json:"class"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&results); err != nil {
		return 0, 0, err
	}

	if len(results) == 0 {
		if !strings.Contains(query, "India") {
			return fetchGeocodeUncached(ctx, location+", India", depth+1)
		}
		return 0, 0, fmt.Errorf("location not found: %s", location)
	}

	priorityTypes := map[string]bool{
		"town":    true,
		"city":    true,
		"village": true,
		"suburb":  true,
		"hamlet":  true,
	}

	bestMatchIdx := -1
	for i, res := range results {
		if priorityTypes[res.Type] {
			bestMatchIdx = i
			break
		}
	}

	if bestMatchIdx == -1 && !strings.Contains(strings.ToLower(location), " town") && depth == 0 {
		log.Printf("No town/city found for '%s', retrying with ' town' suffix...", location)
		if lat, lon, err := fetchGeocodeUncached(ctx, location+" town", depth+1); err == nil {
			return lat, lon, nil
		}
	}

	if bestMatchIdx == -1 {
		bestMatchIdx = 0
		for i, res := range results {
			if res.Type != "administrative" && res.Type != "state" {
				bestMatchIdx = i
				break
			}
		}
	}

	var lat, lon float64
	if n, scanErr := fmt.Sscanf(results[bestMatchIdx].Lat, "%f", &lat); scanErr != nil || n != 1 {
		return 0, 0, fmt.Errorf("invalid latitude from geocoder: %q", results[bestMatchIdx].Lat)
	}
	if n, scanErr := fmt.Sscanf(results[bestMatchIdx].Lon, "%f", &lon); scanErr != nil || n != 1 {
		return 0, 0, fmt.Errorf("invalid longitude from geocoder: %q", results[bestMatchIdx].Lon)
	}

	best := results[bestMatchIdx]
	primaryName := strings.TrimSpace(strings.Split(best.DisplayName, ",")[0])
	if primaryName == "" {
		primaryName = strings.TrimSpace(location)
	}
	notifyLocationSyncHook([]ExternalLocationRecord{{
		Name:        primaryName,
		DisplayName: best.DisplayName,
		PlaceType:   best.Type,
		Lat:         lat,
		Lon:         lon,
		Source:      "nominatim_geocode",
	}})

	return lat, lon, nil
}

// SearchLocationsContext queries Nominatim location search with L1/L2 caching
// and singleflight coalescing, seeding Geocode L1 entries from the results.
func SearchLocationsContext(ctx context.Context, query string) ([]map[string]interface{}, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return []map[string]interface{}{}, nil
	}
	cacheKey := "search:" + strings.ToLower(trimmed)

	results, err := fetchWithGeoCache(
		ctx,
		cacheKey,
		geoL1Cache,
		searchL1TTL,
		searchL2TTL,
		5*time.Second,
		func(fetchCtx context.Context) ([]map[string]interface{}, error) {
			return fetchSearchLocationsUncached(fetchCtx, trimmed)
		},
	)
	if err != nil {
		return nil, err
	}

	copied := make([]map[string]interface{}, len(results))
	copy(copied, results)
	return copied, nil
}

func fetchSearchLocationsUncached(ctx context.Context, query string) ([]map[string]interface{}, error) {
	searchURL := strings.TrimRight(nominatimBaseURL, "/") + "/search?format=json&limit=8&q=" + url.QueryEscape(query)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "RaahiApp/1.0 (contact@raahi.com)")

	resp, err := getExternalHTTPClient(4 * time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("nominatim search status %d", resp.StatusCode)
	}

	var results []map[string]interface{}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&results); err != nil {
		return nil, err
	}
	if results == nil {
		results = []map[string]interface{}{}
	}

	var syncRecords []ExternalLocationRecord
	for _, res := range results {
		latStr, okLat := res["lat"].(string)
		lonStr, okLon := res["lon"].(string)
		displayStr, okDisp := res["display_name"].(string)
		if okLat && okLon && okDisp {
			var lat, lon float64
			if parsedLat, errLat := strconv.ParseFloat(strings.TrimSpace(latStr), 64); errLat == nil {
				if parsedLon, errLon := strconv.ParseFloat(strings.TrimSpace(lonStr), 64); errLon == nil {
					lat, lon = parsedLat, parsedLon
					CacheGeocode(displayStr, lat, lon)
					parts := strings.Split(displayStr, ",")
					primaryName := strings.TrimSpace(displayStr)
					if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
						primaryName = strings.TrimSpace(parts[0])
						CacheGeocode(primaryName, lat, lon)
					}
					placeType, _ := res["type"].(string)
					placeID := ""
					if rawID, hasID := res["place_id"]; hasID && rawID != nil {
						placeID = fmt.Sprintf("%v", rawID)
					}
					syncRecords = append(syncRecords, ExternalLocationRecord{
						PlaceID:     placeID,
						Name:        primaryName,
						DisplayName: displayStr,
						PlaceType:   placeType,
						Lat:         lat,
						Lon:         lon,
						Source:      "nominatim",
					})
				}
			}
		}
	}
	notifyLocationSyncHook(syncRecords)

	return results, nil
}

// DiscoverIntermediateStops finds villages and towns along a road path.
func DiscoverIntermediateStops(startLat, startLon, endLat, endLon float64, sampleIntervalKm float64) ([]models.StopInfo, [][2]float64, float64, error) {
	return DiscoverIntermediateStopsContext(context.Background(), startLat, startLon, endLat, endLon, sampleIntervalKm)
}

// DiscoverIntermediateStopsContext fetches OSRM geometry and then runs Overpass village
// discovery plus start/end reverse geocoding in parallel within ctx.
func DiscoverIntermediateStopsContext(ctx context.Context, startLat, startLon, endLat, endLon float64, sampleIntervalKm float64) ([]models.StopInfo, [][2]float64, float64, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// 1. Get route geometry from OSRM
	routeCoords, totalDistM, err := GetRouteFromOSRMContext(ctx, startLat, startLon, endLat, endLon)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("OSRM route error: %w", err)
	}

	if len(routeCoords) < 2 {
		return nil, routeCoords, totalDistM, fmt.Errorf("route too short")
	}

	// 2. Parallelize Overpass discovery + start/end reverse geocoding
	var (
		rawVillages       []Landmark
		villagesErr       error
		startName, endName string
		startErr, endErr   error
		wg                sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		rawVillages, villagesErr = GetVillagesAlongRouteContext(ctx, routeCoords)
	}()
	go func() {
		defer wg.Done()
		startName, startErr = ReverseGeocodeContext(ctx, startLat, startLon)
	}()
	go func() {
		defer wg.Done()
		endName, endErr = ReverseGeocodeContext(ctx, endLat, endLon)
	}()
	wg.Wait()

	if villagesErr != nil {
		log.Printf("Holistic Overpass discovery failed: %v. Falling back to start/end only.", villagesErr)
	}
	if startErr != nil {
		log.Printf("⚠️ ReverseGeocode start failed: %v", startErr)
	}
	if endErr != nil {
		log.Printf("⚠️ ReverseGeocode end failed: %v", endErr)
	}

	// 3. Convert to StopInfo and sort by true distance along the polyline
	var stops []models.StopInfo

	polyDistances := make([]float64, len(routeCoords))
	totalPolyM := 0.0
	for i := 1; i < len(routeCoords); i++ {
		totalPolyM += HaversineKm(routeCoords[i-1][0], routeCoords[i-1][1], routeCoords[i][0], routeCoords[i][1]) * 1000
		polyDistances[i] = totalPolyM
	}

	if strings.TrimSpace(startName) == "" {
		startName = "Origin"
	}
	stops = append(stops, models.StopInfo{Name: startName, DistanceM: 0, Lat: startLat, Lon: startLon})

	seenNames := make(map[string]bool)
	seenNames[strings.ToLower(strings.TrimSpace(startName))] = true

	for _, v := range rawVillages {
		minDistToPoly := 1500.0
		bestDistOnPoly := -1.0

		for i, coord := range routeCoords {
			d := HaversineKm(v.Lat, v.Lon, coord[0], coord[1]) * 1000
			if d < minDistToPoly {
				minDistToPoly = d
				bestDistOnPoly = polyDistances[i]
			}
		}

		if bestDistOnPoly < 0 {
			continue
		}

		if bestDistOnPoly < 500 || (totalDistM-bestDistOnPoly) < 500 {
			continue
		}

		normName := strings.ToLower(strings.TrimSpace(v.Name))
		if seenNames[normName] {
			continue
		}
		seenNames[normName] = true

		stops = append(stops, models.StopInfo{
			Name:      v.Name,
			DistanceM: bestDistOnPoly,
			Lat:       v.Lat,
			Lon:       v.Lon,
		})
	}

	if strings.TrimSpace(endName) == "" {
		endName = "Destination"
	}
	normEndName := strings.ToLower(strings.TrimSpace(endName))
	if !seenNames[normEndName] {
		stops = append(stops, models.StopInfo{Name: endName, DistanceM: totalDistM, Lat: endLat, Lon: endLon})
	}

	// 4. Sequence sort by DistanceM
	sort.Slice(stops, func(i, j int) bool {
		return stops[i].DistanceM < stops[j].DistanceM
	})

	return stops, routeCoords, totalDistM, nil
}

func FuzzyMatch(s1, s2 string) bool {
	s1 = strings.ToLower(strings.TrimSpace(s1))
	s2 = strings.ToLower(strings.TrimSpace(s2))
	if s1 == "" || s2 == "" {
		return false
	}
	return strings.Contains(s1, s2) || strings.Contains(s2, s1)
}

// MatchStopInRoute checks if a search term matches any stop in the route.
func MatchStopInRoute(stops []models.StopInfo, searchTerm string) (int, models.StopInfo) {
	searchLower := strings.TrimSpace(strings.ToLower(searchTerm))
	if searchLower == "" {
		return -1, models.StopInfo{}
	}

	for i, stop := range stops {
		if strings.TrimSpace(strings.ToLower(stop.Name)) == searchLower {
			return i, stop
		}
	}

	for i, stop := range stops {
		if FuzzyMatch(stop.Name, searchLower) {
			return i, stop
		}
	}

	return -1, models.StopInfo{}
}

// CalculateSegmentPrice computes a proportional price for a segment of a route.
func CalculateSegmentPrice(totalPrice, totalDistM, pickupDistM, dropoffDistM float64) float64 {
	if totalDistM <= 0 {
		return totalPrice
	}
	segmentDist := math.Abs(dropoffDistM - pickupDistM)
	ratio := segmentDist / totalDistM
	price := totalPrice * ratio
	return math.Round(price/5) * 5
}
