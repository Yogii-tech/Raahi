package controllers

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"raahi-backend/config"
	"raahi-backend/models"
	"raahi-backend/utils"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var chatCollection *mongo.Collection

func InitializeChatCollection() {
	chatCollection = config.Database.Collection("chats")
}

func getChatUsersCollection() *mongo.Collection {
	if usersCollection != nil {
		return usersCollection
	}
	if userCollection != nil {
		return userCollection
	}
	if config.Database != nil {
		return config.Database.Collection("users")
	}
	return nil
}

// isAuthorizedForBookingChat returns true if callerID is either the booking's passenger or the ride's driver.
func isAuthorizedForBookingChat(callerID, passengerID, driverID primitive.ObjectID) bool {
	if callerID.IsZero() {
		return false
	}
	return callerID == passengerID || callerID == driverID
}

func loadAuthorizedBookingChat(
	ctx context.Context,
	callerID, bookingID primitive.ObjectID,
) (booking models.Booking, ride models.Ride, role string, errStatus int, errMsg string) {
	if bookingCollection == nil || rideCollection == nil {
		return booking, ride, "", http.StatusServiceUnavailable, "Database unavailable"
	}

	if err := bookingCollection.FindOne(ctx, bson.M{"_id": bookingID}).Decode(&booking); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return booking, ride, "", http.StatusNotFound, "Booking not found"
		}
		return booking, ride, "", config.DBErrorHTTPStatus(err), "Database error fetching booking"
	}

	if err := rideCollection.FindOne(
		ctx,
		bson.M{"_id": booking.RideID},
		options.FindOne().SetProjection(bson.M{
			"driverId":      1,
			"driverName":    1,
			"status":        1,
			"pickup":        1,
			"dropoff":       1,
			"departureTime": 1,
		}),
	).Decode(&ride); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return booking, ride, "", http.StatusNotFound, "Ride not found"
		}
		return booking, ride, "", config.DBErrorHTTPStatus(err), "Database error fetching ride"
	}

	if callerID == ride.DriverID {
		role = "driver"
	} else if callerID == booking.PassengerID {
		role = "passenger"
	}
	if !isAuthorizedForBookingChat(callerID, booking.PassengerID, ride.DriverID) || role == "" {
		return booking, ride, "", http.StatusForbidden, "Not authorized for this chat"
	}

	return booking, ride, role, 0, ""
}

func parseChatSinceParam(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t, true
	}
	if ms, err := strconv.ParseInt(trimmed, 10, 64); err == nil && ms > 0 {
		if ms > 1e12 {
			return time.UnixMilli(ms), true
		}
		return time.Unix(ms, 0), true
	}
	return time.Time{}, false
}

// GetMessages returns recent messages for a booking, validating the caller is party to the booking.
// Supports optional ?limit= (default 100, max 200) and ?since= (RFC3339/Unix) incremental fetch.
func GetMessages(c *gin.Context) {
	callerID := c.MustGet("userId").(primitive.ObjectID)
	bookingIDHex := c.Param("bookingId")
	bookingID, err := primitive.ObjectIDFromHex(bookingIDHex)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid booking ID"})
		return
	}

	limit, _ := parseQueryPagination(c, 100, 200, 0)
	sinceTime, hasSince := parseChatSinceParam(c.Query("since"))

	dbCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	_, _, _, errStatus, errMsg := loadAuthorizedBookingChat(dbCtx, callerID, bookingID)
	if errStatus != 0 {
		c.JSON(errStatus, gin.H{"error": errMsg})
		return
	}

	filter := bson.M{"bookingId": bookingID}
	var opts *options.FindOptions
	if hasSince {
		filter["createdAt"] = bson.M{"$gt": sinceTime}
		opts = options.Find().SetSort(bson.D{{Key: "createdAt", Value: 1}, {Key: "_id", Value: 1}}).SetLimit(limit)
	} else {
		// Fetch newest N messages descending, then reverse so client gets chronological order
		// without silently dropping messages past index 200.
		opts = options.Find().SetSort(bson.D{{Key: "createdAt", Value: -1}, {Key: "_id", Value: -1}}).SetLimit(limit)
	}

	cursor, err := chatCollection.Find(dbCtx, filter, opts)
	if err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch messages"})
		return
	}
	defer cursor.Close(dbCtx)

	var messages []models.ChatMessage
	if err := cursor.All(dbCtx, &messages); err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse messages"})
		return
	}
	if err := cursor.Err(); err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to read messages"})
		return
	}

	if !hasSince && len(messages) > 1 {
		for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
			messages[i], messages[j] = messages[j], messages[i]
		}
	}

	if messages == nil {
		messages = []models.ChatMessage{}
	}
	c.JSON(http.StatusOK, messages)
}

