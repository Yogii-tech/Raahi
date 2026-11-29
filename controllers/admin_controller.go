package controllers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"raahi-backend/config"
	"raahi-backend/middleware"
	"raahi-backend/models"
	"raahi-backend/services"
	"raahi-backend/utils"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

const adminStatsCacheTTL = 15 * time.Second

var (
	adminStatsMu        sync.RWMutex
	adminStatsCached    gin.H
	adminStatsExpiresAt time.Time
	adminStatsFlight    singleflight.Group
)

func clearAdminStatsCache() {
	adminStatsMu.Lock()
	adminStatsCached = nil
	adminStatsExpiresAt = time.Time{}
	adminStatsMu.Unlock()
}

const adminSearchScanLimit = int64(1000)

func parseAdminSearchQuery(c *gin.Context) (string, bool) {
	if c == nil {
		return "", true
	}
	q := strings.TrimSpace(c.Query("q"))
	if q == "" {
		q = strings.TrimSpace(c.Query("search"))
	}
	if len(q) > 200 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Search query too long"})
		return "", false
	}
	return q, true
}

func filterAndSortByAdminQuery[T any](items []T, query string, fieldsFn func(T) []string) []T {
	if strings.TrimSpace(query) == "" {
		return items
	}
	type scoredItem struct {
		item  T
		score float64
	}
	matched := make([]scoredItem, 0, len(items))
	for _, it := range items {
		if ok, score := services.ScoreAdminQuery(query, fieldsFn(it)...); ok {
			matched = append(matched, scoredItem{item: it, score: score})
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		return matched[i].score > matched[j].score
	})
	out := make([]T, len(matched))
	for i := range matched {
		out[i] = matched[i].item
	}
	return out
}

func paginateAdminSlice[T any](items []T, limit, offset int64) []T {
	if len(items) == 0 {
		return []T{}
	}
	start := int(offset)
	if start < 0 {
		start = 0
	}
	if start >= len(items) {
		return []T{}
	}
	end := len(items)
	if limit > 0 && start+int(limit) < end {
		end = start + int(limit)
	}
	return items[start:end]
}

type adminFacetCountRow struct {
	Count int64 `bson:"count"`
}

type adminFacetKeyCount struct {
	ID    string `bson:"_id"`
	Count int64  `bson:"count"`
}

type adminMonthlyCount struct {
	ID struct {
		Year  int `bson:"year"`
		Month int `bson:"month"`
	} `bson:"_id"`
	Count int64 `bson:"count"`
}

type ridesStatsFacetResult struct {
	Total        []adminFacetCountRow `bson:"total"`
	ByStatus     []adminFacetKeyCount `bson:"byStatus"`
	UniqueRoutes []adminFacetCountRow `bson:"uniqueRoutes"`
	MonthlyTrend []adminMonthlyCount  `bson:"monthlyTrend"`
}

type bookingsStatsFacetResult struct {
	Total           []adminFacetCountRow `bson:"total"`
	ByStatus        []adminFacetKeyCount `bson:"byStatus"`
	ParcelsByStatus []adminFacetKeyCount `bson:"parcelsByStatus"`
}

type usersStatsFacetResult struct {
	Total  []adminFacetCountRow `bson:"total"`
	ByRole []adminFacetKeyCount `bson:"byRole"`
}

func buildMonthlyTrendRows(now time.Time, rows []adminMonthlyCount) []map[string]interface{} {
	byYM := make(map[[2]int]int64, len(rows))
	for _, r := range rows {
		byYM[[2]int{r.ID.Year, r.ID.Month}] = r.Count
	}
	monthlyTrend := make([]map[string]interface{}, 6)
	for i := 5; i >= 0; i-- {
		monthStart := time.Date(now.Year(), now.Month()-time.Month(i), 1, 0, 0, 0, 0, time.UTC)
		count := byYM[[2]int{monthStart.Year(), int(monthStart.Month())}]
		monthlyTrend[5-i] = map[string]interface{}{
			"month": monthStart.Format("Jan"),
			"count": count,
			"rides": count,
		}
	}
	return monthlyTrend
}

func firstFacetCount(rows []adminFacetCountRow) int64 {
	if len(rows) == 0 {
		return 0
	}
	return rows[0].Count
}

func assembleAdminStatsPayload(
	now time.Time,
	ridesFacet ridesStatsFacetResult,
	bookingsFacet bookingsStatsFacetResult,
	usersFacet usersStatsFacetResult,
) gin.H {
	rideStatusMap := make(map[string]int64, len(ridesFacet.ByStatus))
	for _, row := range ridesFacet.ByStatus {
		rideStatusMap[row.ID] = row.Count
	}

	bookingStatusMap := make(map[string]int64, len(bookingsFacet.ByStatus))
	for _, row := range bookingsFacet.ByStatus {
		bookingStatusMap[row.ID] = row.Count
	}

	var totalParcels, pendingParcels, shippedParcels int64
	for _, row := range bookingsFacet.ParcelsByStatus {
		totalParcels += row.Count
		switch row.ID {
		case string(models.BookingStatusPending):
			pendingParcels = row.Count
		case string(models.BookingStatusAccepted):
			shippedParcels = row.Count
		}
	}

	userRoleMap := make(map[string]int64, len(usersFacet.ByRole))
	for _, row := range usersFacet.ByRole {
		userRoleMap[row.ID] = row.Count
	}

	monthlyTrend := buildMonthlyTrendRows(now, ridesFacet.MonthlyTrend)

	return gin.H{
		"rides": bson.M{
			"total":     firstFacetCount(ridesFacet.Total),
			"available": rideStatusMap[string(models.RideStatusAvailable)],
			"ongoing":   rideStatusMap[string(models.RideStatusOngoing)],
			"completed": rideStatusMap[string(models.RideStatusCompleted)],
			"cancelled": rideStatusMap[string(models.RideStatusCancelled)],
		},
		"bookings": bson.M{
			"total":     firstFacetCount(bookingsFacet.Total),
			"pending":   bookingStatusMap[string(models.BookingStatusPending)],
			"accepted":  bookingStatusMap[string(models.BookingStatusAccepted)],
			"rejected":  bookingStatusMap[string(models.BookingStatusRejected)],
			"completed": bookingStatusMap[string(models.BookingStatusCompleted)],
			"cancelled": bookingStatusMap[string(models.BookingStatusCancelled)],
		},
		"parcels": bson.M{
			"total":   totalParcels,
			"pending": pendingParcels,
			"shipped": shippedParcels,
		},
		"users": bson.M{
			"total":      firstFacetCount(usersFacet.Total),
			"drivers":    userRoleMap["driver"],
			"passengers": userRoleMap["passenger"],
		},
		"routes":       firstFacetCount(ridesFacet.UniqueRoutes),
		"trends":       monthlyTrend,
		"monthlyTrend": monthlyTrend,
	}
}

