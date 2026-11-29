package controllers

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"raahi-backend/config"
	"raahi-backend/middleware"
	"raahi-backend/models"
	"raahi-backend/utils"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var (
	userCollection *mongo.Collection
	authRateStore  = middleware.NewShardedRateStore(1024)
)

const authRateMaxWindow = 15 * time.Minute

func init() {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			cleanupAuthRateStore(time.Now().Add(-authRateMaxWindow))
		}
	}()
}

// cleanupAuthRateStore evicts expired timestamps and deletes empty buckets from authRateStore.
func cleanupAuthRateStore(cutoff time.Time) {
	now := cutoff.Add(authRateMaxWindow)
	authRateStore.Cleanup(now, authRateMaxWindow)
}

// checkAuthActionRateLimit enforces a sharded sliding-window rate limit
// for sensitive auth actions (e.g. PromoteAdmin, RefreshToken).
func checkAuthActionRateLimit(key string, maxAttempts int, window time.Duration) bool {
	return authRateStore.Allow(key, maxAttempts, window, time.Now())
}

func InitializeAuthCollection() {
	userCollection = config.Database.Collection("users")
	StartIncompleteUserCleanupTask()
}

func getAuthUsersCollection() *mongo.Collection {
	if userCollection != nil {
		return userCollection
	}
	if config.Database != nil {
		return config.Database.Collection("users")
	}
	return nil
}

// BuildIncompleteUserCleanupFilter builds the MongoDB filter for abandoned/incomplete
// registrations older than cutoff, always excluding admin accounts.
func BuildIncompleteUserCleanupFilter(cutoff time.Time) bson.M {
	return bson.M{
		"$and": []bson.M{
			{"role": bson.M{"$ne": "admin"}},
			{"submitted_at": bson.M{"$lt": cutoff}},
			{
				"$or": []bson.M{
					{"name": ""},
					{"name": bson.M{"$exists": false}},
					{"role": ""},
					{"role": bson.M{"$exists": false}},
				},
			},
		},
	}
}

func purgeIncompleteUsers(ctx context.Context, cutoff time.Time) (int64, error) {
	if userCollection == nil {
		return 0, errors.New("user collection is not initialized")
	}

	filter := BuildIncompleteUserCleanupFilter(cutoff)
	cursor, err := userCollection.Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 1}).SetLimit(1000))
	if err != nil {
		return 0, err
	}
	defer cursor.Close(ctx)

	var candidates []struct {
		ID primitive.ObjectID `bson:"_id"`
	}
	if err := cursor.All(ctx, &candidates); err != nil {
		return 0, err
	}
	if err := cursor.Err(); err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	candidateIDs := make([]primitive.ObjectID, len(candidates))
	for i, cand := range candidates {
		candidateIDs[i] = cand.ID
	}

	referenced := make(map[primitive.ObjectID]bool)
	ridesCol := rideCollection
	if ridesCol == nil && config.Database != nil {
		ridesCol = config.Database.Collection("rides")
	}
	if ridesCol != nil {
		driverIDs, err := ridesCol.Distinct(ctx, "driverId", bson.M{"driverId": bson.M{"$in": candidateIDs}})
		if err != nil {
			return 0, err
		}
		for _, v := range driverIDs {
			if oid, ok := v.(primitive.ObjectID); ok {
				referenced[oid] = true
			}
		}
	}

	bookingsCol := bookingCollection
	if bookingsCol == nil && config.Database != nil {
		bookingsCol = config.Database.Collection("bookings")
	}
	if bookingsCol != nil {
		passengerIDs, err := bookingsCol.Distinct(ctx, "passengerId", bson.M{"passengerId": bson.M{"$in": candidateIDs}})
		if err != nil {
			return 0, err
		}
		for _, v := range passengerIDs {
			if oid, ok := v.(primitive.ObjectID); ok {
				referenced[oid] = true
			}
		}
	}

	var safeIDs []primitive.ObjectID
	for _, id := range candidateIDs {
		if !referenced[id] {
			safeIDs = append(safeIDs, id)
		}
	}
	if len(safeIDs) == 0 {
		return 0, nil
	}

	res, err := userCollection.DeleteMany(ctx, bson.M{
		"_id":  bson.M{"$in": safeIDs},
		"role": bson.M{"$ne": "admin"},
	})
	if err != nil {
		return 0, err
	}
	return res.DeletedCount, nil
}

