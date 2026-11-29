package controllers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"raahi-backend/config"
	"raahi-backend/models"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestCheckAcceptBookingSeatConflict(t *testing.T) {
	ride := models.Ride{
		ID:                 primitive.NewObjectID(),
		Pickup:             "Bageshwar",
		Dropoff:            "Haldwani",
		Route:              []string{"Bageshwar", "Almora", "Haldwani"},
		SeatsTotal:         4,
		ManualBlockedSeats: []int{4},
	}

	existingAccepted := []models.Booking{
		{
			ID:         primitive.NewObjectID(),
			RideID:     ride.ID,
			Type:       "seat",
			Pickup:     "Bageshwar",
			Dropoff:    "Almora",
			SeatLayout: []int{1, 2},
			Status:     string(models.BookingStatusAccepted),
		},
	}

	t.Run("allows non-overlapping segment reusing same physical seat", func(t *testing.T) {
		target := models.Booking{
			ID:         primitive.NewObjectID(),
			RideID:     ride.ID,
			Type:       "seat",
			Pickup:     "Almora",
			Dropoff:    "Haldwani",
			SeatLayout: []int{1, 2},
		}
		if msg := checkAcceptBookingSeatConflict(ride, target, existingAccepted); msg != "" {
			t.Fatalf("expected non-overlapping segment to be allowed, got %q", msg)
		}
	})

	t.Run("rejects overlapping segment on already-accepted seat", func(t *testing.T) {
		target := models.Booking{
			ID:         primitive.NewObjectID(),
			RideID:     ride.ID,
			Type:       "seat",
			Pickup:     "Bageshwar",
			Dropoff:    "Haldwani",
			SeatLayout: []int{2, 3},
		}
		if msg := checkAcceptBookingSeatConflict(ride, target, existingAccepted); msg == "" {
			t.Fatal("expected overlapping segment seat conflict to be rejected")
		}
	})

	t.Run("rejects manually blocked seat", func(t *testing.T) {
		target := models.Booking{
			ID:         primitive.NewObjectID(),
			RideID:     ride.ID,
			Type:       "seat",
			Pickup:     "Almora",
			Dropoff:    "Haldwani",
			SeatLayout: []int{4},
		}
		if msg := checkAcceptBookingSeatConflict(ride, target, existingAccepted); msg == "" {
			t.Fatal("expected manually blocked seat 4 to be rejected")
		}
	})

	t.Run("rejects out-of-range seat", func(t *testing.T) {
		target := models.Booking{
			ID:         primitive.NewObjectID(),
			RideID:     ride.ID,
			Type:       "seat",
			Pickup:     "Almora",
			Dropoff:    "Haldwani",
			SeatLayout: []int{5},
		}
		if msg := checkAcceptBookingSeatConflict(ride, target, existingAccepted); msg == "" {
			t.Fatal("expected out-of-range seat 5 to be rejected")
		}
	})

	t.Run("allows parcel bookings regardless of seats", func(t *testing.T) {
		target := models.Booking{
			ID:     primitive.NewObjectID(),
			RideID: ride.ID,
			Type:   "parcel",
		}
		if msg := checkAcceptBookingSeatConflict(ride, target, existingAccepted); msg != "" {
			t.Fatalf("expected parcel booking to be allowed, got %q", msg)
		}
	})
}

func TestCountDistinctAcceptedSeats(t *testing.T) {
	bookings := []models.Booking{
		{Type: "seat", SeatLayout: []int{1, 2}},
		{Type: "seat", SeatLayout: []int{2, 3}},
		{Type: "parcel", SeatLayout: []int{4}},
	}
	if got := countDistinctAcceptedSeats(bookings); got != 3 {
		t.Fatalf("countDistinctAcceptedSeats = %d, want 3", got)
	}
}