func computeAdminStats(ctx context.Context, now time.Time) (gin.H, error) {
	ridesCol := secondaryReadCollection("rides")
	bookingsCol := secondaryReadCollection("bookings")
	usersCol := secondaryReadCollection("users")
	if ridesCol == nil || bookingsCol == nil || usersCol == nil {
		return nil, errDatabaseUnavailable
	}

	sixMonthsStart := time.Date(now.Year(), now.Month()-5, 1, 0, 0, 0, 0, time.UTC)
	currentMonthEnd := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Nanosecond)

	var (
		ridesFacet    ridesStatsFacetResult
		bookingsFacet bookingsStatsFacetResult
		usersFacet    usersStatsFacetResult
	)

	g, gCtx := errgroup.WithContext(ctx)

	g.Go(func() error {
		pipeline := mongo.Pipeline{
			{{Key: "$facet", Value: bson.M{
				"total": bson.A{bson.M{"$count": "count"}},
				"byStatus": bson.A{
					bson.M{"$group": bson.M{"_id": "$status", "count": bson.M{"$sum": 1}}},
				},
				"uniqueRoutes": bson.A{
					bson.M{"$group": bson.M{"_id": bson.M{"pickup": "$pickup", "dropoff": "$dropoff"}}},
					bson.M{"$count": "count"},
				},
				"monthlyTrend": bson.A{
					bson.M{"$match": bson.M{"createdAt": bson.M{"$gte": sixMonthsStart, "$lte": currentMonthEnd}}},
					bson.M{"$group": bson.M{
						"_id":   bson.M{"year": bson.M{"$year": "$createdAt"}, "month": bson.M{"$month": "$createdAt"}},
						"count": bson.M{"$sum": 1},
					}},
				},
			}}},
		}
		cursor, err := ridesCol.Aggregate(gCtx, pipeline)
		if err != nil {
			return err
		}
		var out []ridesStatsFacetResult
		if err := decodeCursorAll(gCtx, cursor, &out); err != nil {
			return err
		}
		if len(out) > 0 {
			ridesFacet = out[0]
		}
		return nil
	})

	g.Go(func() error {
		pipeline := mongo.Pipeline{
			{{Key: "$facet", Value: bson.M{
				"total": bson.A{bson.M{"$count": "count"}},
				"byStatus": bson.A{
					bson.M{"$group": bson.M{"_id": "$status", "count": bson.M{"$sum": 1}}},
				},
				"parcelsByStatus": bson.A{
					bson.M{"$match": bson.M{"type": "parcel"}},
					bson.M{"$group": bson.M{"_id": "$status", "count": bson.M{"$sum": 1}}},
				},
			}}},
		}
		cursor, err := bookingsCol.Aggregate(gCtx, pipeline)
		if err != nil {
			return err
		}
		var out []bookingsStatsFacetResult
		if err := decodeCursorAll(gCtx, cursor, &out); err != nil {
			return err
		}
		if len(out) > 0 {
			bookingsFacet = out[0]
		}
		return nil
	})

	g.Go(func() error {
		pipeline := mongo.Pipeline{
			{{Key: "$facet", Value: bson.M{
				"total": bson.A{bson.M{"$count": "count"}},
				"byRole": bson.A{
					bson.M{"$match": bson.M{"role": bson.M{"$in": []string{"driver", "passenger"}}}},
					bson.M{"$group": bson.M{"_id": "$role", "count": bson.M{"$sum": 1}}},
				},
			}}},
		}
		cursor, err := usersCol.Aggregate(gCtx, pipeline)
		if err != nil {
			return err
		}
		var out []usersStatsFacetResult
		if err := decodeCursorAll(gCtx, cursor, &out); err != nil {
			return err
		}
		if len(out) > 0 {
			usersFacet = out[0]
		}
		return nil
	})

	if err := g.Wait(); err != nil {
		return nil, err
	}
	return assembleAdminStatsPayload(now, ridesFacet, bookingsFacet, usersFacet), nil
}

// AdminStats returns aggregated dashboard KPIs computed via 3 parallel $facet aggregations
// on SecondaryPreferred with a short 15s L1 cache and singleflight coalescing.
func AdminStats(c *gin.Context) {
	now := time.Now()
	adminStatsMu.RLock()
	if adminStatsCached != nil && now.Before(adminStatsExpiresAt) {
		cached := adminStatsCached
		adminStatsMu.RUnlock()
		c.JSON(http.StatusOK, cached)
		return
	}
	adminStatsMu.RUnlock()

	ch := adminStatsFlight.DoChan("admin_stats", func() (interface{}, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		payload, err := computeAdminStats(ctx, time.Now())
		if err != nil {
			return nil, err
		}
		adminStatsMu.Lock()
		adminStatsCached = payload
		adminStatsExpiresAt = time.Now().Add(adminStatsCacheTTL)
		adminStatsMu.Unlock()
		return payload, nil
	})

	select {
	case <-c.Request.Context().Done():
		c.JSON(http.StatusRequestTimeout, gin.H{"error": "Request cancelled"})
		return
	case res := <-ch:
		if res.Err != nil {
			if errors.Is(res.Err, errDatabaseUnavailable) {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Database unavailable"})
				return
			}
			c.JSON(config.DBErrorHTTPStatus(res.Err), gin.H{"error": "Failed to compute admin statistics"})
			return
		}
		c.JSON(http.StatusOK, res.Val.(gin.H))
	}
}

type adminParcelRow struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	Sender        string `json:"sender"`
	Recipient     string `json:"recipient"`
	Pickup        string `json:"pickup"`
	Dropoff       string `json:"dropoff"`
	Status        string `json:"status"`
	Price         string `json:"price"`
	Date          string `json:"date"`
	ContactNumber string `json:"contactNumber"`
}

// AdminParcels returns a list of parcel bookings for the admin dashboard.
func AdminParcels(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	bookingsCol := requireReadCollection(c, "bookings", nil)
	if bookingsCol == nil {
		return
	}

	searchQuery, okQuery := parseAdminSearchQuery(c)
	if !okQuery {
		return
	}

	limit, offset := parseQueryPagination(c, 100, 200, 10000)
	queryLimit, queryOffset := limit, offset
	if searchQuery != "" {
		queryLimit = adminSearchScanLimit
		queryOffset = 0
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "createdAt", Value: -1}}).
		SetSkip(queryOffset).
		SetLimit(queryLimit).
		SetProjection(bson.M{
			"_id": 1, "passengerId": 1, "parcelSize": 1, "recipientName": 1,
			"pickup": 1, "dropoff": 1, "status": 1, "price": 1, "createdAt": 1, "contactNumber": 1,
		})

	cursor, err := bookingsCol.Find(
		ctx,
		bson.M{"type": "parcel"},
		opts,
	)
	if err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch parcels"})
		return
	}

	var parcels []models.Booking
	if err := decodeCursorAll(ctx, cursor, &parcels); err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse parcels"})
		return
	}

	// PERF: Load all senders in ONE query instead of one query per parcel (N+1).
	senderIDs := make([]primitive.ObjectID, 0, len(parcels))
	seenSender := make(map[primitive.ObjectID]bool, len(parcels))
	for _, p := range parcels {
		if !seenSender[p.PassengerID] {
			seenSender[p.PassengerID] = true
			senderIDs = append(senderIDs, p.PassengerID)
		}
	}
	senderNames := make(map[primitive.ObjectID]string, len(senderIDs))
	if len(senderIDs) > 0 {
		usersCol := requireReadCollection(c, "users", nil)
		if usersCol == nil {
			return
		}
		sCursor, sErr := usersCol.Find(ctx,
			bson.M{"_id": bson.M{"$in": senderIDs}},
			options.Find().SetProjection(bson.M{"name": 1}),
		)
		if sErr != nil {
			c.JSON(config.DBErrorHTTPStatus(sErr), gin.H{"error": "Failed to fetch parcel senders"})
			return
		}
		if sCursor != nil {
			defer sCursor.Close(ctx)
			var senders []struct {
				ID   primitive.ObjectID `bson:"_id"`
				Name string             `bson:"name"`
			}
			if err := sCursor.All(ctx, &senders); err != nil {
				c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse parcel senders"})
				return
			}
			for _, s := range senders {
				senderNames[s.ID] = s.Name
			}
		}
	}

	var result []adminParcelRow
	for _, p := range parcels {
		sender := struct{ Name string }{Name: senderNames[p.PassengerID]}

		result = append(result, adminParcelRow{
			ID:            "RA-P-" + p.ID.Hex()[len(p.ID.Hex())-4:],
			Type:          p.ParcelSize,
			Sender:        sender.Name,
			Recipient:     p.RecipientName,
			Pickup:        p.Pickup,
			Dropoff:       p.Dropoff,
			Status:        p.Status,
			Price:         p.Price,
			Date:          p.CreatedAt.Format("Jan 2, 2006"),
			ContactNumber: p.ContactNumber,
		})
	}

	if searchQuery != "" {
		result = filterAndSortByAdminQuery(result, searchQuery, func(row adminParcelRow) []string {
			return []string{
				row.ID,
				row.Type,
				row.Sender,
				row.Recipient,
				row.Pickup,
				row.Dropoff,
				row.Pickup + " → " + row.Dropoff,
				row.Status,
				row.ContactNumber,
			}
		})
		result = paginateAdminSlice(result, limit, offset)
	}

	if result == nil {
		result = []adminParcelRow{}
	}
	c.JSON(http.StatusOK, result)
}

type adminUserRow struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Phone      string `json:"phone"`
	Role       string `json:"role"`
	JoinedAt   string `json:"joinedAt"`
	TotalRides int64  `json:"totalRides"`
}

