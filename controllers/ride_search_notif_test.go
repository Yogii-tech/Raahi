package controllers

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"raahi-backend/config"
	"raahi-backend/models"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestBuildRideSearchAdminNotification(t *testing.T) {
	searcherID := primitive.NewObjectID()

	t.Run("seat search with name and phone builds exact ride_search alert", func(t *testing.T) {
		input := buildRideSearchAdminNotification(searcherID, " Haldwani ", " Bageshwar ", "seat", " Oggy ", " 9045277622 ")

		if input.Title != "🔍 Ride Search" {
			t.Errorf("Title = %q, want %q", input.Title, "🔍 Ride Search")
		}
		wantMsg := "Oggy (9045277622) searched for a ride: Haldwani → Bageshwar."
		if input.Message != wantMsg {
			t.Errorf("Message = %q, want %q", input.Message, wantMsg)
		}
		if input.Type != models.NotifTypeRideSearch || models.NotifTypeRideSearch != "ride_search" {
			t.Errorf("Type = %q, want ride_search", input.Type)
		}
		if input.Category != models.NotifCategoryRides || models.NotifCategoryRides != "rides" {
			t.Errorf("Category = %q, want rides", input.Category)
		}
		if input.TargetView != models.AdminViewActiveRides || models.AdminViewActiveRides != "active_rides" {
			t.Errorf("TargetView = %q, want active_rides", input.TargetView)
		}
		if input.RelatedID != searcherID.Hex() {
			t.Errorf("RelatedID = %q, want %q", input.RelatedID, searcherID.Hex())
		}

		wantMeta := map[string]string{
			"category":      "rides",
			"targetView":    "active_rides",
			"actorName":     "Oggy",
			"actorPhone":    "9045277622",
			"passengerName": "Oggy",
			"userId":        searcherID.Hex(),
			"pickup":        "Haldwani",
			"dropoff":       "Bageshwar",
			"rideType":      "seat",
		}
		for k, want := range wantMeta {
			if got := input.Metadata[k]; got != want {
				t.Errorf("Metadata[%q] = %q, want %q", k, got, want)
			}
		}
	})

	t.Run("parcel search builds exact parcel_search alert", func(t *testing.T) {
		input := buildRideSearchAdminNotification(searcherID, "Haldwani", "Bageshwar", "parcel", "Oggy", "9045277622")

		if input.Title != "🔍 Parcel Search" {
			t.Errorf("Title = %q, want %q", input.Title, "🔍 Parcel Search")
		}
		wantMsg := "Oggy (9045277622) searched for parcel delivery: Haldwani → Bageshwar."
		if input.Message != wantMsg {
			t.Errorf("Message = %q, want %q", input.Message, wantMsg)
		}
		if input.Type != models.NotifTypeParcelSearch || models.NotifTypeParcelSearch != "parcel_search" {
			t.Errorf("Type = %q, want parcel_search", input.Type)
		}
		if input.Category != models.NotifCategoryParcels || models.NotifCategoryParcels != "parcels" {
			t.Errorf("Category = %q, want parcels", input.Category)
		}
		if input.TargetView != models.AdminViewParcels || models.AdminViewParcels != "parcels" {
			t.Errorf("TargetView = %q, want parcels", input.TargetView)
		}
		if input.RelatedID != searcherID.Hex() {
			t.Errorf("RelatedID = %q, want %q", input.RelatedID, searcherID.Hex())
		}
		if input.Metadata["rideType"] != "parcel" || input.Metadata["category"] != "parcels" || input.Metadata["targetView"] != "parcels" {
			t.Errorf("unexpected parcel metadata: %#v", input.Metadata)
		}
	})

	t.Run("fallbacks for name-only, phone-only, and missing passenger details", func(t *testing.T) {
		nameOnly := buildRideSearchAdminNotification(searcherID, "Haldwani", "Bageshwar", "", "Priya", "")
		if nameOnly.Type != "ride_search" {
			t.Errorf("empty rideType should default to ride_search, got %q", nameOnly.Type)
		}
		if nameOnly.Message != "Priya searched for a ride: Haldwani → Bageshwar." {
			t.Errorf("nameOnly message = %q", nameOnly.Message)
		}
		if nameOnly.Metadata["passengerName"] != "Priya" || nameOnly.Metadata["actorName"] != "Priya" || nameOnly.Metadata["actorPhone"] != "" {
			t.Errorf("unexpected nameOnly metadata: %#v", nameOnly.Metadata)
		}

		phoneOnly := buildRideSearchAdminNotification(searcherID, "Haldwani", "Bageshwar", "seat", "   ", "9045277622")
		if phoneOnly.Message != "9045277622 searched for a ride: Haldwani → Bageshwar." {
			t.Errorf("phoneOnly message = %q", phoneOnly.Message)
		}
		if phoneOnly.Metadata["passengerName"] != "9045277622" || phoneOnly.Metadata["actorName"] != "9045277622" || phoneOnly.Metadata["actorPhone"] != "9045277622" {
			t.Errorf("unexpected phoneOnly metadata: %#v", phoneOnly.Metadata)
		}

		missingAll := buildRideSearchAdminNotification(searcherID, "Haldwani", "Bageshwar", "seat", "", "")
		if missingAll.Message != "A passenger searched for a ride: Haldwani → Bageshwar." {
			t.Errorf("missingAll message = %q", missingAll.Message)
		}
		if missingAll.Metadata["passengerName"] != "Passenger" || missingAll.Metadata["actorName"] != "Passenger" {
			t.Errorf("unexpected missingAll metadata: %#v", missingAll.Metadata)
		}
	})
}

