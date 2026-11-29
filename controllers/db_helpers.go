package controllers

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"raahi-backend/config"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

var (
	rideListExclusionProjection = bson.M{"routeCoords": 0, "route_coords": 0}
	errDatabaseUnavailable      = errors.New("database unavailable")
)

// secondaryReadCollection returns a SecondaryPreferred collection handle for non-transactional
// read catalogs/analytics, falling back safely to Primary when unavailable.
func secondaryReadCollection(name string) *mongo.Collection {
	if col := config.SecondaryCollection(name); col != nil {
		return col
	}
	if config.Database != nil {
		return config.Database.Collection(name)
	}
	return nil
}

// requireReadCollection resolves a SecondaryPreferred collection handle
// (or optional fallback), responding with HTTP 503 if MongoDB is uninitialized.
func requireReadCollection(c *gin.Context, name string, fallback *mongo.Collection) *mongo.Collection {
	col := secondaryReadCollection(name)
	if col == nil {
		col = fallback
	}
	if col == nil && c != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Database unavailable"})
	}
	return col
}

// parseQueryPagination parses optional ?limit=, ?page=, ?offset= / ?skip= query parameters
// with bounded defaults to prevent unbounded list/aggregation responses.
func parseQueryPagination(c *gin.Context, defaultLimit, maxLimit, maxOffset int64) (limit, offset int64) {
	limit = defaultLimit
	if c == nil {
		return limit, 0
	}

	if rawLimit := strings.TrimSpace(c.Query("limit")); rawLimit != "" {
		if v, err := strconv.ParseInt(rawLimit, 10, 64); err == nil && v >= 1 {
			if maxLimit > 0 && v > maxLimit {
				v = maxLimit
			}
			limit = v
		}
	}

	rawOffset := strings.TrimSpace(c.Query("offset"))
	if rawOffset == "" {
		rawOffset = strings.TrimSpace(c.Query("skip"))
	}
	if rawOffset != "" {
		if v, err := strconv.ParseInt(rawOffset, 10, 64); err == nil && v > 0 {
			if maxOffset > 0 && v > maxOffset {
				v = maxOffset
			}
			offset = v
			return limit, offset
		}
	}

	if rawPage := strings.TrimSpace(c.Query("page")); rawPage != "" {
		if page, err := strconv.ParseInt(rawPage, 10, 64); err == nil && page > 1 {
			offset = (page - 1) * limit
			if maxOffset > 0 && offset > maxOffset {
				offset = maxOffset
			}
		}
	}
	return limit, offset
}

// txHTTPError carries an explicit HTTP status code and client-safe message out of
// a RunInTransaction callback so business/state-machine rejections trigger a clean
// transaction abort while preserving 4xx status semantics.
type txHTTPError struct {
	Status  int
	Message string
	Extra   gin.H
}

func (e *txHTTPError) Error() string {
	return e.Message
}

func newTxErr(status int, message string) error {
	return &txHTTPError{Status: status, Message: message}
}

func newTxErrWithExtra(status int, message string, extra gin.H) error {
	return &txHTTPError{Status: status, Message: message, Extra: extra}
}

func respondTxError(c *gin.Context, err error, fallbackMsg string) {
	var txErr *txHTTPError
	if errors.As(err, &txErr) {
		payload := gin.H{"error": txErr.Message}
		for k, v := range txErr.Extra {
			payload[k] = v
		}
		c.JSON(txErr.Status, payload)
		return
	}
	log.Printf("[DB/TX Error] %s: %v", fallbackMsg, err)
	c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": fallbackMsg})
}

func countCollectionDocs(ctx context.Context, collectionName string, filter bson.M) (int64, error) {
	return config.Database.Collection(collectionName).CountDocuments(ctx, filter)
}

func applyVerificationStatusCAS(filter bson.M, currentStatus string) {
	if currentStatus == "" {
		existingAnd, _ := filter["$and"].([]bson.M)
		filter["$and"] = append(existingAnd, bson.M{
			"$or": []bson.M{
				{"verification_status": ""},
				{"verification_status": bson.M{"$exists": false}},
			},
		})
		return
	}
	filter["verification_status"] = currentStatus
}

// decodeCursorAll safely closes cursor, decodes all documents into out, and checks
// cursor.Err() so mid-stream DB/network failures never return truncated results.
func decodeCursorAll[T any](ctx context.Context, cursor *mongo.Cursor, out *[]T) error {
	if cursor == nil {
		return nil
	}
	defer cursor.Close(ctx)
	if err := cursor.All(ctx, out); err != nil {
		return err
	}
	return cursor.Err()
}