// SendMessage stores a new chat message for a booking.
func SendMessage(c *gin.Context) {
	callerID := c.MustGet("userId").(primitive.ObjectID)
	bookingIDHex := c.Param("bookingId")
	bookingID, err := primitive.ObjectIDFromHex(bookingIDHex)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid booking ID"})
		return
	}

	var body struct {
		Text string `json:"text" binding:"required,min=1,max=1000"`
	}
	if err := c.BindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Message text is required"})
		return
	}

	dbCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	booking, ride, role, errStatus, errMsg := loadAuthorizedBookingChat(dbCtx, callerID, bookingID)
	if errStatus != 0 {
		c.JSON(errStatus, gin.H{"error": errMsg})
		return
	}

	if booking.Status == string(models.BookingStatusRejected) || booking.Status == string(models.BookingStatusCancelled) {
		c.JSON(http.StatusConflict, gin.H{"error": "Cannot send messages for a " + booking.Status + " booking"})
		return
	}
	if ride.Status == string(models.RideStatusCancelled) {
		c.JSON(http.StatusConflict, gin.H{"error": "Cannot send messages for a cancelled ride"})
		return
	}

	// SECURITY: Sanitize HTML to prevent stored XSS
	sanitizedText := strings.ReplaceAll(body.Text, "<", "&lt;")
	sanitizedText = strings.ReplaceAll(sanitizedText, ">", "&gt;")

	msg := models.ChatMessage{
		BookingID: bookingID,
		SenderID:  callerID,
		Role:      role,
		Text:      sanitizedText,
		CreatedAt: time.Now(),
	}

	result, err := chatCollection.InsertOne(dbCtx, msg)
	if err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to send message"})
		return
	}

	msg.ID = result.InsertedID.(primitive.ObjectID)

	// Send notification to recipient asynchronously
	var recipientID primitive.ObjectID
	if role == "driver" {
		recipientID = booking.PassengerID
	} else {
		recipientID = ride.DriverID
	}
	notifText := body.Text
	if len(notifText) > 40 {
		notifText = notifText[:37] + "..."
	}
	rID := recipientID
	preview := notifText
	bHex := bookingIDHex
	utils.SubmitBackgroundTask(func(_ context.Context) {
		if nErr := CreateNotification(rID, "New Message", "💬 "+preview, "chat", bHex, nil); nErr != nil {
			log.Printf("[Chat] Failed to send chat notification to %s: %v", rID.Hex(), nErr)
		}
	})

	c.JSON(http.StatusCreated, msg)
}

// MarkMessagesRead marks all unread messages in a chat as read for the calling user.
func MarkMessagesRead(c *gin.Context) {
	callerID := c.MustGet("userId").(primitive.ObjectID)
	bookingIDHex := c.Param("bookingId")
	bookingID, err := primitive.ObjectIDFromHex(bookingIDHex)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid booking ID"})
		return
	}

	dbCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	_, _, _, errStatus, errMsg := loadAuthorizedBookingChat(dbCtx, callerID, bookingID)
	if errStatus != 0 {
		c.JSON(errStatus, gin.H{"error": errMsg})
		return
	}

	now := time.Now()
	// Mark all messages NOT sent by the caller as read (i.e. messages the other person sent)
	_, err = chatCollection.UpdateMany(
		dbCtx,
		bson.M{
			"bookingId": bookingID,
			"senderId":  bson.M{"$ne": callerID},
			"readAt":    nil,
		},
		bson.M{"$set": bson.M{"readAt": now}},
	)
	if err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to mark messages as read"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Messages marked as read"})
}

// GetChatContact returns the counterpart's name/phone and trip summary for a booking chat,
// allowing chat opened from notifications or deep links to render call & header metadata.
func GetChatContact(c *gin.Context) {
	rawCallerID, exists := c.Get("userId")
	callerID, ok := rawCallerID.(primitive.ObjectID)
	if !exists || !ok || callerID.IsZero() {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	bookingIDHex := c.Param("bookingId")
	bookingID, err := primitive.ObjectIDFromHex(bookingIDHex)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid booking ID"})
		return
	}

	dbCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	booking, ride, role, errStatus, errMsg := loadAuthorizedBookingChat(dbCtx, callerID, bookingID)
	if errStatus != 0 {
		c.JSON(errStatus, gin.H{"error": errMsg})
		return
	}

	var targetUserID primitive.ObjectID
	if role == "driver" {
		targetUserID = booking.PassengerID
	} else {
		targetUserID = ride.DriverID
	}

	var counterpart struct {
		Name        string `bson:"name"`
		PhoneNumber string `bson:"phone_number"`
	}
	if !targetUserID.IsZero() {
		usersCol := getChatUsersCollection()
		if usersCol == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Database unavailable"})
			return
		}
		if err := usersCol.FindOne(
			dbCtx,
			bson.M{"_id": targetUserID},
			options.FindOne().SetProjection(bson.M{"name": 1, "phone_number": 1}),
		).Decode(&counterpart); err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Database error fetching contact"})
			return
		}
	}

	var recipientName, recipientPhone string
	if role == "driver" {
		recipientName = strings.TrimSpace(counterpart.Name)
		if recipientName == "" {
			recipientName = strings.TrimSpace(booking.RecipientName)
		}
		if booking.Type == "parcel" {
			recipientPhone = strings.TrimSpace(booking.ContactNumber)
		}
		if recipientPhone == "" {
			recipientPhone = strings.TrimSpace(counterpart.PhoneNumber)
		}
	} else {
		recipientName = strings.TrimSpace(counterpart.Name)
		if recipientName == "" {
			recipientName = strings.TrimSpace(ride.DriverName)
		}
		recipientPhone = strings.TrimSpace(counterpart.PhoneNumber)
	}

	resolvedBookingID := booking.ID.Hex()
	if booking.ID.IsZero() {
		resolvedBookingID = bookingID.Hex()
	}

	c.JSON(http.StatusOK, gin.H{
		"bookingId":      resolvedBookingID,
		"type":           booking.Type,
		"recipientName":  recipientName,
		"recipientPhone": recipientPhone,
		"pickup":         ride.Pickup,
		"dropoff":        ride.Dropoff,
		"departureTime":  ride.DepartureTime,
	})
}