func StartIncompleteUserCleanupTask() {
	go func() {
		// Run first check after 1 minute, then repeat every 6 hours
		time.Sleep(1 * time.Minute)
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			cutoff := time.Now().Add(-24 * time.Hour)
			deleted, err := purgeIncompleteUsers(ctx, cutoff)
			if err != nil {
				log.Printf("[BACKGROUND CLEANUP] Error deleting incomplete user records: %v", err)
			} else if deleted > 0 {
				log.Printf("[BACKGROUND CLEANUP] Automatically purged %d abandoned/incomplete user registrations", deleted)
			}
			cancel()

			time.Sleep(6 * time.Hour)
		}
	}()
}

func VerifyFirebaseToken(c *gin.Context) {
	var body struct {
		IDToken     string `json:"id_token"`
		PhoneNumber string `json:"phone_number"`
	}
	if err := c.BindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	phoneNum := strings.TrimSpace(body.PhoneNumber)
	fbAuth := utils.GetFirebaseAuth()

	if fbAuth == nil {
		log.Println("[Firebase Auth] Warning: Firebase Auth client is not initialized")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Firebase Auth client not initialized on server"})
		return
	}

	if body.IDToken == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Firebase ID Token is required for verification"})
		return
	}

	clientIP := c.ClientIP()
	token, err := fbAuth.VerifyIDToken(c.Request.Context(), body.IDToken)
	if err != nil {
		log.Printf("[Firebase Auth] Token verification failed for IP %s: %v", clientIP, err)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired Firebase verification token"})
		return
	}
	// SECURITY: The user's identity MUST come from the verified phone_number claim
	// in the Firebase ID token. Never fall back to the client-supplied phone number,
	// otherwise any valid Firebase token (e.g. from another sign-in provider) could be
	// used to log in as an arbitrary phone number.
	claimPhone, ok := token.Claims["phone_number"].(string)
	claimPhone = strings.TrimSpace(claimPhone)
	if !ok || claimPhone == "" {
		log.Printf("[Firebase Auth] Rejected token without verified phone_number claim (IP %s, uid %s)", clientIP, token.UID)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Phone number not verified. Please sign in with phone OTP."})
		return
	}
	phoneNum = claimPhone
	log.Printf("[Firebase Auth SUCCESS] IP: %s | Verified token for phone claim", clientIP)

	cleanPhone := strings.TrimPrefix(phoneNum, "+91")
	cleanPhone = strings.TrimPrefix(cleanPhone, "+")
	if len(cleanPhone) > 10 && strings.HasPrefix(cleanPhone, "91") {
		cleanPhone = cleanPhone[2:]
	}

	if cleanPhone == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Phone number missing or invalid"})
		return
	}

	dbCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	var user models.User
	err = userCollection.FindOne(dbCtx, bson.M{
		"$or": []bson.M{
			{"phone_number": cleanPhone},
			{"phone_number": phoneNum},
			{"phone_number": "+91" + cleanPhone},
		},
	}).Decode(&user)

	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			now := time.Now()
			newUserID := primitive.NewObjectID()
			dbCtx2, cancel2 := context.WithTimeout(c.Request.Context(), 5*time.Second)
			defer cancel2()

			upsertOpts := options.FindOneAndUpdate().
				SetUpsert(true).
				SetReturnDocument(options.After)
			upsertErr := userCollection.FindOneAndUpdate(
				dbCtx2,
				bson.M{"phone_number": cleanPhone},
				bson.M{
					"$setOnInsert": models.User{
						ID:          newUserID,
						PhoneNumber: cleanPhone,
						SubmittedAt: now,
					},
				},
				upsertOpts,
			).Decode(&user)

			if upsertErr != nil {
				// Handle duplicate key race condition on concurrent first login cleanly by re-fetching.
				if mongo.IsDuplicateKeyError(upsertErr) {
					dbCtx3, cancel3 := context.WithTimeout(c.Request.Context(), 5*time.Second)
					defer cancel3()
					if refetchErr := userCollection.FindOne(dbCtx3, bson.M{"phone_number": cleanPhone}).Decode(&user); refetchErr != nil {
						c.JSON(config.DBErrorHTTPStatus(refetchErr), gin.H{"error": "Database query error"})
						return
					}
				} else {
					c.JSON(config.DBErrorHTTPStatus(upsertErr), gin.H{"error": "Failed to create user record"})
					return
				}
			}
		} else {
			c.JSON(config.DBErrorHTTPStatus(err), gin.H{"error": "Database query error"})
			return
		}
	}

	// Self-heal legacy admin accounts whose Name remained empty from older /promote-admin flows
	if user.Role == "admin" && strings.TrimSpace(user.Name) == "" {
		user.Name = "Admin"
		if usersCol := getAuthUsersCollection(); usersCol != nil {
			_, _ = usersCol.UpdateOne(
				dbCtx,
				bson.M{"_id": user.ID, "$or": []bson.M{{"name": ""}, {"name": bson.M{"$exists": false}}}},
				bson.M{"$set": bson.M{"name": "Admin"}},
			)
		}
	}

	jwtToken, err := utils.GenerateJWT(user.ID, user.TokenVersion)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate session token"})
		return
	}

	refreshToken, err := utils.GenerateRefreshToken(user.ID, user.TokenVersion)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate refresh token"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"token":         jwtToken,
		"refresh_token": refreshToken,
		"user":          user,
	})
}

