package controllers

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"raahi-backend/config"
	"raahi-backend/models"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestAssembleAdminStatsPayloadAndMonthlyTrend(t *testing.T) {
	now := time.Date(2026, time.November, 16, 12, 0, 0, 0, time.UTC)

	ridesFacet := ridesStatsFacetResult{
		Total: []adminFacetCountRow{{Count: 42}},
		ByStatus: []adminFacetKeyCount{
			{ID: string(models.RideStatusAvailable), Count: 10},
			{ID: string(models.RideStatusOngoing), Count: 5},
			{ID: string(models.RideStatusCompleted), Count: 20},
			{ID: string(models.RideStatusCancelled), Count: 7},
		},
		UniqueRoutes: []adminFacetCountRow{{Count: 8}},
		MonthlyTrend: []adminMonthlyCount{
			{ID: struct {
				Year  int `bson:"year"`
				Month int `bson:"month"`
			}{Year: 2026, Month: 6}, Count: 3},
			{ID: struct {
				Year  int `bson:"year"`
				Month int `bson:"month"`
			}{Year: 2026, Month: 11}, Count: 15},
		},
	}

	bookingsFacet := bookingsStatsFacetResult{
		Total: []adminFacetCountRow{{Count: 99}},
		ByStatus: []adminFacetKeyCount{
			{ID: string(models.BookingStatusPending), Count: 12},
			{ID: string(models.BookingStatusAccepted), Count: 30},
			{ID: string(models.BookingStatusRejected), Count: 4},
			{ID: string(models.BookingStatusCompleted), Count: 45},
			{ID: string(models.BookingStatusCancelled), Count: 8},
		},
		ParcelsByStatus: []adminFacetKeyCount{
			{ID: string(models.BookingStatusPending), Count: 3},
			{ID: string(models.BookingStatusAccepted), Count: 6},
			{ID: string(models.BookingStatusCompleted), Count: 5},
		},
	}

	usersFacet := usersStatsFacetResult{
		Total: []adminFacetCountRow{{Count: 150}},
		ByRole: []adminFacetKeyCount{
			{ID: "driver", Count: 25},
			{ID: "passenger", Count: 120},
		},
	}

	payload := assembleAdminStatsPayload(now, ridesFacet, bookingsFacet, usersFacet)

	rides := payload["rides"].(bson.M)
	if rides["total"] != int64(42) || rides["available"] != int64(10) || rides["completed"] != int64(20) {
		t.Fatalf("unexpected rides stats: %#v", rides)
	}
	parcels := payload["parcels"].(bson.M)
	if parcels["total"] != int64(14) || parcels["pending"] != int64(3) || parcels["shipped"] != int64(6) {
		t.Fatalf("unexpected parcels stats: %#v", parcels)
	}
	users := payload["users"].(bson.M)
	if users["total"] != int64(150) || users["drivers"] != int64(25) || users["passengers"] != int64(120) {
		t.Fatalf("unexpected users stats: %#v", users)
	}
	if payload["routes"] != int64(8) {
		t.Fatalf("routes = %v, want 8", payload["routes"])
	}

	trend := payload["monthlyTrend"].([]map[string]interface{})
	if len(trend) != 6 {
		t.Fatalf("len(monthlyTrend) = %d, want 6", len(trend))
	}
	if trend[0]["month"] != "Jun" || trend[0]["count"] != int64(3) {
		t.Errorf("trend[0] = %#v, want Jun/3", trend[0])
	}
	if trend[5]["month"] != "Nov" || trend[5]["count"] != int64(15) {
		t.Errorf("trend[5] = %#v, want Nov/15", trend[5])
	}
}

func TestAdminStatsCacheAndReportsGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clearAdminStatsCache()
	t.Cleanup(clearAdminStatsCache)

	// Verify L1 cache hit bypasses DB cleanly
	adminStatsMu.Lock()
	adminStatsCached = gin.H{"routes": int64(7)}
	adminStatsExpiresAt = time.Now().Add(10 * time.Second)
	adminStatsMu.Unlock()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/admin/stats", nil)
	AdminStats(c)
	if w.Code != http.StatusOK {
		t.Fatalf("AdminStats cached response = %d (%s), want 200", w.Code, w.Body.String())
	}

	// Verify pipeline stage helper wraps $price in $convert -> string with onError/onNull="0" before $replaceAll
	stage := buildAdminPriceAddFieldsStage()
	if len(stage) != 1 || stage[0].Key != "$addFields" {
		t.Fatalf("unexpected price stage: %#v", stage)
	}
	addFieldsMap := stage[0].Value.(bson.M)
	regexFind := addFieldsMap["_parsedPrice"].(bson.M)["$regexFind"].(bson.M)
	replaceAll := regexFind["input"].(bson.M)["$replaceAll"].(bson.M)
	conv, ok := replaceAll["input"].(bson.M)["$convert"].(bson.M)
	if !ok {
		t.Fatalf("expected $replaceAll input to wrap $price in $convert, got %#v", replaceAll["input"])
	}
	if conv["input"] != "$price" || conv["to"] != "string" || conv["onError"] != "0" || conv["onNull"] != "0" {
		t.Fatalf("unexpected $convert spec: %#v", conv)
	}

	// Verify secondary-read and admin handlers return 503 cleanly when config.Database is nil
	clearAdminStatsCache()
	origDB := config.Database
	config.Database = nil
	t.Cleanup(func() { config.Database = origDB })

	checks := []struct {
		name    string
		method  string
		url     string
		paramID string
		handler gin.HandlerFunc
	}{
		{"AdminStats", http.MethodGet, "/api/admin/stats", "", AdminStats},
		{"AdminParcels", http.MethodGet, "/api/admin/parcels", "", AdminParcels},
		{"AdminUsersList", http.MethodGet, "/api/admin/users", "", AdminUsersList},
		{"AdminBookings", http.MethodGet, "/api/admin/bookings", "", AdminBookings},
		{"AdminDrivers", http.MethodGet, "/api/admin/drivers", "", AdminDrivers},
		{"AdminRidesList", http.MethodGet, "/api/admin/rides", "", AdminRidesList},
		{"AdminRoutesAnalytics", http.MethodGet, "/api/admin/routes", "", AdminRoutesAnalytics},
		{"AdminReports", http.MethodGet, "/api/admin/reports/revenue", "revenue", AdminReports},
		{"AdminDeleteDriver", http.MethodDelete, "/api/admin/drivers/" + primitive.NewObjectID().Hex(), primitive.NewObjectID().Hex(), AdminDeleteDriver},
	}

	for _, tc := range checks {
		rw := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rw)
		ctx.Request = httptest.NewRequest(tc.method, tc.url, nil)
		if tc.name == "AdminReports" {
			ctx.Params = gin.Params{{Key: "type", Value: tc.paramID}}
		} else if tc.paramID != "" {
			ctx.Params = gin.Params{{Key: "driverId", Value: tc.paramID}}
		}
		tc.handler(ctx)
		if rw.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with nil DB returned status %d (%s), want 503", tc.name, rw.Code, rw.Body.String())
		}
	}
}
