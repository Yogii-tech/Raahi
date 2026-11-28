package controllers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"raahi-backend/config"
	"raahi-backend/models"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestAdminPanelFuzzyFilteringAndBIDNormalization(t *testing.T) {
	// 1. BID normalization handles space/underscore/missing-hyphen variants without altering invalid text
	bidCases := []struct {
		raw  string
		want string
	}{
		{"47", "Go-0047"},
		{"go-47", "Go-0047"},
		{"GO0047", "Go-0047"},
		{"go 47", "Go-0047"},
		{"go_0047", "Go-0047"},
		{"go0", "go0"},
		{"abc", "abc"},
	}
	for _, tc := range bidCases {
		if got := normalizeAdminBookingBID(tc.raw); got != tc.want {
			t.Errorf("normalizeAdminBookingBID(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// 2. Rides filtering handles route typos, aliases, and multi-token driver+route queries
	rides := []adminRideRow{
		{ID: "r1", Driver: "Suresh Joshi", Route: "Haldwani → Bageshwar", Status: "available"},
		{ID: "r2", Driver: "Ramesh Bisht", Route: "Almora → Nainital", Status: "ongoing"},
		{ID: "r3", Driver: "Deepak", Route: "Reema → Haldwani", Status: "completed"},
	}
	gotRides := filterAndSortByAdminQuery(rides, "sures bageswar", func(r adminRideRow) []string {
		return []string{r.ID, r.Driver, r.Route, r.Status}
	})
	if len(gotRides) != 1 || gotRides[0].ID != "r1" {
		t.Fatalf("filterAndSortByAdminQuery(rides, 'sures bageswar') = %#v, want [r1]", gotRides)
	}

	gotAliasRides := filterAndSortByAdminQuery(rides, "rima", func(r adminRideRow) []string {
		return []string{r.ID, r.Driver, r.Route, r.Status}
	})
	if len(gotAliasRides) != 1 || gotAliasRides[0].ID != "r3" {
		t.Fatalf("filterAndSortByAdminQuery(rides, 'rima') = %#v, want [r3]", gotAliasRides)
	}

	// 3. Routes analytics filtering handles transpositions ("almroa") and missing chars ("naintal")
	routes := []adminRouteRow{
		{ID: "RT-1001", Route: "Almora ⇄ Haldwani", TopDriver: "Suresh", Status: "Active"},
		{ID: "RT-1002", Route: "Dehradun ⇄ Haridwar", TopDriver: "Vikram", Status: "Active"},
	}
	gotRoutes := filterAndSortByAdminQuery(routes, "almroa haldavani", func(r adminRouteRow) []string {
		return []string{r.ID, r.Route, r.TopDriver, r.Status}
	})
	if len(gotRoutes) != 1 || gotRoutes[0].ID != "RT-1001" {
		t.Fatalf("filterAndSortByAdminQuery(routes, 'almroa haldavani') = %#v, want [RT-1001]", gotRoutes)
	}

	// 4. Bookings filtering protects numeric BIDs & phone numbers from false fuzzy matches
	bookings := []adminBookingRow{
		{ID: "b1", BookingID: "Go-0047", PassengerName: "Priya", PassengerPhone: "9876543210", DriverName: "Suresh", Ride: "Bageshwar → Haldwani", Status: "accepted"},
		{ID: "b2", BookingID: "Go-0048", PassengerName: "Ankit", PassengerPhone: "9876543211", DriverName: "Ramesh", Ride: "Nainital → Delhi", Status: "pending"},
	}
	gotByBID := filterAndSortByAdminQuery(bookings, "go0047", func(b adminBookingRow) []string {
		return []string{b.ID, b.BookingID, b.PassengerName, b.PassengerPhone, b.DriverName, b.Ride, b.Status}
	})
	if len(gotByBID) != 1 || gotByBID[0].BookingID != "Go-0047" {
		t.Fatalf("BID query 'go0047' = %#v, want exact Go-0047 only", gotByBID)
	}
	gotByPhone := filterAndSortByAdminQuery(bookings, "9876543210", func(b adminBookingRow) []string {
		return []string{b.ID, b.BookingID, b.PassengerName, b.PassengerPhone, b.DriverName, b.Ride, b.Status}
	})
	if len(gotByPhone) != 1 || gotByPhone[0].BookingID != "Go-0047" {
		t.Fatalf("Phone query '9876543210' = %#v, want exact Go-0047 only (no 1-digit fuzz)", gotByPhone)
	}

	// 5. Parcels, Drivers, Users, and Notifications fuzzy matching
	parcels := []adminParcelRow{
		{ID: "RA-P-1111", Type: "medium", Sender: "Kiran", Recipient: "Meera", Pickup: "Kathgodam", Dropoff: "Nainital", Status: "accepted"},
	}
	gotParcels := filterAndSortByAdminQuery(parcels, "katgodam naintal", func(p adminParcelRow) []string {
		return []string{p.ID, p.Type, p.Sender, p.Recipient, p.Pickup, p.Dropoff, p.Status}
	})
	if len(gotParcels) != 1 {
		t.Fatalf("parcel fuzzy filter got %d items, want 1", len(gotParcels))
	}

	drivers := []adminDriverRow{
		{ID: "d1", Name: "Harish", Location: "Kotdwar", VehicleName: "Bolero", VehicleNumber: "UK12AB0001"},
		{ID: "d2", Name: "Mohan", Location: "Pauri", VehicleName: "Alto", VehicleNumber: "UK12AB0002"},
	}
	gotDrivers := filterAndSortByAdminQuery(drivers, "kotdwara bolro", func(d adminDriverRow) []string {
		return []string{d.ID, d.Name, d.Location, d.VehicleName, d.VehicleNumber}
	})
	if len(gotDrivers) != 1 || gotDrivers[0].ID != "d1" {
		t.Fatalf("driver fuzzy filter = %#v, want [d1]", gotDrivers)
	}

	notifs := []models.Notification{
		{Title: "New Ride Posted", Message: "Suresh posted Bageshwar -> Haldwani", Metadata: map[string]string{"pickup": "Bageshwar"}},
		{Title: "Driver Verified", Message: "KYC approved", Metadata: map[string]string{"actorName": "Mohan"}},
	}
	gotNotifs := filterAndSortByAdminQuery(notifs, "bageswar", func(n models.Notification) []string {
		fields := []string{n.Title, n.Message}
		for _, v := range n.Metadata {
			fields = append(fields, v)
		}
		return fields
	})
	if len(gotNotifs) != 1 || gotNotifs[0].Title != "New Ride Posted" {
		t.Fatalf("notification fuzzy filter = %#v, want New Ride Posted", gotNotifs)
	}

	// 6. Pagination slice bounds
	paged := paginateAdminSlice([]int{1, 2, 3, 4, 5}, 2, 2)
	if len(paged) != 2 || paged[0] != 3 || paged[1] != 4 {
		t.Fatalf("paginateAdminSlice = %v, want [3 4]", paged)
	}
	if empty := paginateAdminSlice([]int{1, 2}, 2, 10); len(empty) != 0 || empty == nil {
		t.Fatalf("paginateAdminSlice out-of-bounds = %#v, want non-nil empty slice", empty)
	}
}

func TestAdminSearchQueryValidationAndNilDBWithQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// 1. parseAdminSearchQuery supports ?q= / ?search= and rejects >200 chars with 400
	wOK := httptest.NewRecorder()
	cOK, _ := gin.CreateTestContext(wOK)
	cOK.Request = httptest.NewRequest(http.MethodGet, "/api/admin/rides?search=%20bageswar%20", nil)
	q, ok := parseAdminSearchQuery(cOK)
	if !ok || q != "bageswar" {
		t.Fatalf("parseAdminSearchQuery(?search=) = (%q, %v), want ('bageswar', true)", q, ok)
	}

	wBad := httptest.NewRecorder()
	cBad, _ := gin.CreateTestContext(wBad)
	cBad.Request = httptest.NewRequest(http.MethodGet, "/api/admin/rides?q="+strings.Repeat("x", 201), nil)
	if _, okBad := parseAdminSearchQuery(cBad); okBad || wBad.Code != http.StatusBadRequest {
		t.Fatalf("oversized admin search query got (ok=%v, status=%d), want (false, 400)", okBad, wBad.Code)
	}

	// 2. All queryable admin/notification endpoints fail closed with 503 when DB is nil even with ?q=
	origDB := config.Database
	origNotifCol := notificationCollection
	config.Database = nil
	notificationCollection = nil
	t.Cleanup(func() {
		config.Database = origDB
		notificationCollection = origNotifCol
	})

	endpoints := []struct {
		name    string
		url     string
		handler gin.HandlerFunc
	}{
		{"AdminParcels", "/api/admin/parcels?q=naintal", AdminParcels},
		{"AdminUsersList", "/api/admin/users?q=sures", AdminUsersList},
		{"AdminBookings", "/api/admin/bookings?q=bageswar", AdminBookings},
		{"AdminDrivers", "/api/admin/drivers?q=almroa", AdminDrivers},
		{"AdminRidesList", "/api/admin/rides?q=haldavani", AdminRidesList},
		{"AdminRoutesAnalytics", "/api/admin/routes?q=kotdwara", AdminRoutesAnalytics},
		{"GetMyNotifications", "/api/notifications/?q=bageswar", GetMyNotifications},
	}
	for _, ep := range endpoints {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, ep.url, nil)
		c.Set("userId", primitive.NewObjectID())
		ep.handler(c)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s(%s) with nil DB = %d, want 503", ep.name, ep.url, w.Code)
		}
	}
}