func TestSaveRecentRide_DispatchesAdminNotification(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	saveRecentGlobals := func() func() {
		origDB := config.Database
		origRecent := recentRoutesCollection
		origUsers := usersCollection
		origUser := userCollection
		origDispatch := dispatchRideSearchAdminNotification
		return func() {
			config.Database = origDB
			recentRoutesCollection = origRecent
			usersCollection = origUsers
			userCollection = origUser
			dispatchRideSearchAdminNotification = origDispatch
		}
	}

	mt.Run("returns 201 and emits ride_search admin notification with looked-up passenger", func(mt *mtest.T) {
		defer saveRecentGlobals()()
		config.Database = mt.DB
		recentRoutesCollection = mt.DB.Collection("recent_routes")
		usersCollection = mt.DB.Collection("users")
		userCollection = nil

		searcherID := primitive.NewObjectID()
		dispatchedCh := make(chan AdminNotificationInput, 1)
		dispatchRideSearchAdminNotification = func(input AdminNotificationInput) {
			dispatchedCh <- input
		}

		mt.AddMockResponses(
			// 1. recentRoutesCollection.InsertOne
			mtest.CreateSuccessResponse(),
			// 2. usersCollection.FindOne inside background lookup
			mtest.CreateCursorResponse(0, mt.DB.Name()+".users", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: searcherID},
				{Key: "name", Value: "Oggy"},
				{Key: "phone_number", Value: "9045277622"},
			}),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", searcherID)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/rides/recent", bytes.NewBufferString(`{"pickup":"Haldwani","dropoff":"Bageshwar","rideType":"seat"}`))
		c.Request.Header.Set("Content-Type", "application/json")

		SaveRecentRide(c)

		if w.Code != http.StatusCreated {
			t.Fatalf("SaveRecentRide status = %d, want 201 (body=%s)", w.Code, w.Body.String())
		}

		select {
		case got := <-dispatchedCh:
			if got.Title != "🔍 Ride Search" || got.Type != models.NotifTypeRideSearch {
				t.Errorf("unexpected title/type: %q / %q", got.Title, got.Type)
			}
			if got.Message != "Oggy (9045277622) searched for a ride: Haldwani → Bageshwar." {
				t.Errorf("unexpected message: %q", got.Message)
			}
			if got.Category != models.NotifCategoryRides || got.TargetView != models.AdminViewActiveRides {
				t.Errorf("unexpected category/targetView: %q / %q", got.Category, got.TargetView)
			}
			if got.Metadata["passengerName"] != "Oggy" || got.Metadata["actorPhone"] != "9045277622" || got.Metadata["pickup"] != "Haldwani" || got.Metadata["dropoff"] != "Bageshwar" {
				t.Errorf("unexpected metadata: %#v", got.Metadata)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async ride_search admin notification")
		}
	})

	mt.Run("returns 201 and falls back cleanly when userCollection is nil or user missing", func(mt *mtest.T) {
		defer saveRecentGlobals()()
		config.Database = nil
		recentRoutesCollection = mt.DB.Collection("recent_routes")
		usersCollection = nil
		userCollection = nil

		searcherID := primitive.NewObjectID()
		dispatchedCh := make(chan AdminNotificationInput, 1)
		dispatchRideSearchAdminNotification = func(input AdminNotificationInput) {
			dispatchedCh <- input
		}

		mt.AddMockResponses(mtest.CreateSuccessResponse())

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", searcherID)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/rides/recent", bytes.NewBufferString(`{"pickup":"Haldwani","dropoff":"Bageshwar","rideType":"parcel"}`))
		c.Request.Header.Set("Content-Type", "application/json")

		SaveRecentRide(c)

		if w.Code != http.StatusCreated {
			t.Fatalf("SaveRecentRide status = %d, want 201 (body=%s)", w.Code, w.Body.String())
		}

		select {
		case got := <-dispatchedCh:
			if got.Title != "🔍 Parcel Search" || got.Type != models.NotifTypeParcelSearch {
				t.Errorf("unexpected title/type: %q / %q", got.Title, got.Type)
			}
			if got.Message != "A passenger searched for parcel delivery: Haldwani → Bageshwar." {
				t.Errorf("unexpected fallback message: %q", got.Message)
			}
			if got.Metadata["passengerName"] != "Passenger" || got.Metadata["pickup"] != "Haldwani" || got.Metadata["dropoff"] != "Bageshwar" {
				t.Errorf("unexpected fallback metadata: %#v", got.Metadata)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async parcel_search admin notification")
		}
	})

	mt.Run("returns 201 and falls back cleanly on mongo.ErrNoDocuments", func(mt *mtest.T) {
		defer saveRecentGlobals()()
		config.Database = mt.DB
		recentRoutesCollection = mt.DB.Collection("recent_routes")
		usersCollection = mt.DB.Collection("users")
		userCollection = nil

		searcherID := primitive.NewObjectID()
		dispatchedCh := make(chan AdminNotificationInput, 1)
		dispatchRideSearchAdminNotification = func(input AdminNotificationInput) {
			dispatchedCh <- input
		}

		mt.AddMockResponses(
			mtest.CreateSuccessResponse(),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".users", mtest.FirstBatch),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", searcherID)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/rides/recent", bytes.NewBufferString(`{"pickup":"Haldwani","dropoff":"Bageshwar","rideType":"seat"}`))
		c.Request.Header.Set("Content-Type", "application/json")

		SaveRecentRide(c)

		if w.Code != http.StatusCreated {
			t.Fatalf("SaveRecentRide status = %d, want 201 (body=%s)", w.Code, w.Body.String())
		}

		select {
		case got := <-dispatchedCh:
			if got.Message != "A passenger searched for a ride: Haldwani → Bageshwar." {
				t.Errorf("unexpected message on missing user doc: %q", got.Message)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async notification on missing user doc")
		}
	})
}