// AdminUsersList returns registered users with role, join date and ride count.
func AdminUsersList(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	usersCol := requireReadCollection(c, "users", nil)
	if usersCol == nil {
		return
	}

	searchQuery, okQuery := parseAdminSearchQuery(c)
	if !okQuery {
		return
	}

	limit, offset := parseQueryPagination(c, 200, 500, 20000)
	queryLimit, queryOffset := limit, offset
	if searchQuery != "" {
		queryLimit = adminSearchScanLimit
		queryOffset = 0
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "_id", Value: -1}}).
		SetSkip(queryOffset).
		SetLimit(queryLimit).
		SetProjection(bson.M{"_id": 1, "name": 1, "phone_number": 1, "role": 1, "location": 1})

	cursor, err := usersCol.Find(
		ctx,
		bson.M{},
		opts,
	)
	if err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch users"})
		return
	}

	var users []models.User
	if err := decodeCursorAll(ctx, cursor, &users); err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse users"})
		return
	}

	if searchQuery != "" {
		users = filterAndSortByAdminQuery(users, searchQuery, func(u models.User) []string {
			return []string{u.ID.Hex(), u.Name, u.PhoneNumber, u.Role, u.Location}
		})
		users = paginateAdminSlice(users, limit, offset)
	}

	// PERF: Batch count driver rides and passenger bookings using Mongo aggregation
	// instead of executing N+1 queries in a loop.
	driverIDs := make([]primitive.ObjectID, 0)
	passengerIDs := make([]primitive.ObjectID, 0)
	for _, u := range users {
		if u.Role == "driver" {
			driverIDs = append(driverIDs, u.ID)
		} else {
			passengerIDs = append(passengerIDs, u.ID)
		}
	}

	driverRideCounts := make(map[primitive.ObjectID]int64)
	if len(driverIDs) > 0 {
		ridesCol := requireReadCollection(c, "rides", nil)
		if ridesCol == nil {
			return
		}
		pipeline := mongo.Pipeline{
			{{Key: "$match", Value: bson.M{"driverId": bson.M{"$in": driverIDs}}}},
			{{Key: "$group", Value: bson.M{"_id": "$driverId", "count": bson.M{"$sum": 1}}}},
		}
		dCursor, dErr := ridesCol.Aggregate(ctx, pipeline)
		if dErr != nil {
			c.JSON(config.DBErrorHTTPStatus(dErr), gin.H{"error": "Failed to aggregate driver ride counts"})
			return
		}
		var dResults []struct {
			ID    primitive.ObjectID `bson:"_id"`
			Count int64              `bson:"count"`
		}
		if err := decodeCursorAll(ctx, dCursor, &dResults); err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to decode driver ride counts"})
			return
		}
		for _, res := range dResults {
			driverRideCounts[res.ID] = res.Count
		}
	}

	passengerBookingCounts := make(map[primitive.ObjectID]int64)
	if len(passengerIDs) > 0 {
		bookingsCol := requireReadCollection(c, "bookings", nil)
		if bookingsCol == nil {
			return
		}
		pipeline := mongo.Pipeline{
			{{Key: "$match", Value: bson.M{"passengerId": bson.M{"$in": passengerIDs}}}},
			{{Key: "$group", Value: bson.M{"_id": "$passengerId", "count": bson.M{"$sum": 1}}}},
		}
		pCursor, pErr := bookingsCol.Aggregate(ctx, pipeline)
		if pErr != nil {
			c.JSON(config.DBErrorHTTPStatus(pErr), gin.H{"error": "Failed to aggregate passenger booking counts"})
			return
		}
		var pResults []struct {
			ID    primitive.ObjectID `bson:"_id"`
			Count int64              `bson:"count"`
		}
		if err := decodeCursorAll(ctx, pCursor, &pResults); err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to decode passenger booking counts"})
			return
		}
		for _, res := range pResults {
			passengerBookingCounts[res.ID] = res.Count
		}
	}

	var result []adminUserRow
	for _, u := range users {
		totalRides := int64(0)
		if u.Role == "driver" {
			totalRides = driverRideCounts[u.ID]
		} else {
			totalRides = passengerBookingCounts[u.ID]
		}

		result = append(result, adminUserRow{
			ID:         u.ID.Hex(),
			Name:       u.Name,
			Phone:      u.PhoneNumber,
			Role:       u.Role,
			JoinedAt:   u.ID.Timestamp().Format("Jan 2, 2006"),
			TotalRides: totalRides,
		})
	}

	if result == nil {
		result = []adminUserRow{}
	}
	c.JSON(http.StatusOK, result)
}

const adminForceCleanupMinGrace = 15 * time.Minute

func incompleteUserCleanupCutoff(force bool, now time.Time) time.Time {
	if force {
		return now.Add(-adminForceCleanupMinGrace)
	}
	return now.Add(-24 * time.Hour)
}

func callerAdminID(c *gin.Context) primitive.ObjectID {
	if c == nil {
		return primitive.NilObjectID
	}
	if val, ok := c.Get("userId"); ok {
		if oid, ok := val.(primitive.ObjectID); ok {
			return oid
		}
	}
	return primitive.NilObjectID
}

// AdminCleanupIncompleteUsers deletes abandoned registrations (missing name or role)
// while always excluding admin accounts, users with rides/bookings, and enforcing
// a minimum grace window even when force=true.
func AdminCleanupIncompleteUsers(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	force := c.Query("force") == "true"
	cutoff := incompleteUserCleanupCutoff(force, time.Now())

	deletedCount, err := purgeIncompleteUsers(ctx, cutoff)
	if err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to delete incomplete user registrations"})
		return
	}

	if deletedCount > 0 {
		NotifyAdminsAsync(AdminNotificationInput{
			Title:          "Incomplete Users Cleaned Up",
			Message:        fmt.Sprintf("Purged %d abandoned user registration(s).", deletedCount),
			Type:           models.NotifTypeIncompleteUsersCleaned,
			Category:       models.NotifCategorySystem,
			TargetView:     models.AdminViewAdminUsers,
			ExcludeAdminID: callerAdminID(c),
			Metadata: map[string]string{
				"deletedCount": fmt.Sprintf("%d", deletedCount),
			},
		})
	}

	log.Printf("[ADMIN CLEANUP] Deleted %d incomplete user records (force=%v)", deletedCount, force)
	c.JSON(http.StatusOK, gin.H{
		"message":      "Incomplete registrations cleaned up successfully",
		"deletedCount": deletedCount,
	})
}

func buildAdminPriceAddFieldsStage() bson.D {
	return bson.D{{Key: "$addFields", Value: bson.M{
		"_parsedPrice": bson.M{
			"$regexFind": bson.M{
				"input": bson.M{
					"$replaceAll": bson.M{
						"input": bson.M{
							"$convert": bson.M{
								"input":   "$price",
								"to":      "string",
								"onError": "0",
								"onNull":  "0",
							},
						},
						"find":        ",",
						"replacement": "",
					},
				},
				"regex": `[0-9]+(\.[0-9]+)?`,
			},
		},
	}}}
}

func buildAdminNumericPriceExpr() bson.M {
	return bson.M{
		"$toDouble": bson.M{
			"$ifNull": []interface{}{"$_parsedPrice.match", "0"},
		},
	}
}

