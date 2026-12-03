package controllers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"raahi-backend/config"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func saveChatTestGlobals() func() {
	origDB := config.Database
	origBookings := bookingCollection
	origRides := rideCollection
	origUsers := usersCollection
	origUser := userCollection
	origChat := chatCollection
	return func() {
		config.Database = origDB
		bookingCollection = origBookings
		rideCollection = origRides
		usersCollection = origUsers
		userCollection = origUser
		chatCollection = origChat
	}
}

func setupChatMockCollections(mt *mtest.T) {
	config.Database = mt.DB
	bookingCollection = mt.DB.Collection("bookings")
	rideCollection = mt.DB.Collection("rides")
	usersCollection = mt.DB.Collection("users")
	userCollection = mt.DB.Collection("users")
	chatCollection = mt.DB.Collection("chats")
}

type chatContactResponse struct {
	BookingID      string `json:"bookingId"`
	Type           string `json:"type"`
	RecipientName  string `json:"recipientName"`
	RecipientPhone string `json:"recipientPhone"`
	Pickup         string `json:"pickup"`
	Dropoff        string `json:"dropoff"`
	DepartureTime  string `json:"departureTime"`
	Error          string `json:"error"`
}

func invokeGetChatContact(callerID primitive.ObjectID, bookingIDParam string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("userId", callerID)
	c.Params = gin.Params{{Key: "bookingId", Value: bookingIDParam}}
	c.Request = httptest.NewRequest(http.MethodGet, "/api/chat/"+bookingIDParam+"/contact", nil)
	GetChatContact(c)
	return w
}