type promoteAdminDeps struct {
	findUserByID        func(ctx context.Context, userID primitive.ObjectID) (models.User, error)
	updateAndFetchAdmin func(ctx context.Context, userID primitive.ObjectID, setFields bson.M) (models.User, error)
	generateJWT         func(userID primitive.ObjectID, tokenVersion int) (string, error)
	generateRefresh     func(userID primitive.ObjectID, tokenVersion int) (string, error)
	notifyNewAdmin      func(promoted models.User)
}

var defaultPromoteAdminDeps = func() promoteAdminDeps {
	return promoteAdminDeps{
		findUserByID: func(ctx context.Context, userID primitive.ObjectID) (models.User, error) {
			usersCol := getAuthUsersCollection()
			if usersCol == nil {
				return models.User{}, errors.New("user collection is not initialized")
			}
			var existing models.User
			err := usersCol.FindOne(ctx, bson.M{"_id": userID}).Decode(&existing)
			return existing, err
		},
		updateAndFetchAdmin: func(ctx context.Context, userID primitive.ObjectID, setFields bson.M) (models.User, error) {
			usersCol := getAuthUsersCollection()
			if usersCol == nil {
				return models.User{}, errors.New("user collection is not initialized")
			}
			var promoted models.User
			err := usersCol.FindOneAndUpdate(
				ctx,
				bson.M{"_id": userID},
				bson.M{"$set": setFields},
				options.FindOneAndUpdate().SetReturnDocument(options.After),
			).Decode(&promoted)
			return promoted, err
		},
		generateJWT:     utils.GenerateJWT,
		generateRefresh: utils.GenerateRefreshToken,
		notifyNewAdmin: func(promoted models.User) {
			actorLabel := strings.TrimSpace(promoted.Name)
			if actorLabel == "" {
				actorLabel = promoted.PhoneNumber
			}
			NotifyAdminsAsync(AdminNotificationInput{
				Title:          "New Admin Promoted",
				Message:        fmt.Sprintf("%s (%s) was granted admin access.", actorLabel, promoted.PhoneNumber),
				Type:           models.NotifTypeAdminPromoted,
				Category:       models.NotifCategorySystem,
				TargetView:     models.AdminViewAdminUsers,
				RelatedID:      promoted.ID.Hex(),
				ExcludeAdminID: promoted.ID,
				Metadata: map[string]string{
					"userId":     promoted.ID.Hex(),
					"actorName":  promoted.Name,
					"actorPhone": promoted.PhoneNumber,
					"role":       "admin",
				},
			})
		},
	}
}