// AdminReports generates and streams a CSV report for the given type using
// MongoDB aggregation pipelines on SecondaryPreferred instead of loading all docs into RAM.
func AdminReports(c *gin.Context) {
	reportType := c.Param("type")
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()

	bookingsCol := secondaryReadCollection("bookings")
	if bookingsCol == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Database unavailable"})
		return
	}
	activeStatuses := []string{string(models.BookingStatusAccepted), string(models.BookingStatusCompleted)}

	switch reportType {
	case "daily_bookings":
		since := time.Now().AddDate(0, 0, -30)
		opts := options.Find().
			SetSort(bson.D{{Key: "createdAt", Value: -1}}).
			SetLimit(10000).
			SetBatchSize(1000).
			SetProjection(bson.M{"_id": 1, "createdAt": 1, "pickup": 1, "dropoff": 1, "type": 1, "status": 1})
		cursor, err := bookingsCol.Find(ctx, bson.M{"createdAt": bson.M{"$gte": since}}, opts)
		if err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch bookings report"})
			return
		}
		defer cursor.Close(ctx)

		var out strings.Builder
		out.WriteString("BookingID,Date,Route,Type,Status\n")
		for cursor.Next(ctx) {
			var b models.Booking
			if err := cursor.Decode(&b); err != nil {
				c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse bookings report"})
				return
			}
			routeStr := sanitizeCSV(fmt.Sprintf("%s → %s", b.Pickup, b.Dropoff))
			fmt.Fprintf(&out, "%s,%s,%s,%s,%s\n", b.ID.Hex(), b.CreatedAt.Format("2006-01-02"), routeStr, sanitizeCSV(b.Type), sanitizeCSV(b.Status))
		}
		if err := cursor.Err(); err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to read bookings report"})
			return
		}
		c.Header("Content-Type", "text/csv")
		c.Header("Content-Disposition", `attachment; filename="daily_bookings.csv"`)
		c.String(http.StatusOK, out.String())

	case "revenue":
		pipeline := mongo.Pipeline{
			{{Key: "$match", Value: bson.M{"status": bson.M{"$in": activeStatuses}}}},
			buildAdminPriceAddFieldsStage(),
			{{Key: "$group", Value: bson.M{
				"_id":   bson.M{"pickup": "$pickup", "dropoff": "$dropoff"},
				"count": bson.M{"$sum": 1},
				"total": bson.M{"$sum": buildAdminNumericPriceExpr()},
			}}},
			{{Key: "$sort", Value: bson.D{{Key: "total", Value: -1}}}},
		}
		cursor, err := bookingsCol.Aggregate(ctx, pipeline)
		if err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch revenue report"})
			return
		}
		var rows []struct {
			ID struct {
				Pickup  string `bson:"pickup"`
				Dropoff string `bson:"dropoff"`
			} `bson:"_id"`
			Count int     `bson:"count"`
			Total float64 `bson:"total"`
		}
		if err := decodeCursorAll(ctx, cursor, &rows); err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse revenue report"})
			return
		}

		var out strings.Builder
		out.WriteString("Route,Bookings,Revenue (₹)\n")
		for _, r := range rows {
			routeKey := fmt.Sprintf("%s → %s", r.ID.Pickup, r.ID.Dropoff)
			fmt.Fprintf(&out, "%s,%d,%.2f\n", sanitizeCSV(routeKey), r.Count, r.Total)
		}
		c.Header("Content-Type", "text/csv")
		c.Header("Content-Disposition", `attachment; filename="revenue.csv"`)
		c.String(http.StatusOK, out.String())

	case "payouts":
		pipeline := mongo.Pipeline{
			{{Key: "$match", Value: bson.M{"status": bson.M{"$in": activeStatuses}}}},
			buildAdminPriceAddFieldsStage(),
			{{Key: "$group", Value: bson.M{
				"_id":   "$rideId",
				"total": bson.M{"$sum": buildAdminNumericPriceExpr()},
			}}},
			{{Key: "$sort", Value: bson.D{{Key: "total", Value: -1}}}},
		}
		cursor, err := bookingsCol.Aggregate(ctx, pipeline)
		if err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch payouts report"})
			return
		}
		var rows []struct {
			RideID primitive.ObjectID `bson:"_id"`
			Total  float64            `bson:"total"`
		}
		if err := decodeCursorAll(ctx, cursor, &rows); err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse payouts report"})
			return
		}

		var out strings.Builder
		out.WriteString("RideID,Status,TotalPayout (₹)\n")
		for _, r := range rows {
			fmt.Fprintf(&out, "%s,Pending,%.2f\n", r.RideID.Hex(), r.Total)
		}
		c.Header("Content-Type", "text/csv")
		c.Header("Content-Disposition", `attachment; filename="payouts.csv"`)
		c.String(http.StatusOK, out.String())

	default:
		c.String(http.StatusBadRequest, "Unknown report type")
	}
}

var priceRegex = regexp.MustCompile(`[0-9]+(\.[0-9]+)?`)

func parsePriceFloat(s string) float64 {
	match := priceRegex.FindString(s)
	if match == "" {
		return 0
	}
	v, _ := strconv.ParseFloat(match, 64)
	return v
}


// sanitizeCSV prevents CSV injection attacks by escaping dangerous cell prefixes.
// If a cell starts with =, +, -, @, tab, or carriage return, Excel may interpret
// it as a formula — prepend a single quote to neutralise it.
func sanitizeCSV(s string) string {
	if len(s) > 0 {
		switch s[0] {
		case '=', '+', '-', '@', '\t', '\r':
			s = "'" + s
		}
	}
	return "\"" + strings.ReplaceAll(s, "\"", "\"\"") + "\""
}
func itoa(v int) string           { return fmt.Sprintf("%d", v) }
func fmtFloat(f float64) string   { return fmt.Sprintf("%.2f", f) }

type adminBookingRow struct {
	ID             string `json:"id"`
	BookingID      string `json:"bookingId"`
	PassengerName  string `json:"passengerName"`
	PassengerPhone string `json:"passengerPhone"`
	DriverName     string `json:"driverName"`
	Ride           string `json:"ride"`
	Status         string `json:"status"`
	Seats          int    `json:"seats"`
	CreatedAt      string `json:"createdAt"`
}

// Restoring the missing functions
func AdminBookings(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	bookingsCol := requireReadCollection(c, "bookings", nil)
	if bookingsCol == nil {
		return
	}
	searchQuery, okQuery := parseAdminSearchQuery(c)
	if !okQuery {
		return
	}

	limit, offset := parseQueryPagination(c, 100, 200, 10000)
	queryLimit, queryOffset := limit, offset
	if searchQuery != "" {
		queryLimit = adminSearchScanLimit
		queryOffset = 0
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "createdAt", Value: -1}}).
		SetSkip(queryOffset).
		SetLimit(queryLimit).
		SetProjection(bson.M{
			"_id": 1, "bookingId": 1, "passengerId": 1, "rideId": 1,
			"pickup": 1, "dropoff": 1, "status": 1, "seatsRequested": 1, "createdAt": 1,
		})
	cursor, err := bookingsCol.Find(ctx, bson.M{}, opts)
	if err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch bookings"})
		return
	}
	var bookings []models.Booking
	if err := decodeCursorAll(ctx, cursor, &bookings); err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse bookings"})
		return
	}
	// PERF: Batch load passengers and rides in two $in queries instead of N+1 FindOne queries.
	passengerIDs := make([]primitive.ObjectID, 0, len(bookings))
	seenPassenger := make(map[primitive.ObjectID]bool, len(bookings))
	rideIDs := make([]primitive.ObjectID, 0, len(bookings))
	seenRide := make(map[primitive.ObjectID]bool, len(bookings))
	for _, b := range bookings {
		if !b.PassengerID.IsZero() && !seenPassenger[b.PassengerID] {
			seenPassenger[b.PassengerID] = true
			passengerIDs = append(passengerIDs, b.PassengerID)
		}
		if !b.RideID.IsZero() && !seenRide[b.RideID] {
			seenRide[b.RideID] = true
			rideIDs = append(rideIDs, b.RideID)
		}
	}

	passengerMap := make(map[primitive.ObjectID]models.User, len(passengerIDs))
	if len(passengerIDs) > 0 {
		usersCol := requireReadCollection(c, "users", nil)
		if usersCol == nil {
			return
		}
		uCursor, uErr := usersCol.Find(
			ctx,
			bson.M{"_id": bson.M{"$in": passengerIDs}},
			options.Find().SetProjection(bson.M{"name": 1, "phone_number": 1}),
		)
		if uErr != nil {
			c.JSON(config.DBErrorHTTPStatus(uErr), gin.H{"error": "Failed to fetch passenger details"})
			return
		}
		var passengers []models.User
		if err := decodeCursorAll(ctx, uCursor, &passengers); err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to decode passenger details"})
			return
		}
		for _, p := range passengers {
			passengerMap[p.ID] = p
		}
	}

	rideMap := make(map[primitive.ObjectID]models.Ride, len(rideIDs))
	if len(rideIDs) > 0 {
		ridesCol := requireReadCollection(c, "rides", nil)
		if ridesCol == nil {
			return
		}
		rCursor, rErr := ridesCol.Find(
			ctx,
			bson.M{"_id": bson.M{"$in": rideIDs}},
			options.Find().SetProjection(bson.M{"driverName": 1, "pickup": 1, "dropoff": 1}),
		)
		if rErr != nil {
			c.JSON(config.DBErrorHTTPStatus(rErr), gin.H{"error": "Failed to fetch ride details"})
			return
		}
		var rides []models.Ride
		if err := decodeCursorAll(ctx, rCursor, &rides); err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to decode ride details"})
			return
		}
		for _, r := range rides {
			rideMap[r.ID] = r
		}
	}

	type scoredBookingRow struct {
		row       adminBookingRow
		segPickup string
		segDrop   string
	}
	scoredRows := make([]scoredBookingRow, 0, len(bookings))
	for _, b := range bookings {
		p := passengerMap[b.PassengerID]
		r := rideMap[b.RideID]
		row := adminBookingRow{
			ID:             b.ID.Hex(),
			BookingID:      b.BookingID,
			PassengerName:  p.Name,
			PassengerPhone: p.PhoneNumber,
			DriverName:     r.DriverName,
			Ride:           r.Pickup + " → " + r.Dropoff,
			Status:         b.Status,
			Seats:          b.SeatsRequested,
			CreatedAt:      b.CreatedAt.Format("Jan 2, 2006"),
		}
		scoredRows = append(scoredRows, scoredBookingRow{
			row:       row,
			segPickup: b.Pickup,
			segDrop:   b.Dropoff,
		})
	}

	if searchQuery != "" {
		scoredRows = filterAndSortByAdminQuery(scoredRows, searchQuery, func(item scoredBookingRow) []string {
			return []string{
				item.row.ID,
				item.row.BookingID,
				item.row.PassengerName,
				item.row.PassengerPhone,
				item.row.DriverName,
				item.row.Ride,
				item.row.Status,
				item.segPickup,
				item.segDrop,
			}
		})
		scoredRows = paginateAdminSlice(scoredRows, limit, offset)
	}

	result := make([]adminBookingRow, len(scoredRows))
	for i := range scoredRows {
		result[i] = scoredRows[i].row
	}
	c.JSON(http.StatusOK, result)
}

