package utils

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var overpassAPIURL = "https://overpass-api.de/api/interpreter"

type Landmark struct {
	Name      string  `json:"name"`
	Type      string  `json:"type"`
	Lat       float64 `json:"lat"`
	Lon       float64 `json:"lon"`
	DistanceM float64 `json:"distanceM"`
}

type OverpassResponse struct {
	Elements []struct {
		Type   string  `json:"type"`
		Id     int64   `json:"id"`
		Lat    float64 `json:"lat"`
		Lon    float64 `json:"lon"`
		Center struct {
			Lat float64 `json:"lat"`
			Lon float64 `json:"lon"`
		} `json:"center"`
		Tags map[string]string `json:"tags"`
	} `json:"elements"`
}

func GetNearbyLandmarks(lat, lon float64) ([]Landmark, error) {
	return GetNearbyLandmarksContext(context.Background(), lat, lon)
}

func GetNearbyLandmarksContext(ctx context.Context, lat, lon float64) ([]Landmark, error) {
	cacheKey := fmt.Sprintf("landmarks:%.3f,%.3f", lat, lon)

	landmarks, err := fetchWithGeoCache(
		ctx,
		cacheKey,
		overpassL1Cache,
		overpassL1TTL,
		overpassL2TTL,
		5*time.Second,
		func(fetchCtx context.Context) ([]Landmark, error) {
			return fetchNearbyLandmarksUncached(fetchCtx, lat, lon)
		},
	)
	if err != nil {
		return nil, err
	}
	copied := make([]Landmark, len(landmarks))
	copy(copied, landmarks)
	return copied, nil
}

func fetchNearbyLandmarksUncached(ctx context.Context, lat, lon float64) ([]Landmark, error) {
	query := fmt.Sprintf(`[out:json][timeout:25];
(
  nwr(around:3000, %f, %f)["amenity"~"^(bus_station|taxi|restaurant|place_of_worship)$"];
  nwr(around:3000, %f, %f)["tourism"~"^(viewpoint|hotel)$"];
  nwr(around:3000, %f, %f)["shop"="convenience"];
  nwr(around:3000, %f, %f)["historic"="monument"];
);
out center;`, lat, lon, lat, lon, lat, lon, lat, lon)

	data := url.Values{}
	data.Set("data", query)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, overpassAPIURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Add("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "RaahiApp/1.0 (contact@raahi.com)")

	resp, err := getExternalHTTPClient(3 * time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("overpass landmarks status %d", resp.StatusCode)
	}

	var opResp OverpassResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&opResp); err != nil {
		return nil, err
	}

	landmarks := make([]Landmark, 0, len(opResp.Elements))
	for _, el := range opResp.Elements {
		name := el.Tags["name"]
		if name == "" {
			name = el.Tags["name:en"]
		}
		if name == "" {
			continue
		}

		lLat := el.Lat
		lLon := el.Lon
		if el.Type == "way" || el.Type == "relation" {
			lLat = el.Center.Lat
			lLon = el.Center.Lon
		}

		lType := ""
		if v, ok := el.Tags["amenity"]; ok {
			lType = v
		} else if v, ok := el.Tags["tourism"]; ok {
			lType = v
		} else if v, ok := el.Tags["shop"]; ok {
			lType = fmt.Sprintf("shop_%s", v)
		} else if v, ok := el.Tags["historic"]; ok {
			lType = fmt.Sprintf("historic_%s", v)
		}

		dist := HaversineKm(lat, lon, lLat, lLon) * 1000.0

		landmarks = append(landmarks, Landmark{
			Name:      name,
			Type:      lType,
			Lat:       lLat,
			Lon:       lLon,
			DistanceM: math.Round(dist),
		})
	}

	return landmarks, nil
}

func GetVillagesAlongRoute(coords [][2]float64) ([]Landmark, error) {
	return GetVillagesAlongRouteContext(context.Background(), coords)
}

func GetVillagesAlongRouteContext(ctx context.Context, coords [][2]float64) ([]Landmark, error) {
	if len(coords) == 0 {
		return []Landmark{}, nil
	}

	keySamples := []string{}
	for i := 0; i < len(coords); i += len(coords)/5 + 1 {
		keySamples = append(keySamples, fmt.Sprintf("%.4f,%.4f", coords[i][0], coords[i][1]))
	}
	cacheKey := "villages:" + strings.Join(keySamples, "|")

	villages, err := fetchWithGeoCache(
		ctx,
		cacheKey,
		overpassL1Cache,
		overpassL1TTL,
		overpassL2TTL,
		5*time.Second,
		func(fetchCtx context.Context) ([]Landmark, error) {
			return fetchVillagesAlongRouteUncached(fetchCtx, coords)
		},
	)
	if err != nil {
		return nil, err
	}
	copied := make([]Landmark, len(villages))
	copy(copied, villages)
	return copied, nil
}

func fetchVillagesAlongRouteUncached(ctx context.Context, coords [][2]float64) ([]Landmark, error) {
	var aroundQueries []string
	step := 1
	if len(coords) > 20 {
		step = len(coords) / 8
	}
	for i := 0; i < len(coords); i += step {
		aroundQueries = append(aroundQueries, fmt.Sprintf(`node(around:1500, %f, %f)[place~"^(village|town|hamlet|suburb)$"];`, coords[i][0], coords[i][1]))
	}
	last := coords[len(coords)-1]
	aroundQueries = append(aroundQueries, fmt.Sprintf(`node(around:1500, %f, %f)[place~"^(village|town|hamlet|suburb)$"];`, last[0], last[1]))

	unionStr := strings.Join(aroundQueries, "\n  ")
	query := fmt.Sprintf(`[out:json][timeout:5];
(
  %s
);
out body;`, unionStr)

	data := url.Values{}
	data.Set("data", query)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, overpassAPIURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Add("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "RaahiApp/1.0 (contact@raahi.com)")

	resp, err := getExternalHTTPClient(3 * time.Second).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("overpass villages status %d", resp.StatusCode)
	}

	var opResp OverpassResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&opResp); err != nil {
		return nil, err
	}

	villages := make([]Landmark, 0, len(opResp.Elements))
	seen := make(map[string]bool)
	for _, el := range opResp.Elements {
		name := el.Tags["name"]
		if name == "" {
			name = el.Tags["name:hi"]
		}
		if name == "" {
			continue
		}

		normName := strings.ToLower(strings.TrimSpace(name))
		if seen[normName] {
			continue
		}
		seen[normName] = true

		villages = append(villages, Landmark{
			Name: name,
			Type: el.Tags["place"],
			Lat:  el.Lat,
			Lon:  el.Lon,
		})
	}

	return villages, nil
}