func TestDriverVehicleKYCAndLanguageHelpers(t *testing.T) {
	base := &models.Vehicle{
		VehicleName:     "Bolero",
		VehicleType:     "SUV",
		Seats:           7,
		VehicleNumber:   "UK02TA1234",
		DLUrl:           "https://cdn.example/dl.png",
		RCUrl:           "https://cdn.example/rc.png",
		PollutionUrl:    "https://cdn.example/puc.png",
		VehicleImageUrl: "https://cdn.example/img.png",
		SeatingLayout:   "suv",
		RatePerKm:       5.0,
	}

	rateOnlyChange := *base
	rateOnlyChange.RatePerKm = 7.5
	if hasDriverVehicleChanged(base, &rateOnlyChange) {
		t.Errorf("RatePerKm change must NOT trigger re-KYC")
	}

	nameChange := *base
	nameChange.VehicleName = "Maxx"
	if !hasDriverVehicleChanged(base, &nameChange) {
		t.Errorf("VehicleName change MUST trigger re-KYC")
	}

	zeroSeats := *base
	zeroSeats.Seats = 0
	if validateDriverVehicleKYC(&zeroSeats) == "" {
		t.Errorf("expected Seats=0 to fail KYC validation")
	}

	threeDocs := *base
	threeDocs.RCUrl = "   "
	if msg := validateDriverVehicleKYC(&threeDocs); msg != "" {
		t.Errorf("expected 3 distinct documents (with empty RCUrl) to pass KYC validation, got %q", msg)
	}

	twoDocs := threeDocs
	twoDocs.PollutionUrl = "   "
	if validateDriverVehicleKYC(&twoDocs) == "" {
		t.Errorf("expected fewer than 3 documents to fail KYC validation")
	}

	if msg := validateDriverVehicleKYC(base); msg != "" {
		t.Errorf("expected valid vehicle with optional OwnershipUrl empty to pass, got %q", msg)
	}

	if lang, ok := normalizeLanguage(" HI "); !ok || lang != "hi" {
		t.Errorf("normalizeLanguage(\" HI \") = (%q, %v), want (\"hi\", true)", lang, ok)
	}
	if _, ok := normalizeLanguage("fr"); ok {
		t.Errorf("normalizeLanguage(\"fr\") unexpectedly succeeded")
	}
}

func saveRideTestGlobals() func() {
	origDB := config.Database
	origRides := rideCollection
	origBookings := bookingCollection
	origUsers := usersCollection
	return func() {
		config.Database = origDB
		rideCollection = origRides
		bookingCollection = origBookings
		usersCollection = origUsers
	}
}

func setupMockCollections(mt *mtest.T) {
	config.Database = mt.DB
	rideCollection = mt.DB.Collection("rides")
	bookingCollection = mt.DB.Collection("bookings")
	usersCollection = mt.DB.Collection("users")
}