func normalizeAdminBookingBID(queryVal string) string {
	trimmed := strings.TrimSpace(queryVal)
	lowerQ := strings.ToLower(trimmed)
	if strings.HasPrefix(lowerQ, "go") {
		lowerQ = strings.TrimLeft(lowerQ[2:], "-_ \t")
	}
	cleanNum := strings.TrimLeft(lowerQ, "0")
	if numVal, parseErr := strconv.Atoi(cleanNum); parseErr == nil && numVal > 0 {
		return fmt.Sprintf("Go-%04d", numVal)
	}
	return trimmed
}

// AdminGetBookingDetails fetches complete details for a booking by BID (e.g. Go-0047) or Mongo ID.
func AdminGetBookingDetails(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	queryVal := strings.TrimSpace(c.Query("bid"))
	if queryVal == "" {
		queryVal = strings.TrimSpace(c.Query("id"))
	}

	if queryVal == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Booking ID or BID is required"})
		return
	}

	var filter bson.M
	if objID, err := primitive.ObjectIDFromHex(queryVal); err == nil {
		filter = bson.M{
			"$or": []bson.M{
				{"_id": objID},
				{"bookingId": queryVal},
			},
		}
	} else {
		normalizedBID := normalizeAdminBookingBID(queryVal)

		filter = bson.M{
			"$or": []bson.M{
				{"bookingId": queryVal},
				{"bookingId": normalizedBID},
				{"bookingId": bson.M{"$regex": primitive.Regex{Pattern: "(?i)^" + regexp.QuoteMeta(queryVal) + "$", Options: ""}}},
			},
		}
	}

	var b models.Booking
	err := config.Database.Collection("bookings").FindOne(ctx, filter).Decode(&b)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Booking not found with specified BID or ID"})
			return
		}
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Database error fetching booking"})
		return
	}

	// Fetch Passenger
	var p models.User
	if pErr := config.Database.Collection("users").FindOne(ctx, bson.M{"_id": b.PassengerID}).Decode(&p); pErr != nil && !errors.Is(pErr, mongo.ErrNoDocuments) {
		c.JSON(config.DBErrorHTTPStatus(pErr), gin.H{"error": "Database error fetching passenger details"})
		return
	}

	// Fetch Ride
	var r models.Ride
	if rErr := config.Database.Collection("rides").FindOne(ctx, bson.M{"_id": b.RideID}).Decode(&r); rErr != nil && !errors.Is(rErr, mongo.ErrNoDocuments) {
		c.JSON(config.DBErrorHTTPStatus(rErr), gin.H{"error": "Database error fetching ride details"})
		return
	}

	// Fetch Driver
	var d models.User
	if !r.DriverID.IsZero() {
		if dErr := config.Database.Collection("users").FindOne(ctx, bson.M{"_id": r.DriverID}).Decode(&d); dErr != nil && !errors.Is(dErr, mongo.ErrNoDocuments) {
			c.JSON(config.DBErrorHTTPStatus(dErr), gin.H{"error": "Database error fetching driver details"})
			return
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"id":             b.ID.Hex(),
		"bookingId":      b.BookingID,
		"type":           b.Type,
		"pickup":         b.Pickup,
		"dropoff":        b.Dropoff,
		"seatsRequested": b.SeatsRequested,
		"seatLayout":     b.SeatLayout,
		"roofCarrier":    b.RoofCarrier,
		"motionSickness": b.MotionSickness,
		"price":          b.Price,
		"status":         b.Status,
		"createdAt":      b.CreatedAt,
		"completedAt":    b.CompletedAt,

		"passenger": gin.H{
			"id":    p.ID.Hex(),
			"name":  p.Name,
			"phone": p.PhoneNumber,
		},
		"driver": gin.H{
			"id":            d.ID.Hex(),
			"name":          r.DriverName,
			"phone":         d.PhoneNumber,
			"vehicleModel":  r.VehicleModel,
			"vehicleNumber": r.VehicleNumber,
		},
		"ride": gin.H{
			"id":            r.ID.Hex(),
			"date":          r.Date,
			"departureTime": r.DepartureTime,
			"pickup":        r.Pickup,
			"dropoff":       r.Dropoff,
			"pricePerSeat":  r.PricePerSeat,
			"status":        r.Status,
		},
		"parcel": gin.H{
			"parcelSize":    b.ParcelSize,
			"recipientName": b.RecipientName,
			"contactNumber": b.ContactNumber,
			"dropLocation":  b.DropLocation,
			"notes":         b.Notes,
			"photoUrl":      b.PhotoUrl,
		},
	})
}

type adminDriverRow struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Phone              string `json:"phone"`
	Location           string `json:"location"`
	VerificationStatus string `json:"verificationStatus"`
	RejectionReason    string `json:"rejectionReason"`
	SubmittedAt        string `json:"submittedAt"`
	VehicleName        string `json:"vehicleName"`
	VehicleNumber      string `json:"vehicleNumber"`
	VehicleType        string `json:"vehicleType"`
	Seats              int    `json:"seats"`
	SeatingLayout      string `json:"seatingLayout"`
	DLUrl              string `json:"dlUrl"`
	RCUrl              string `json:"rcUrl"`
	PollutionUrl       string `json:"pollutionUrl"`
	VehicleImageUrl    string `json:"vehicleImageUrl"`
	OwnershipUrl       string `json:"ownershipUrl"`
	DocumentCount      int    `json:"documentCount"`
	TotalRides         int64  `json:"totalRides"`
	CurrentRide        string `json:"currentRide"`
}

func buildAdminDriverRow(d models.User, totalRides int64) adminDriverRow {
	status := d.VerificationStatus
	if status == "" {
		status = "pending"
	}

	location := d.Location
	if location == "" {
		location = "Bageshwar"
	}

	submittedAtStr := "Recent"
	if !d.SubmittedAt.IsZero() {
		submittedAtStr = d.SubmittedAt.Format("02 Jan 2006, 03:04 PM")
	}

	row := adminDriverRow{
		ID:                 d.ID.Hex(),
		Name:               d.Name,
		Phone:              d.PhoneNumber,
		Location:           location,
		VerificationStatus: status,
		RejectionReason:    d.RejectionReason,
		SubmittedAt:        submittedAtStr,
		DocumentCount:      models.CountVehicleDocuments(d.Vehicle),
		TotalRides:         totalRides,
	}

	if d.Vehicle != nil {
		row.VehicleName = d.Vehicle.VehicleName
		row.VehicleNumber = d.Vehicle.VehicleNumber
		row.VehicleType = d.Vehicle.VehicleType
		row.Seats = d.Vehicle.Seats
		row.SeatingLayout = d.Vehicle.SeatingLayout
		row.DLUrl = d.Vehicle.DLUrl
		row.RCUrl = d.Vehicle.RCUrl
		row.PollutionUrl = d.Vehicle.PollutionUrl
		row.VehicleImageUrl = d.Vehicle.VehicleImageUrl
		row.OwnershipUrl = d.Vehicle.OwnershipUrl
	}

	return row
}