func TestNotifyAdminsSync_RideSearchPersistenceAndPush(t *testing.T) {
	admin1 := primitive.NewObjectID()
	admin2 := primitive.NewObjectID()
	searcherID := primitive.NewObjectID()
	fixedTime := time.Date(2026, 12, 3, 12, 45, 0, 0, time.UTC)

	input := buildRideSearchAdminNotification(searcherID, "Haldwani", "Bageshwar", "seat", "Oggy", "9045277622")

	var persisted []models.Notification
	type pushCall struct {
		tokens []string
		title  string
		body   string
		data   map[string]string
	}
	var pushes []pushCall

	deps := adminNotifyDeps{
		findAdmins: func(ctx context.Context) ([]adminRecipient, error) {
			return []adminRecipient{
				{ID: admin1, Tokens: []string{"tok-admin-1"}},
				{ID: admin2, Tokens: []string{"tok-admin-2"}},
			}, nil
		},
		isDuplicate: func(ctx context.Context, adminID primitive.ObjectID, in AdminNotificationInput, since time.Time) (bool, error) {
			return false, nil
		},
		insertNotif: func(ctx context.Context, notif models.Notification) error {
			persisted = append(persisted, notif)
			return nil
		},
		sendPush: func(tokens []string, title, body string, data map[string]string) error {
			pushes = append(pushes, pushCall{tokens: tokens, title: title, body: body, data: data})
			return nil
		},
		now: func() time.Time { return fixedTime },
	}

	notifyAdminsSync(context.Background(), input, deps)

	if len(persisted) != 2 {
		t.Fatalf("persisted %d notifications, want 2", len(persisted))
	}
	for i, n := range persisted {
		if n.Title != "🔍 Ride Search" {
			t.Errorf("persisted[%d].Title = %q, want 🔍 Ride Search", i, n.Title)
		}
		if n.Message != "Oggy (9045277622) searched for a ride: Haldwani → Bageshwar." {
			t.Errorf("persisted[%d].Message = %q", i, n.Message)
		}
		if n.Type != "ride_search" || n.Category != "rides" || n.TargetView != "active_rides" {
			t.Errorf("persisted[%d] routing = (%q, %q, %q)", i, n.Type, n.Category, n.TargetView)
		}
		if n.RelatedId != searcherID.Hex() {
			t.Errorf("persisted[%d].RelatedId = %q, want %q", i, n.RelatedId, searcherID.Hex())
		}
		if n.Metadata["audience"] != "admin" || n.Metadata["passengerName"] != "Oggy" || n.Metadata["actorPhone"] != "9045277622" {
			t.Errorf("persisted[%d].Metadata actor fields = %#v", i, n.Metadata)
		}
		if n.Metadata["pickup"] != "Haldwani" || n.Metadata["dropoff"] != "Bageshwar" {
			t.Errorf("persisted[%d].Metadata route fields = %#v", i, n.Metadata)
		}
		if !strings.Contains(n.Metadata["url"], "adminView=active_rides") || !strings.Contains(n.Metadata["url"], "notificationId="+n.ID.Hex()) {
			t.Errorf("persisted[%d].Metadata.url = %q", i, n.Metadata["url"])
		}
	}

	if len(pushes) != 2 {
		t.Fatalf("push count = %d, want 2", len(pushes))
	}
	if pushes[0].title != "🔍 Ride Search" || pushes[0].body != input.Message {
		t.Errorf("push[0] title/body = %q / %q", pushes[0].title, pushes[0].body)
	}
	if pushes[0].data["type"] != "ride_search" || pushes[0].data["pickup"] != "Haldwani" || pushes[0].data["dropoff"] != "Bageshwar" {
		t.Errorf("push[0].data = %#v", pushes[0].data)
	}
}