func TestToggleBlockSeat_HealsNullManualBlockedSeatsAndGuards(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	mt.Run("heals BSON null manualBlockedSeats before $addToSet and returns 200", func(mt *mtest.T) {
		defer saveRideTestGlobals()()
		setupMockCollections(mt)

		driverID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()
		now := time.Now().UTC()

		initialRideDoc := bson.D{
			{Key: "_id", Value: rideID},
			{Key: "driverId", Value: driverID},
			{Key: "pickup", Value: "Haldwani"},
			{Key: "dropoff", Value: "Nainital"},
			{Key: "route", Value: bson.A{"Haldwani", "Nainital"}},
			{Key: "seatsTotal", Value: int32(7)},
			{Key: "seatsBooked", Value: int32(0)},
			{Key: "takenSeats", Value: primitive.Null{}},
			{Key: "manualBlockedSeats", Value: primitive.Null{}},
			{Key: "status", Value: "available"},
			{Key: "createdAt", Value: now},
		}
		updatedRideDoc := bson.D{
			{Key: "_id", Value: rideID},
			{Key: "driverId", Value: driverID},
			{Key: "pickup", Value: "Haldwani"},
			{Key: "dropoff", Value: "Nainital"},
			{Key: "route", Value: bson.A{"Haldwani", "Nainital"}},
			{Key: "seatsTotal", Value: int32(7)},
			{Key: "seatsBooked", Value: int32(0)},
			{Key: "takenSeats", Value: bson.A{}},
			{Key: "manualBlockedSeats", Value: bson.A{int32(2)}},
			{Key: "status", Value: "available"},
			{Key: "createdAt", Value: now},
		}

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, initialRideDoc),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(1)}, bson.E{Key: "nModified", Value: int32(1)}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch, bson.D{{Key: "n", Value: int32(0)}}),
			mtest.CreateSuccessResponse(bson.E{Key: "value", Value: updatedRideDoc}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch, bson.D{{Key: "n", Value: int32(0)}}),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", driverID)
		c.Params = gin.Params{{Key: "rideId", Value: rideID.Hex()}}
		c.Request = httptest.NewRequest(http.MethodPost, "/api/rides/"+rideID.Hex()+"/block-seat", bytes.NewBufferString(`{"seatIndex":2}`))
		c.Request.Header.Set("Content-Type", "application/json")

		ToggleBlockSeat(c)

		if w.Code != http.StatusOK {
			t.Fatalf("ToggleBlockSeat status = %d, want 200 (body=%s)", w.Code, w.Body.String())
		}

		var resp struct {
			ManualBlockedSeats []int `json:"manualBlockedSeats"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if !slices.Equal(resp.ManualBlockedSeats, []int{2}) {
			t.Fatalf("manualBlockedSeats = %v, want [2]", resp.ManualBlockedSeats)
		}

		events := mt.GetAllStartedEvents()
		var cmdNames []string
		var sawHealUpdate bool
		for _, ev := range events {
			cmdNames = append(cmdNames, ev.CommandName)
			if ev.CommandName == "update" {
				raw := ev.Command.String()
				if strings.Contains(raw, `"manualBlockedSeats": []`) && strings.Contains(raw, `"$type": "null"`) {
					sawHealUpdate = true
				}
			}
		}
		if !sawHealUpdate {
			t.Fatalf("expected heal update for null manualBlockedSeats before findAndModify; commands=%v", cmdNames)
		}
	})

	mt.Run("rejects blocking when ride is ongoing with 409", func(mt *mtest.T) {
		defer saveRideTestGlobals()()
		setupMockCollections(mt)

		driverID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "seatsTotal", Value: int32(7)},
				{Key: "manualBlockedSeats", Value: bson.A{}},
				{Key: "status", Value: "ongoing"},
			}),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", driverID)
		c.Params = gin.Params{{Key: "rideId", Value: rideID.Hex()}}
		c.Request = httptest.NewRequest(http.MethodPost, "/api/rides/"+rideID.Hex()+"/block-seat", bytes.NewBufferString(`{"seatIndex":2}`))
		c.Request.Header.Set("Content-Type", "application/json")

		ToggleBlockSeat(c)

		if w.Code != http.StatusConflict {
			t.Fatalf("ToggleBlockSeat status on ongoing ride = %d, want 409 (body=%s)", w.Code, w.Body.String())
		}
	})

	mt.Run("rejects blocking an already booked seat with 409", func(mt *mtest.T) {
		defer saveRideTestGlobals()()
		setupMockCollections(mt)

		driverID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "seatsTotal", Value: int32(7)},
				{Key: "manualBlockedSeats", Value: bson.A{}},
				{Key: "status", Value: "available"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch, bson.D{{Key: "n", Value: int32(1)}}),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", driverID)
		c.Params = gin.Params{{Key: "rideId", Value: rideID.Hex()}}
		c.Request = httptest.NewRequest(http.MethodPost, "/api/rides/"+rideID.Hex()+"/block-seat", bytes.NewBufferString(`{"seatIndex":2}`))
		c.Request.Header.Set("Content-Type", "application/json")

		ToggleBlockSeat(c)

		if w.Code != http.StatusConflict {
			t.Fatalf("ToggleBlockSeat status on booked seat = %d, want 409 (body=%s)", w.Code, w.Body.String())
		}
	})

	mt.Run("returns 404 when ride document does not exist", func(mt *mtest.T) {
		defer saveRideTestGlobals()()
		setupMockCollections(mt)

		driverID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", driverID)
		c.Params = gin.Params{{Key: "rideId", Value: rideID.Hex()}}
		c.Request = httptest.NewRequest(http.MethodPost, "/api/rides/"+rideID.Hex()+"/block-seat", bytes.NewBufferString(`{"seatIndex":2}`))
		c.Request.Header.Set("Content-Type", "application/json")

		ToggleBlockSeat(c)

		if w.Code != http.StatusNotFound {
			t.Fatalf("ToggleBlockSeat status on missing ride = %d, want 404 (body=%s)", w.Code, w.Body.String())
		}
	})

	mt.Run("unblocks blocked seat 5 on 5-seat ride via $pull and rejects out-of-range seatIndex", func(mt *mtest.T) {
		defer saveRideTestGlobals()()
		setupMockCollections(mt)

		driverID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()

		updatedRideDoc := bson.D{
			{Key: "_id", Value: rideID},
			{Key: "driverId", Value: driverID},
			{Key: "seatsTotal", Value: int32(5)},
			{Key: "manualBlockedSeats", Value: bson.A{}},
			{Key: "takenSeats", Value: bson.A{}},
			{Key: "route", Value: bson.A{"Haldwani", "Nainital"}},
			{Key: "status", Value: "available"},
		}

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "seatsTotal", Value: int32(5)},
				{Key: "manualBlockedSeats", Value: bson.A{int32(5)}},
				{Key: "status", Value: "available"},
			}),
			mtest.CreateSuccessResponse(bson.E{Key: "value", Value: updatedRideDoc}),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", driverID)
		c.Params = gin.Params{{Key: "rideId", Value: rideID.Hex()}}
		c.Request = httptest.NewRequest(http.MethodPost, "/api/rides/"+rideID.Hex()+"/block-seat", bytes.NewBufferString(`{"seatIndex":5}`))
		c.Request.Header.Set("Content-Type", "application/json")

		ToggleBlockSeat(c)

		if w.Code != http.StatusOK {
			t.Fatalf("ToggleBlockSeat unblock status = %d, want 200 (body=%s)", w.Code, w.Body.String())
		}
		var resp struct {
			ManualBlockedSeats []int `json:"manualBlockedSeats"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.ManualBlockedSeats == nil || len(resp.ManualBlockedSeats) != 0 {
			t.Fatalf("manualBlockedSeats = %#v, want non-nil []int{}", resp.ManualBlockedSeats)
		}

		// Out-of-range seatIndex (6 > seatsTotal=5) must fail with 400
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "seatsTotal", Value: int32(5)},
				{Key: "manualBlockedSeats", Value: bson.A{}},
				{Key: "status", Value: "available"},
			}),
		)
		w2 := httptest.NewRecorder()
		c2, _ := gin.CreateTestContext(w2)
		c2.Set("userId", driverID)
		c2.Params = gin.Params{{Key: "rideId", Value: rideID.Hex()}}
		c2.Request = httptest.NewRequest(http.MethodPost, "/api/rides/"+rideID.Hex()+"/block-seat", bytes.NewBufferString(`{"seatIndex":6}`))
		c2.Request.Header.Set("Content-Type", "application/json")

		ToggleBlockSeat(c2)

		if w2.Code != http.StatusBadRequest {
			t.Fatalf("ToggleBlockSeat seat 6 on 5-seat ride status = %d, want 400 (body=%s)", w2.Code, w2.Body.String())
		}
	})
}