func sanitizeOptionalAdminName(raw string) string {
	clean := strings.TrimSpace(raw)
	clean = strings.ReplaceAll(clean, "<", "&lt;")
	clean = strings.ReplaceAll(clean, ">", "&gt;")
	if len(clean) > 100 {
		clean = clean[:100]
	}
	if len(clean) < 2 {
		return ""
	}
	return clean
}

type promoteAdminResult struct {
	User         models.User
	Token        string
	RefreshToken string
	StatusCode   int
	ErrorMsg     string
}

func promoteUserToAdminSync(ctx context.Context, userId primitive.ObjectID, requestedName string, deps promoteAdminDeps) promoteAdminResult {
	if deps.findUserByID == nil || deps.updateAndFetchAdmin == nil {
		return promoteAdminResult{StatusCode: http.StatusServiceUnavailable, ErrorMsg: "Authentication service unavailable"}
	}
	if deps.generateJWT == nil {
		deps.generateJWT = utils.GenerateJWT
	}
	if deps.generateRefresh == nil {
		deps.generateRefresh = utils.GenerateRefreshToken
	}

	existing, err := deps.findUserByID(ctx, userId)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return promoteAdminResult{StatusCode: http.StatusNotFound, ErrorMsg: "User not found"}
		}
		return promoteAdminResult{StatusCode: config.DBErrorHTTPStatus(err), ErrorMsg: "Failed to load user account"}
	}

	wasAdmin := existing.Role == "admin"
	setFields := bson.M{"role": "admin"}
	if strings.TrimSpace(existing.Name) == "" {
		// New phone accounts created during OTP verification start with an empty name;
		// ensure promoted admin profiles carry a non-empty name for onboarding checks and alerts.
		targetName := sanitizeOptionalAdminName(requestedName)
		if targetName == "" {
			targetName = "Admin"
		}
		setFields["name"] = targetName
	}

	promoted, err := deps.updateAndFetchAdmin(ctx, userId, setFields)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return promoteAdminResult{StatusCode: http.StatusNotFound, ErrorMsg: "User not found"}
		}
		return promoteAdminResult{StatusCode: config.DBErrorHTTPStatus(err), ErrorMsg: "Failed to promote user to admin"}
	}
	if strings.TrimSpace(promoted.Name) == "" {
		if nameVal, ok := setFields["name"].(string); ok && nameVal != "" {
			promoted.Name = nameVal
		}
	}
	promoted.Role = "admin"

	jwtToken, err := deps.generateJWT(promoted.ID, promoted.TokenVersion)
	if err != nil {
		return promoteAdminResult{StatusCode: http.StatusInternalServerError, ErrorMsg: "Failed to generate session token"}
	}
	refreshToken, err := deps.generateRefresh(promoted.ID, promoted.TokenVersion)
	if err != nil {
		return promoteAdminResult{StatusCode: http.StatusInternalServerError, ErrorMsg: "Failed to generate refresh token"}
	}

	if !wasAdmin && deps.notifyNewAdmin != nil {
		deps.notifyNewAdmin(promoted)
	}

	return promoteAdminResult{
		User:         promoted,
		Token:        jwtToken,
		RefreshToken: refreshToken,
		StatusCode:   http.StatusOK,
	}
}