func AdminDrivers(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	usersCol := requireReadCollection(c, "users", nil)
	if usersCol == nil {
		return
	}
	searchQuery, okQuery := parseAdminSearchQuery(c)
	if !okQuery {
		return
	}

	limit, offset := parseQueryPagination(c, 200, 500, 10000)
	queryLimit, queryOffset := limit, offset
	if searchQuery != "" {
		queryLimit = adminSearchScanLimit
		queryOffset = 0
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "submitted_at", Value: -1}}).
		SetSkip(queryOffset).
		SetLimit(queryLimit).
		SetProjection(bson.M{"otp": 0, "otp_expiry": 0, "fcm_token": 0, "fcm_tokens": 0, "token_version": 0, "trusted_contacts": 0})
	cursor, err := usersCol.Find(ctx, bson.M{"role": "driver"}, opts)
	if err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch drivers"})
		return
	}
	var drivers []models.User
	if err := decodeCursorAll(ctx, cursor, &drivers); err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse drivers"})
		return
	}

	if searchQuery != "" {
		drivers = filterAndSortByAdminQuery(drivers, searchQuery, func(d models.User) []string {
			loc := d.Location
			if loc == "" {
				loc = "Bageshwar"
			}
			fields := []string{d.ID.Hex(), d.Name, d.PhoneNumber, loc, d.VerificationStatus}
			if d.Vehicle != nil {
				fields = append(fields, d.Vehicle.VehicleName, d.Vehicle.VehicleNumber, d.Vehicle.VehicleType, d.Vehicle.SeatingLayout)
			}
			return fields
		})
		drivers = paginateAdminSlice(drivers, limit, offset)
	}

	// PERF: Batch count driver rides in ONE aggregation instead of N+1 CountDocuments queries.
	driverIDs := make([]primitive.ObjectID, 0, len(drivers))
	for _, d := range drivers {
		driverIDs = append(driverIDs, d.ID)
	}
	driverRideCounts := make(map[primitive.ObjectID]int64, len(driverIDs))
	if len(driverIDs) > 0 {
		ridesCol := requireReadCollection(c, "rides", nil)
		if ridesCol == nil {
			return
		}
		pipeline := mongo.Pipeline{
			{{Key: "$match", Value: bson.M{"driverId": bson.M{"$in": driverIDs}}}},
			{{Key: "$group", Value: bson.M{"_id": "$driverId", "count": bson.M{"$sum": 1}}}},
		}
		dCursor, dErr := ridesCol.Aggregate(ctx, pipeline)
		if dErr != nil {
			c.JSON(config.DBErrorHTTPStatus(dErr), gin.H{"error": "Failed to aggregate driver ride counts"})
			return
		}
		if dCursor != nil {
			defer dCursor.Close(ctx)
			var counts []struct {
				ID    primitive.ObjectID `bson:"_id"`
				Count int64              `bson:"count"`
			}
			if err := dCursor.All(ctx, &counts); err != nil {
				c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to decode driver ride counts"})
				return
			}
			for _, res := range counts {
				driverRideCounts[res.ID] = res.Count
			}
		}
	}

	var result []adminDriverRow
	for _, d := range drivers {
		result = append(result, buildAdminDriverRow(d, driverRideCounts[d.ID]))
	}

	if result == nil {
		result = []adminDriverRow{}
	}
	c.JSON(http.StatusOK, result)
}

func buildReKYCUpdateDoc(driver models.User, reason string) bson.M {
	setFields := bson.M{
		"verification_status": string(models.VerificationStatusRejected),
		"rejection_reason":    reason,
	}
	if driver.Vehicle != nil {
		setFields["vehicle.dl_url"] = ""
		setFields["vehicle.rc_url"] = ""
		setFields["vehicle.pollution_url"] = ""
		setFields["vehicle.vehicle_image_url"] = ""
		setFields["vehicle.ownership_url"] = ""
	}
	return bson.M{"$set": setFields}
}

func validateAdminDriverVerification(driver models.User, targetStatus string) (int, string) {
	fromStatus := models.VerificationStatus(driver.VerificationStatus)
	toStatus := models.VerificationStatus(targetStatus)
	if !models.CanTransitionVerificationStatus(fromStatus, toStatus) {
		return http.StatusConflict, fmt.Sprintf("Invalid driver verification transition from %q to %q", fromStatus, toStatus)
	}
	if toStatus == models.VerificationStatusVerified {
		if kycErr := validateDriverVehicleKYC(driver.Vehicle); kycErr != "" {
			return http.StatusBadRequest, kycErr
		}
	}
	return 0, ""
}

func AdminVerifyDriver(c *gin.Context) {
	driverIdHex := c.Param("driverId")
	driverId, err := primitive.ObjectIDFromHex(driverIdHex)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid driver ID"})
		return
	}

	var body struct {
		Status string `json:"status" binding:"required,oneof=verified rejected pending"`
		Reason string `json:"reason"`
	}
	if err := c.BindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid verification status"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	var driver models.User
	err = config.Database.Collection("users").FindOne(ctx, bson.M{"_id": driverId, "role": "driver"}).Decode(&driver)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Driver not found"})
			return
		}
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch driver"})
		return
	}

	fromStatus := models.VerificationStatus(driver.VerificationStatus)
	toStatus := models.VerificationStatus(body.Status)
	if statusCode, errMsg := validateAdminDriverVerification(driver, body.Status); statusCode != 0 {
		c.JSON(statusCode, gin.H{"error": errMsg})
		return
	}

	reasonToSet := strings.TrimSpace(body.Reason)
	if toStatus == models.VerificationStatusVerified {
		reasonToSet = ""
	}

	var retiredNotices []retiredBookingNotice
	if err := config.RunInTransaction(ctx, func(txCtx context.Context) error {
		filter := bson.M{"_id": driverId, "role": "driver"}
		applyVerificationStatusCAS(filter, driver.VerificationStatus)

		update := bson.M{
			"$set": bson.M{
				"verification_status": body.Status,
				"rejection_reason":    reasonToSet,
			},
		}

		res, err := config.Database.Collection("users").UpdateOne(txCtx, filter, update)
		if err != nil {
			return err
		}
		if res.MatchedCount == 0 {
			return newTxErr(http.StatusConflict, "Driver verification status changed concurrently. Please refresh and try again.")
		}

		if fromStatus == models.VerificationStatusVerified && toStatus != models.VerificationStatusVerified {
			notices, retireErr := retireOpenRidesInTx(txCtx, driverId)
			if retireErr != nil {
				return fmt.Errorf("retire open rides for demoted driver %s: %w", driverId.Hex(), retireErr)
			}
			retiredNotices = notices
		}
		return nil
	}); err != nil {
		respondTxError(c, err, "Failed to update driver verification status")
		return
	}
	sendRetiredRideNotices(retiredNotices)
	notifyAdminsForRetiredBookings(retiredNotices, "driver verification changed")

	// Send Notification to Driver after transaction commits
	var title, msg string
	if body.Status == string(models.VerificationStatusVerified) {
		title = "Documents Approved"
		msg = "Your documents have been verified. You can now post rides and accept bookings!"
	} else if body.Status == string(models.VerificationStatusRejected) {
		title = "Documents Rejected"
		msg = "Your documents were rejected. Reason: " + reasonToSet
	}
	if title != "" {
		t, m, dID := title, msg, driverId
		utils.SubmitBackgroundTask(func(_ context.Context) {
			_ = CreateNotification(dID, t, m, "document_verification", "", nil)
		})
	}

	actingAdmin := callerAdminID(c)
	if body.Status == string(models.VerificationStatusVerified) {
		NotifyAdminsAsync(AdminNotificationInput{
			Title:          "Driver Approved",
			Message:        fmt.Sprintf("Driver %s (%s) KYC documents were approved.", driver.Name, driver.PhoneNumber),
			Type:           models.NotifTypeDriverVerified,
			Category:       models.NotifCategoryDrivers,
			TargetView:     models.AdminViewDrivers,
			RelatedID:      driverId.Hex(),
			ExcludeAdminID: actingAdmin,
			Metadata: map[string]string{
				"driverId":   driverId.Hex(),
				"userId":     driverId.Hex(),
				"actorName":  driver.Name,
				"actorPhone": driver.PhoneNumber,
				"status":     string(models.VerificationStatusVerified),
			},
		})
	} else if body.Status == string(models.VerificationStatusRejected) {
		NotifyAdminsAsync(AdminNotificationInput{
			Title:          "Driver Rejected",
			Message:        fmt.Sprintf("Driver %s (%s) KYC documents were rejected.", driver.Name, driver.PhoneNumber),
			Type:           models.NotifTypeDriverRejected,
			Category:       models.NotifCategoryDrivers,
			TargetView:     models.AdminViewDriverVerification,
			RelatedID:      driverId.Hex(),
			ExcludeAdminID: actingAdmin,
			Metadata: map[string]string{
				"driverId":   driverId.Hex(),
				"userId":     driverId.Hex(),
				"actorName":  driver.Name,
				"actorPhone": driver.PhoneNumber,
				"status":     string(models.VerificationStatusRejected),
				"reason":     reasonToSet,
			},
		})
	}

	c.JSON(http.StatusOK, gin.H{"message": "Driver verification status updated", "status": body.Status})
}