func TestCreateRide_InitializesNonNullSeatArrays(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	mt.Run("inserts empty BSON arrays for manualBlockedSeats and takenSeats", func(mt *mtest.T) {
		defer saveRideTestGlobals()()
		setupMockCollections(mt)

		driverID := primitive.NewObjectID()
		mt.AddMockResponses(
			// 1. 10-minute gap FindOne -> no prior ride
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch),
			// 2. Driver FindOne -> verified driver
			mtest.CreateCursorResponse(0, mt.DB.Name()+".users", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: driverID},
				{Key: "name", Value: "Test Driver"},
				{Key: "role", Value: "driver"},
				{Key: "verification_status", Value: "verified"},
			}),
			// 3. ongoing CountDocuments (pre-tx) -> 0
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{{Key: "n", Value: int32(0)}}),
			// 4. geo_cache FindOne for synthetic dropoff ("Reema" pickup hits knownLocations without DB/HTTP)
			mtest.CreateCursorResponse(0, mt.DB.Name()+".geo_cache", mtest.FirstBatch),
			// 5. txOngoing CountDocuments (inside RunInTransaction) -> 0
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{{Key: "n", Value: int32(0)}}),
			// 6. retireOpenRidesInTx Find -> none
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch),
			// 7. InsertOne -> success
			mtest.CreateSuccessResponse(),
		)

		body := `{"pickup":"Reema","dropoff":"TestNonExistentStopXYZ999","vehicleModel":"Bolero","vehicleNumber":"UK04TA1111","departureTime":"09:00","date":"2026-12-01","seatsTotal":7,"pricePerSeat":250}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", driverID)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/rides", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")

		CreateRide(c)

		if w.Code != http.StatusCreated {
			t.Fatalf("CreateRide status = %d, want 201 (body=%s)", w.Code, w.Body.String())
		}

		var insertCmd bson.Raw
		for _, ev := range mt.GetAllStartedEvents() {
			if ev.CommandName == "insert" {
				insertCmd = ev.Command
				break
			}
		}
		if len(insertCmd) == 0 {
			t.Fatal("expected Mongo insert command to be recorded")
		}
		docsVal := insertCmd.Lookup("documents")
		elems, err := docsVal.Array().Elements()
		if err != nil || len(elems) != 1 {
			t.Fatalf("expected 1 inserted document, err=%v len=%d", err, len(elems))
		}
		doc := elems[0].Value().Document()
		if typ := doc.Lookup("manualBlockedSeats").Type; typ != bson.TypeArray {
			t.Fatalf("inserted manualBlockedSeats BSON type = %v, want TypeArray", typ)
		}
		if typ := doc.Lookup("takenSeats").Type; typ != bson.TypeArray {
			t.Fatalf("inserted takenSeats BSON type = %v, want TypeArray", typ)
		}
		if typ := doc.Lookup("route").Type; typ != bson.TypeArray {
			t.Fatalf("inserted route BSON type = %v, want TypeArray", typ)
		}
	})
}

func TestRideReadEndpoints_NonNullArraysAndSeatStates(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	mt.Run("GetRideDetails serializes legacy null arrays as []", func(mt *mtest.T) {
		defer saveRideTestGlobals()()
		setupMockCollections(mt)

		rideID := primitive.NewObjectID()
		driverID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "pickup", Value: "Haldwani"},
				{Key: "dropoff", Value: "Nainital"},
				{Key: "route", Value: primitive.Null{}},
				{Key: "takenSeats", Value: primitive.Null{}},
				{Key: "manualBlockedSeats", Value: primitive.Null{}},
				{Key: "seatsTotal", Value: int32(6)},
				{Key: "status", Value: "available"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "rideId", Value: rideID.Hex()}}
		c.Request = httptest.NewRequest(http.MethodGet, "/api/rides/"+rideID.Hex(), nil)

		GetRideDetails(c)

		if w.Code != http.StatusOK {
			t.Fatalf("GetRideDetails status = %d, want 200 (body=%s)", w.Code, w.Body.String())
		}
		raw := w.Body.String()
		for _, field := range []string{`"manualBlockedSeats":[]`, `"takenSeats":[]`, `"route":[]`} {
			if !strings.Contains(raw, field) {
				t.Fatalf("expected %s in response body, got %s", field, raw)
			}
		}
	})

	mt.Run("GetDriverRequests populates takenSeats and serializes null manualBlockedSeats as []", func(mt *mtest.T) {
		defer saveRideTestGlobals()()
		setupMockCollections(mt)

		driverID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()
		bookingID := primitive.NewObjectID()
		passengerID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "pickup", Value: "Haldwani"},
				{Key: "dropoff", Value: "Nainital"},
				{Key: "route", Value: bson.A{"Haldwani", "Nainital"}},
				{Key: "takenSeats", Value: primitive.Null{}},
				{Key: "manualBlockedSeats", Value: primitive.Null{}},
				{Key: "seatsTotal", Value: int32(6)},
				{Key: "status", Value: "available"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: bookingID},
				{Key: "rideId", Value: rideID},
				{Key: "passengerId", Value: passengerID},
				{Key: "type", Value: "seat"},
				{Key: "seatLayout", Value: bson.A{int32(3)}},
				{Key: "status", Value: "accepted"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".users", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: passengerID},
				{Key: "name", Value: "Passenger One"},
				{Key: "phone_number", Value: "9999999999"},
			}),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", driverID)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/rides/driver/requests", nil)

		GetDriverRequests(c)

		if w.Code != http.StatusOK {
			t.Fatalf("GetDriverRequests status = %d, want 200 (body=%s)", w.Code, w.Body.String())
		}
		var resp []struct {
			Ride struct {
				ManualBlockedSeats []int `json:"manualBlockedSeats"`
				TakenSeats         []int `json:"takenSeats"`
			} `json:"ride"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal GetDriverRequests response: %v", err)
		}
		if len(resp) != 1 || resp[0].Ride.ManualBlockedSeats == nil || len(resp[0].Ride.ManualBlockedSeats) != 0 {
			t.Fatalf("expected non-nil empty manualBlockedSeats, got %+v (raw=%s)", resp, w.Body.String())
		}
		if !slices.Equal(resp[0].Ride.TakenSeats, []int{3}) {
			t.Fatalf("expected ride.takenSeats=[3], got %v", resp[0].Ride.TakenSeats)
		}
		_ = mongo.ErrNoDocuments
	})

	mt.Run("GetRecentRides driver returns non-null manualBlockedSeats, pendingSeats, completedSeats", func(mt *mtest.T) {
		defer saveRideTestGlobals()()
		setupMockCollections(mt)

		driverID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "pickup", Value: "Haldwani"},
				{Key: "dropoff", Value: "Nainital"},
				{Key: "route", Value: bson.A{"Haldwani", "Nainital"}},
				{Key: "takenSeats", Value: primitive.Null{}},
				{Key: "manualBlockedSeats", Value: primitive.Null{}},
				{Key: "seatsTotal", Value: int32(7)},
				{Key: "status", Value: "available"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch,
				bson.D{
					{Key: "_id", Value: primitive.NewObjectID()},
					{Key: "rideId", Value: rideID},
					{Key: "type", Value: "seat"},
					{Key: "seatLayout", Value: bson.A{int32(2)}},
					{Key: "status", Value: "pending"},
				},
				bson.D{
					{Key: "_id", Value: primitive.NewObjectID()},
					{Key: "rideId", Value: rideID},
					{Key: "type", Value: "seat"},
					{Key: "seatLayout", Value: bson.A{int32(4)}},
					{Key: "status", Value: "accepted"},
				},
				bson.D{
					{Key: "_id", Value: primitive.NewObjectID()},
					{Key: "rideId", Value: rideID},
					{Key: "type", Value: "seat"},
					{Key: "seatLayout", Value: bson.A{int32(5)}},
					{Key: "status", Value: "completed"},
				},
			),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", driverID)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/rides/recent?role=driver", nil)

		GetRecentRides(c)

		if w.Code != http.StatusOK {
			t.Fatalf("GetRecentRides status = %d, want 200 (body=%s)", w.Code, w.Body.String())
		}
		var resp []struct {
			ManualBlockedSeats []int `json:"manualBlockedSeats"`
			TakenSeats         []int `json:"takenSeats"`
			PendingSeats       []int `json:"pendingSeats"`
			CompletedSeats     []int `json:"completedSeats"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal GetRecentRides response: %v", err)
		}
		if len(resp) != 1 || resp[0].ManualBlockedSeats == nil || len(resp[0].ManualBlockedSeats) != 0 {
			t.Fatalf("expected non-nil empty manualBlockedSeats, got %+v", resp)
		}
		if !slices.Equal(resp[0].PendingSeats, []int{2}) {
			t.Fatalf("pendingSeats = %v, want [2]", resp[0].PendingSeats)
		}
		if !slices.Equal(resp[0].CompletedSeats, []int{5}) {
			t.Fatalf("completedSeats = %v, want [5]", resp[0].CompletedSeats)
		}
		slices.Sort(resp[0].TakenSeats)
		if !slices.Equal(resp[0].TakenSeats, []int{2, 4}) {
			t.Fatalf("takenSeats = %v, want [2, 4]", resp[0].TakenSeats)
		}
	})

	mt.Run("GetRecentRides merges manualBlockedSeats with booked seats in takenSeats", func(mt *mtest.T) {
		defer saveRideTestGlobals()()
		setupMockCollections(mt)

		driverID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "pickup", Value: "Haldwani"},
				{Key: "dropoff", Value: "Nainital"},
				{Key: "route", Value: bson.A{"Haldwani", "Nainital"}},
				{Key: "takenSeats", Value: bson.A{}},
				{Key: "manualBlockedSeats", Value: bson.A{int32(1), int32(5)}},
				{Key: "seatsTotal", Value: int32(5)},
				{Key: "status", Value: "available"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch,
				bson.D{
					{Key: "_id", Value: primitive.NewObjectID()},
					{Key: "rideId", Value: rideID},
					{Key: "type", Value: "seat"},
					{Key: "seatLayout", Value: bson.A{int32(3)}},
					{Key: "status", Value: "accepted"},
				},
			),
		)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("userId", driverID)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/rides/recent?role=driver", nil)

		GetRecentRides(c)

		if w.Code != http.StatusOK {
			t.Fatalf("GetRecentRides status = %d, want 200 (body=%s)", w.Code, w.Body.String())
		}
		var resp []struct {
			ManualBlockedSeats []int `json:"manualBlockedSeats"`
			TakenSeats         []int `json:"takenSeats"`
			SeatsBooked        int   `json:"seatsBooked"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal GetRecentRides response: %v", err)
		}
		if len(resp) != 1 || !slices.Equal(resp[0].ManualBlockedSeats, []int{1, 5}) {
			t.Fatalf("manualBlockedSeats = %+v, want [1 5]", resp)
		}
		slices.Sort(resp[0].TakenSeats)
		if !slices.Equal(resp[0].TakenSeats, []int{1, 3, 5}) || resp[0].SeatsBooked != 3 {
			t.Fatalf("takenSeats=%v seatsBooked=%d, want [1 3 5] and 3", resp[0].TakenSeats, resp[0].SeatsBooked)
		}
	})
}