func PromoteAdmin(c *gin.Context) {
	// Must be protected by generic AuthMiddleware so we know WHO to promote
	userIdVal, exists := c.Get("userId")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	userId, ok := userIdVal.(primitive.ObjectID)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	// SECURITY: Rate-limit admin promotion attempts (max 5 per 10 minutes per user/IP)
	// to prevent brute-forcing ADMIN_SECRET_KEY.
	rateKey := "promote_admin:" + userId.Hex() + ":" + c.ClientIP()
	if !checkAuthActionRateLimit(rateKey, 5, 10*time.Minute) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many admin promotion attempts. Please try again later."})
		return
	}

	var body struct {
		SecretKey string `json:"secret_key"`
		Name      string `json:"name"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	providedKey := strings.TrimSpace(body.SecretKey)
	expectedKey := strings.TrimSpace(os.Getenv("ADMIN_SECRET_KEY"))

	// SECURITY: ADMIN_SECRET_KEY must always be set. No hardcoded fallback.
	if expectedKey == "" {
		log.Println("[SECURITY] ADMIN_SECRET_KEY environment variable is not set — blocking admin promotion")
		c.JSON(http.StatusForbidden, gin.H{"error": "Admin promotion is not configured on this server"})
		return
	}

	// SECURITY: Use constant-time comparison to prevent timing side-channel attacks
	if subtle.ConstantTimeCompare([]byte(providedKey), []byte(expectedKey)) != 1 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid admin secret key"})
		return
	}

	dbCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	res := promoteUserToAdminSync(dbCtx, userId, body.Name, defaultPromoteAdminDeps())
	if res.StatusCode != http.StatusOK {
		c.JSON(res.StatusCode, gin.H{"error": res.ErrorMsg})
		return
	}
	middleware.InvalidateAuthUserCache(userId)

	c.JSON(http.StatusOK, gin.H{
		"message":       "Successfully promoted to admin",
		"token":         res.Token,
		"refresh_token": res.RefreshToken,
		"user":          res.User,
	})
}

func RefreshToken(c *gin.Context) {
	clientIP := c.ClientIP()
	// Generous shared-CGNAT IP ceiling prevents unauthenticated flooding while avoiding
	// false throttling across distinct users sharing mobile carrier NAT IPs.
	if !checkAuthActionRateLimit("refresh_ip:"+clientIP, 300, 1*time.Minute) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many token refresh requests. Please slow down."})
		return
	}

	var body struct {
		RefreshToken string `json:"refresh_token"`
	}
	if c.Request != nil && c.Request.Body != nil && c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
			return
		}
	}

	tokenStr := strings.TrimSpace(body.RefreshToken)
	if tokenStr == "" {
		// Fall back to Authorization header if not in JSON body
		authHeader := c.GetHeader("Authorization")
		parts := strings.Split(authHeader, " ")
		if len(parts) == 2 && parts[0] == "Bearer" {
			tokenStr = parts[1]
		}
	}

	if tokenStr == "" {
		if !checkAuthActionRateLimit("refresh_invalid:"+clientIP, 20, 1*time.Minute) {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many token refresh requests. Please slow down."})
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Refresh token is required"})
		return
	}

	userId, tokenVersion, err := utils.ValidateRefreshToken(tokenStr)
	if err != nil {
		if !checkAuthActionRateLimit("refresh_invalid:"+clientIP, 20, 1*time.Minute) {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many token refresh requests. Please slow down."})
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or expired refresh token"})
		return
	}

	// Enforce strict per-user limit (30/min) after signature validation so CGNAT peers stay isolated
	if !checkAuthActionRateLimit("refresh_user:"+userId.Hex(), 30, 1*time.Minute) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many token refresh requests. Please slow down."})
		return
	}

	dbCtx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()

	usersCol := getAuthUsersCollection()
	if usersCol == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Authentication service temporarily unavailable"})
		return
	}

	var user struct {
		ID           primitive.ObjectID `bson:"_id"`
		TokenVersion int                `bson:"token_version"`
	}
	err = usersCol.FindOne(dbCtx, bson.M{"_id": userId}, options.FindOne().SetProjection(bson.M{"token_version": 1})).Decode(&user)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Session revoked or user not found"})
			return
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Authentication service temporarily unavailable"})
		return
	}
	if user.TokenVersion != tokenVersion {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Session revoked or user not found"})
		return
	}

	newToken, err := utils.GenerateJWT(user.ID, user.TokenVersion)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate new session token"})
		return
	}

	newRefreshToken, err := utils.GenerateRefreshToken(user.ID, user.TokenVersion)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to generate refresh token"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"token":         newToken,
		"refresh_token": newRefreshToken,
	})
}