func TestGetChatContact(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	mt.Run("driver gets passenger phone and ride metadata for seat booking", func(mt *mtest.T) {
		defer saveChatTestGlobals()()
		setupChatMockCollections(mt)

		driverID := primitive.NewObjectID()
		passengerID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()
		bookingID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: bookingID},
				{Key: "rideId", Value: rideID},
				{Key: "passengerId", Value: passengerID},
				{Key: "type", Value: "seat"},
				{Key: "status", Value: "accepted"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "driverName", Value: "Driver Ramesh"},
				{Key: "status", Value: "available"},
				{Key: "pickup", Value: "Haldwani"},
				{Key: "dropoff", Value: "Nainital"},
				{Key: "departureTime", Value: "08:30 AM"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".users", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: passengerID},
				{Key: "name", Value: "Passenger Priya"},
				{Key: "phone_number", Value: "9876543210"},
			}),
		)

		w := invokeGetChatContact(driverID, bookingID.Hex())
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
		}

		var resp chatContactResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.BookingID != bookingID.Hex() {
			t.Errorf("bookingId = %q, want %q", resp.BookingID, bookingID.Hex())
		}
		if resp.Type != "seat" {
			t.Errorf("type = %q, want seat", resp.Type)
		}
		if resp.RecipientName != "Passenger Priya" {
			t.Errorf("recipientName = %q, want Passenger Priya", resp.RecipientName)
		}
		if resp.RecipientPhone != "9876543210" {
			t.Errorf("recipientPhone = %q, want 9876543210", resp.RecipientPhone)
		}
		if resp.Pickup != "Haldwani" || resp.Dropoff != "Nainital" || resp.DepartureTime != "08:30 AM" {
			t.Errorf("unexpected ride metadata: %+v", resp)
		}
	})

	mt.Run("driver prefers parcel contactNumber and falls back to recipientName when passenger name empty", func(mt *mtest.T) {
		defer saveChatTestGlobals()()
		setupChatMockCollections(mt)

		driverID := primitive.NewObjectID()
		passengerID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()
		bookingID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: bookingID},
				{Key: "rideId", Value: rideID},
				{Key: "passengerId", Value: passengerID},
				{Key: "type", Value: "parcel"},
				{Key: "recipientName", Value: "Parcel Receiver"},
				{Key: "contactNumber", Value: " 9111222333 "},
				{Key: "status", Value: "accepted"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "driverName", Value: "Driver Ramesh"},
				{Key: "status", Value: "available"},
				{Key: "pickup", Value: "Almora"},
				{Key: "dropoff", Value: "Bageshwar"},
				{Key: "departureTime", Value: "10:00 AM"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".users", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: passengerID},
				{Key: "name", Value: ""},
				{Key: "phone_number", Value: "9999999999"},
			}),
		)

		w := invokeGetChatContact(driverID, bookingID.Hex())
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
		}

		var resp chatContactResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.Type != "parcel" {
			t.Errorf("type = %q, want parcel", resp.Type)
		}
		if resp.RecipientName != "Parcel Receiver" {
			t.Errorf("recipientName = %q, want Parcel Receiver", resp.RecipientName)
		}
		if resp.RecipientPhone != "9111222333" {
			t.Errorf("recipientPhone = %q, want 9111222333", resp.RecipientPhone)
		}
	})

	mt.Run("driver parcel falls back to passenger phone when contactNumber is empty", func(mt *mtest.T) {
		defer saveChatTestGlobals()()
		setupChatMockCollections(mt)

		driverID := primitive.NewObjectID()
		passengerID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()
		bookingID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: bookingID},
				{Key: "rideId", Value: rideID},
				{Key: "passengerId", Value: passengerID},
				{Key: "type", Value: "parcel"},
				{Key: "contactNumber", Value: "   "},
				{Key: "status", Value: "accepted"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "status", Value: "available"},
				{Key: "pickup", Value: "Kotdwar"},
				{Key: "dropoff", Value: "Pauri"},
				{Key: "departureTime", Value: "07:00 AM"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".users", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: passengerID},
				{Key: "name", Value: "Sender Amit"},
				{Key: "phone_number", Value: "9800001111"},
			}),
		)

		w := invokeGetChatContact(driverID, bookingID.Hex())
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
		}

		var resp chatContactResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.RecipientName != "Sender Amit" {
			t.Errorf("recipientName = %q, want Sender Amit", resp.RecipientName)
		}
		if resp.RecipientPhone != "9800001111" {
			t.Errorf("recipientPhone = %q, want 9800001111", resp.RecipientPhone)
		}
	})

	mt.Run("passenger gets driver phone and falls back to ride driverName when user name empty", func(mt *mtest.T) {
		defer saveChatTestGlobals()()
		setupChatMockCollections(mt)

		driverID := primitive.NewObjectID()
		passengerID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()
		bookingID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: bookingID},
				{Key: "rideId", Value: rideID},
				{Key: "passengerId", Value: passengerID},
				{Key: "type", Value: "seat"},
				{Key: "status", Value: "accepted"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "driverName", Value: "Ride Driver Vikram"},
				{Key: "status", Value: "ongoing"},
				{Key: "pickup", Value: "Dehradun"},
				{Key: "dropoff", Value: "Tehri"},
				{Key: "departureTime", Value: "09:15 AM"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".users", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: driverID},
				{Key: "name", Value: ""},
				{Key: "phone_number", Value: "9700002222"},
			}),
		)

		w := invokeGetChatContact(passengerID, bookingID.Hex())
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", w.Code, w.Body.String())
		}

		var resp chatContactResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.RecipientName != "Ride Driver Vikram" {
			t.Errorf("recipientName = %q, want Ride Driver Vikram", resp.RecipientName)
		}
		if resp.RecipientPhone != "9700002222" {
			t.Errorf("recipientPhone = %q, want 9700002222", resp.RecipientPhone)
		}
		if resp.Pickup != "Dehradun" || resp.Dropoff != "Tehri" || resp.DepartureTime != "09:15 AM" {
			t.Errorf("unexpected ride metadata: %+v", resp)
		}
	})

	mt.Run("unauthorized caller receives 403", func(mt *mtest.T) {
		defer saveChatTestGlobals()()
		setupChatMockCollections(mt)

		driverID := primitive.NewObjectID()
		passengerID := primitive.NewObjectID()
		outsiderID := primitive.NewObjectID()
		rideID := primitive.NewObjectID()
		bookingID := primitive.NewObjectID()

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: bookingID},
				{Key: "rideId", Value: rideID},
				{Key: "passengerId", Value: passengerID},
				{Key: "type", Value: "seat"},
				{Key: "status", Value: "accepted"},
			}),
			mtest.CreateCursorResponse(0, mt.DB.Name()+".rides", mtest.FirstBatch, bson.D{
				{Key: "_id", Value: rideID},
				{Key: "driverId", Value: driverID},
				{Key: "status", Value: "available"},
			}),
		)

		w := invokeGetChatContact(outsiderID, bookingID.Hex())
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body=%s)", w.Code, w.Body.String())
		}
	})

	mt.Run("invalid booking id receives 400", func(mt *mtest.T) {
		defer saveChatTestGlobals()()
		setupChatMockCollections(mt)

		w := invokeGetChatContact(primitive.NewObjectID(), "not-a-valid-objectid")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body=%s)", w.Code, w.Body.String())
		}
	})

	mt.Run("missing booking receives 404", func(mt *mtest.T) {
		defer saveChatTestGlobals()()
		setupChatMockCollections(mt)

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, mt.DB.Name()+".bookings", mtest.FirstBatch),
		)

		w := invokeGetChatContact(primitive.NewObjectID(), primitive.NewObjectID().Hex())
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (body=%s)", w.Code, w.Body.String())
		}
	})
}