// AdminRequestReKYC notifies a driver to re-upload their documents and resets verification status.
func AdminRequestReKYC(c *gin.Context) {
	driverIdHex := c.Param("driverId")
	driverId, err := primitive.ObjectIDFromHex(driverIdHex)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid driver ID"})
		return
	}

	var body struct {
		Reason string `json:"reason"`
	}
	if c.Request != nil && c.Request.Body != nil && c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
			return
		}
	}

	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		reason = "Admin requested KYC re-verification. Please re-upload your driving license, vehicle RC, and other documents."
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()

	var driver models.User
	err = config.Database.Collection("users").FindOne(ctx, bson.M{"_id": driverId, "role": "driver"}).Decode(&driver)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Driver not found"})
			return
		}
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch driver"})
		return
	}

	fromStatus := models.VerificationStatus(driver.VerificationStatus)
	if !models.CanTransitionVerificationStatus(fromStatus, models.VerificationStatusRejected) {
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("Cannot request Re-KYC from status %q", fromStatus)})
		return
	}

	var rekycNotices []retiredBookingNotice
	if err := config.RunInTransaction(ctx, func(txCtx context.Context) error {
		filter := bson.M{"_id": driverId, "role": "driver"}
		applyVerificationStatusCAS(filter, driver.VerificationStatus)

		// Update verification status to 'rejected' so the driver app displays the
		// Action Required banner and the "Resubmit Documents" button.
		// Only clear document URLs if driver already has a Vehicle subdocument.
		update := buildReKYCUpdateDoc(driver, reason)

		res, err := config.Database.Collection("users").UpdateOne(txCtx, filter, update)
		if err != nil {
			return err
		}
		if res.MatchedCount == 0 {
			return newTxErr(http.StatusConflict, "Driver verification status changed concurrently. Please refresh and try again.")
		}

		notices, retireErr := retireOpenRidesInTx(txCtx, driverId)
		if retireErr != nil {
			return fmt.Errorf("retire open rides for Re-KYC driver %s: %w", driverId.Hex(), retireErr)
		}
		rekycNotices = notices
		return nil
	}); err != nil {
		respondTxError(c, err, "Failed to update driver for Re-KYC")
		return
	}
	sendRetiredRideNotices(rekycNotices)
	notifyAdminsForRetiredBookings(rekycNotices, "driver Re-KYC requested")

	// Send Push & In-app Notification to Driver after transaction commits (bounded pool)
	rekycDriverID, rekycMsg := driverId, reason
	utils.SubmitBackgroundTask(func(_ context.Context) {
		_ = CreateNotification(rekycDriverID, "Re-KYC Required", rekycMsg, "document_verification", "", map[string]string{
			"action": "rekyc",
		})
	})

	NotifyAdminsAsync(AdminNotificationInput{
		Title:          "Driver Re-KYC Requested",
		Message:        fmt.Sprintf("Re-KYC was requested for driver %s (%s).", driver.Name, driver.PhoneNumber),
		Type:           models.NotifTypeDriverReKYCRequested,
		Category:       models.NotifCategoryDrivers,
		TargetView:     models.AdminViewDriverVerification,
		RelatedID:      driverId.Hex(),
		ExcludeAdminID: callerAdminID(c),
		Metadata: map[string]string{
			"driverId":   driverId.Hex(),
			"userId":     driverId.Hex(),
			"actorName":  driver.Name,
			"actorPhone": driver.PhoneNumber,
			"status":     string(models.VerificationStatusRejected),
			"reason":     reason,
		},
	})

	c.JSON(http.StatusOK, gin.H{"message": "Re-KYC request and notification sent to driver successfully"})
}

// AdminDeleteDriver permanently deletes a driver and all associated data (rides, bookings, chats, reviews, notifications, routes).
func AdminDeleteDriver(c *gin.Context) {
	driverIdHex := c.Param("driverId")
	driverId, err := primitive.ObjectIDFromHex(driverIdHex)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid driver ID"})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()

	if config.Database == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Database unavailable"})
		return
	}

	// Verify the user exists and is actually a driver
	var driver models.User
	err = config.Database.Collection("users").FindOne(ctx, bson.M{"_id": driverId, "role": "driver"}).Decode(&driver)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Driver not found"})
			return
		}
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch driver"})
		return
	}

	var deletedBookings, deletedRides int64
	if err := config.RunInTransaction(ctx, func(txCtx context.Context) error {
		ridesCursor, err := config.Database.Collection("rides").Find(txCtx, bson.M{"driverId": driverId}, options.Find().SetProjection(bson.M{"_id": 1}))
		if err != nil {
			return fmt.Errorf("fetch driver rides: %w", err)
		}
		var rideRows []struct {
			ID primitive.ObjectID `bson:"_id"`
		}
		if err := ridesCursor.All(txCtx, &rideRows); err != nil {
			ridesCursor.Close(txCtx)
			return fmt.Errorf("decode driver rides: %w", err)
		}
		if err := ridesCursor.Err(); err != nil {
			ridesCursor.Close(txCtx)
			return fmt.Errorf("iterate driver rides: %w", err)
		}
		ridesCursor.Close(txCtx)

		rideIds := make([]primitive.ObjectID, 0, len(rideRows))
		for _, r := range rideRows {
			rideIds = append(rideIds, r.ID)
		}

		bookingFilter := bson.M{"passengerId": driverId}
		if len(rideIds) > 0 {
			bookingFilter = bson.M{
				"$or": []bson.M{
					{"rideId": bson.M{"$in": rideIds}},
					{"passengerId": driverId},
				},
			}
		}

		bookingsCursor, err := config.Database.Collection("bookings").Find(txCtx, bookingFilter, options.Find().SetProjection(bson.M{"_id": 1}))
		if err != nil {
			return fmt.Errorf("fetch bookings for driver cleanup: %w", err)
		}
		var bookingRows []struct {
			ID primitive.ObjectID `bson:"_id"`
		}
		if err := bookingsCursor.All(txCtx, &bookingRows); err != nil {
			bookingsCursor.Close(txCtx)
			return fmt.Errorf("decode bookings for driver cleanup: %w", err)
		}
		if err := bookingsCursor.Err(); err != nil {
			bookingsCursor.Close(txCtx)
			return fmt.Errorf("iterate bookings for driver cleanup: %w", err)
		}
		bookingsCursor.Close(txCtx)

		bookingIds := make([]primitive.ObjectID, 0, len(bookingRows))
		for _, b := range bookingRows {
			bookingIds = append(bookingIds, b.ID)
		}

		if len(bookingIds) > 0 {
			if _, err := config.Database.Collection("chats").DeleteMany(txCtx, bson.M{"bookingId": bson.M{"$in": bookingIds}}); err != nil {
				return fmt.Errorf("delete chats: %w", err)
			}
		}

		bookingResult, err := config.Database.Collection("bookings").DeleteMany(txCtx, bookingFilter)
		if err != nil {
			return fmt.Errorf("delete bookings: %w", err)
		}
		deletedBookings = bookingResult.DeletedCount

		rideResult, err := config.Database.Collection("rides").DeleteMany(txCtx, bson.M{"driverId": driverId})
		if err != nil {
			return fmt.Errorf("delete rides: %w", err)
		}
		deletedRides = rideResult.DeletedCount

		if _, err := config.Database.Collection("reviews").DeleteMany(txCtx, bson.M{
			"$or": []bson.M{
				{"driverId": driverId},
				{"passengerId": driverId},
			},
		}); err != nil {
			return fmt.Errorf("delete reviews: %w", err)
		}

		if _, err := config.Database.Collection("notifications").DeleteMany(txCtx, bson.M{"userId": driverId}); err != nil {
			return fmt.Errorf("delete notifications: %w", err)
		}

		if _, err := config.Database.Collection("recent_routes").DeleteMany(txCtx, bson.M{"userId": driverId}); err != nil {
			return fmt.Errorf("delete recent_routes: %w", err)
		}

		userRes, err := config.Database.Collection("users").DeleteOne(txCtx, bson.M{"_id": driverId, "role": "driver"})
		if err != nil {
			return fmt.Errorf("delete user: %w", err)
		}
		if userRes.DeletedCount == 0 {
			return newTxErr(http.StatusNotFound, "Driver not found")
		}

		return nil
	}); err != nil {
		respondTxError(c, err, "Failed to delete driver")
		return
	}
	middleware.InvalidateAuthUserCache(driverId)

	NotifyAdminsAsync(AdminNotificationInput{
		Title:          "Driver Account Deleted",
		Message:        fmt.Sprintf("Driver %s (%s) was permanently deleted (%d rides, %d bookings removed).", driver.Name, driver.PhoneNumber, deletedRides, deletedBookings),
		Type:           models.NotifTypeDriverDeleted,
		Category:       models.NotifCategoryDrivers,
		TargetView:     models.AdminViewDrivers,
		RelatedID:      driverId.Hex(),
		ExcludeAdminID: callerAdminID(c),
		Metadata: map[string]string{
			"driverId":   driverId.Hex(),
			"userId":     driverId.Hex(),
			"actorName":  driver.Name,
			"actorPhone": driver.PhoneNumber,
		},
	})

	c.JSON(http.StatusOK, gin.H{
		"message":         fmt.Sprintf("Driver %s deleted successfully", driver.Name),
		"deletedRides":    deletedRides,
		"deletedBookings": deletedBookings,
	})
}

type adminRideRow struct {
	ID         string  `json:"id"`
	Driver     string  `json:"driver"`
	Route      string  `json:"route"`
	Date       string  `json:"date"`
	Time       string  `json:"departureTime"`
	Seats      int     `json:"seatsTotal"`
	Booked     int     `json:"seatsBooked"`
	Price      float64 `json:"pricePerSeat"`
	Status     string  `json:"status"`
	DistanceKm float64 `json:"distanceKm"`
}

func AdminRidesList(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	ridesCol := requireReadCollection(c, "rides", nil)
	if ridesCol == nil {
		return
	}
	searchQuery, okQuery := parseAdminSearchQuery(c)
	if !okQuery {
		return
	}

	limit, offset := parseQueryPagination(c, 50, 200, 10000)
	queryLimit, queryOffset := limit, offset
	if searchQuery != "" {
		queryLimit = adminSearchScanLimit
		queryOffset = 0
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "createdAt", Value: -1}}).
		SetSkip(queryOffset).
		SetLimit(queryLimit).
		SetProjection(rideListExclusionProjection)
	cursor, err := ridesCol.Find(ctx, bson.M{}, opts)
	if err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch rides"})
		return
	}
	var rides []models.Ride
	if err := decodeCursorAll(ctx, cursor, &rides); err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse rides"})
		return
	}

	if searchQuery != "" {
		rides = filterAndSortByAdminQuery(rides, searchQuery, func(r models.Ride) []string {
			return []string{
				r.ID.Hex(),
				r.DriverName,
				r.Pickup,
				r.Dropoff,
				r.Pickup + " → " + r.Dropoff,
				strings.Join(r.Route, " "),
				r.VehicleModel,
				r.VehicleNumber,
				r.Status,
				r.Date,
			}
		})
		rides = paginateAdminSlice(rides, limit, offset)
	}

	// Scope accepted/completed seat bookings query to the fetched ride IDs instead of loading the entire collection.
	rideIDs := make([]primitive.ObjectID, 0, len(rides))
	for _, r := range rides {
		rideIDs = append(rideIDs, r.ID)
	}

	bookedSeatCount := make(map[primitive.ObjectID]int, len(rideIDs))
	if len(rideIDs) > 0 {
		bookingsCol := requireReadCollection(c, "bookings", nil)
		if bookingsCol == nil {
			return
		}
		bookingCursor, err := bookingsCol.Find(
			ctx,
			bson.M{
				"rideId": bson.M{"$in": rideIDs},
				"type":   "seat",
				"status": bson.M{"$in": []string{string(models.BookingStatusAccepted), string(models.BookingStatusCompleted)}},
			},
			options.Find().SetProjection(bson.M{"rideId": 1, "type": 1, "seatLayout": 1}),
		)
		if err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch bookings for rides"})
			return
		}
		var allBookings []models.Booking
		if err := decodeCursorAll(ctx, bookingCursor, &allBookings); err != nil {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse bookings for rides"})
			return
		}

		// Group bookings per ride and count distinct physical seats consistently with UpdateBookingStatus.
		bookingsByRide := make(map[primitive.ObjectID][]models.Booking, len(rideIDs))
		for _, b := range allBookings {
			bookingsByRide[b.RideID] = append(bookingsByRide[b.RideID], b)
		}
		for rideID, rideBookings := range bookingsByRide {
			bookedSeatCount[rideID] = countDistinctAcceptedSeats(rideBookings)
		}
	}

	var result []adminRideRow
	for _, r := range rides {
		// Use live count from bookings instead of the potentially stale seatsBooked field
		liveBooked := bookedSeatCount[r.ID]
		result = append(result, adminRideRow{ID: r.ID.Hex(), Driver: r.DriverName, Route: r.Pickup + " → " + r.Dropoff, Date: r.Date, Time: r.DepartureTime, Seats: r.SeatsTotal, Booked: liveBooked, Price: r.PricePerSeat, Status: r.Status, DistanceKm: r.TotalDistanceM / 1000})
	}
	if result == nil {
		result = []adminRideRow{}
	}
	c.JSON(http.StatusOK, result)
}

func bsonInt32Val(v interface{}) int32 {
	switch n := v.(type) {
	case int32:
		return n
	case int64:
		return int32(n)
	case int:
		return int32(n)
	default:
		return 0
	}
}

type adminRouteRow struct {
	ID            string  `json:"id"`
	Route         string  `json:"route"`
	Bookings      int32   `json:"bookings"`
	Cancellations int32   `json:"cancellations"`
	TopDriver     string  `json:"topDriver"`
	AvgPrice      float64 `json:"avgPrice"`
	Status        string  `json:"status"`
}

func AdminRoutesAnalytics(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	ridesCol := requireReadCollection(c, "rides", nil)
	if ridesCol == nil {
		return
	}
	searchQuery, okQuery := parseAdminSearchQuery(c)
	if !okQuery {
		return
	}

	limit, offset := parseQueryPagination(c, 100, 200, 5000)

	pipeline := mongo.Pipeline{
		{{Key: "$group", Value: bson.M{
			"_id":           bson.M{"pickup": "$pickup", "dropoff": "$dropoff"},
			"totalRides":    bson.M{"$sum": 1},
			"cancellations": bson.M{"$sum": bson.M{"$cond": []interface{}{bson.M{"$eq": []interface{}{"$status", "cancelled"}}, 1, 0}}},
			"topDriver":     bson.M{"$first": "$driverName"},
			"avgPrice":      bson.M{"$avg": "$pricePerSeat"},
		}}},
		{{Key: "$sort", Value: bson.D{{Key: "totalRides", Value: -1}}}},
	}
	if searchQuery != "" {
		pipeline = append(pipeline, bson.D{{Key: "$limit", Value: adminSearchScanLimit}})
	} else {
		if offset > 0 {
			pipeline = append(pipeline, bson.D{{Key: "$skip", Value: offset}})
		}
		pipeline = append(pipeline, bson.D{{Key: "$limit", Value: limit}})
	}

	cursor, err := ridesCol.Aggregate(ctx, pipeline)
	if err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to fetch route analytics"})
		return
	}
	var raw []bson.M
	if err := decodeCursorAll(ctx, cursor, &raw); err != nil {
		c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Failed to parse route analytics"})
		return
	}
	var result []adminRouteRow
	for _, r := range raw {
		idMap, ok := r["_id"].(primitive.M)
		if !ok {
			continue
		}
		pickup, _ := idMap["pickup"].(string)
		dropoff, _ := idMap["dropoff"].(string)
		totalRides := bsonInt32Val(r["totalRides"])
		cancelledCount := bsonInt32Val(r["cancellations"])
		topDriver, _ := r["topDriver"].(string)
		avgPrice, _ := r["avgPrice"].(float64)

		result = append(result, adminRouteRow{
			ID:            "RT-" + primitive.NewObjectID().Hex()[:4],
			Route:         pickup + " ⇄ " + dropoff,
			Bookings:      totalRides,
			Cancellations: cancelledCount,
			TopDriver:     topDriver,
			AvgPrice:      avgPrice,
			Status:        "Active",
		})
	}
	if searchQuery != "" {
		result = filterAndSortByAdminQuery(result, searchQuery, func(row adminRouteRow) []string {
			return []string{row.ID, row.Route, row.TopDriver, row.Status}
		})
		result = paginateAdminSlice(result, limit, offset)
	}
	if result == nil {
		result = []adminRouteRow{}
	}
	c.JSON(http.StatusOK, result)
}
