package routes

import (
	"context"
	"net/http"
	"time"

	"raahi-backend/config"
	"raahi-backend/controllers"
	"raahi-backend/middleware"

	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson"
)

func RegisterRoutes(r *gin.Engine) {
	// Fast unauthenticated health & readiness probes for Cloud Run / load balancers
	r.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})
	r.GET("/ready", func(c *gin.Context) {
		if config.Database == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not_ready", "error": "database not initialized"})
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		if err := config.Database.RunCommand(ctx, bson.D{{Key: "ping", Value: 1}}).Err(); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not_ready", "error": "database unreachable"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready"})
	})

	api := r.Group("/api")

	auth := api.Group("/auth")
	{
		auth.POST("/firebase-verify", middleware.OTPRateLimiter(), controllers.VerifyFirebaseToken)
		auth.POST("/otp/send", middleware.OTPRateLimiter(), controllers.VerifyFirebaseToken)
		auth.POST("/otp/verify", middleware.OTPRateLimiter(), controllers.VerifyFirebaseToken)
		auth.POST("/refresh", controllers.RefreshToken)
		auth.POST("/promote-admin", middleware.AuthMiddleware(), controllers.PromoteAdmin)
	}

	rides := api.Group("/rides")
	rides.Use(middleware.AuthMiddleware(), middleware.GlobalRateLimiter(60, 1*time.Minute, "rides"))
	{
		// Static routes MUST come before wildcard /:rideId to avoid shadowing
		rides.POST("/create", controllers.CreateRide)
		rides.GET("/available", controllers.GetAvailableRides)
		rides.GET("/route-preview", controllers.RoutePreview)
		rides.GET("/requests", controllers.GetDriverRequests)
		rides.GET("/bookings", controllers.GetPassengerBookings)
		rides.PUT("/bookings/:bookingId", controllers.UpdateBookingStatus)
		rides.POST("/recent", controllers.SaveRecentRide)
		rides.GET("/recent", controllers.GetRecentRides)
		rides.POST("/viewed", controllers.MarkNotificationsViewed)
		// Wildcard routes come LAST
		rides.GET("/:rideId", controllers.GetRideDetails)
		rides.POST("/:rideId/book", controllers.BookRide)
		rides.POST("/:rideId/block-seat", controllers.ToggleBlockSeat)
		rides.PUT("/:rideId/start", controllers.StartRide)
		rides.PUT("/:rideId/complete", controllers.CompleteRide)
	}

	notifs := api.Group("/notifications")
	notifs.Use(middleware.AuthMiddleware(), middleware.GlobalRateLimiter(60, 1*time.Minute, "notifications"))
	{
		notifs.GET("/", controllers.GetMyNotifications)
		notifs.GET("/unread-count", controllers.GetUnreadNotificationCount)
		notifs.PUT("/read-all", controllers.MarkAllNotificationsRead)
		notifs.PUT("/:id/read", controllers.MarkNotificationRead)
		notifs.DELETE("/clear", controllers.ClearAllNotifications)
		notifs.POST("/test-push", controllers.TestPushNotification)
	}

	user := api.Group("/user")
	user.Use(middleware.AuthMiddleware(), middleware.GlobalRateLimiter(60, 1*time.Minute, "user"))
	{
		user.GET("/profile", controllers.GetProfile)
		user.PUT("/profile", controllers.UpdateProfile)
		user.GET("/trusted-contacts", controllers.GetTrustedContacts)
		user.PUT("/trusted-contacts", controllers.UpdateTrustedContacts)
		user.POST("/logout", controllers.Logout)
		user.PUT("/fcm-token", controllers.UpdateFCMToken)
		user.DELETE("/fcm-token", controllers.RemoveFCMToken)
	}

	location := api.Group("/location")
	location.Use(middleware.AuthMiddleware())
	{
		location.GET("/landmarks", middleware.GlobalRateLimiter(30, 1*time.Minute, "location"), controllers.GetNearbyLandmarks)
		location.GET("/search", middleware.GlobalRateLimiter(120, 1*time.Minute, "location_search"), controllers.SearchLocations)
	}

	// A driver registration needs 4-5 documents; allow retries/re-picks without hitting the limit.
	api.POST("/upload", middleware.AuthMiddleware(), middleware.GlobalRateLimiter(30, 1*time.Minute, "upload"), controllers.UploadFile)

	chat := api.Group("/chat")
	chat.Use(middleware.AuthMiddleware(), middleware.GlobalRateLimiter(60, 1*time.Minute, "chat"))
	{
		chat.GET("/:bookingId", controllers.GetMessages)
		chat.GET("/:bookingId/contact", controllers.GetChatContact)
		chat.POST("/:bookingId", controllers.SendMessage)
		chat.POST("/:bookingId/read", controllers.MarkMessagesRead)
	}

	reviews := api.Group("/reviews")
	// Higher group limit so GET /can-review checks don't exhaust the quota before the POST fires
	reviews.Use(middleware.AuthMiddleware(), middleware.GlobalRateLimiter(60, 1*time.Minute, "reviews"))
	{
		// Tighter per-user limit on submit to prevent spam (5 submissions per minute).
		// Uses a distinct label so GET /can-review calls don't burn the POST budget.
		reviews.POST("/", middleware.GlobalRateLimiter(5, 1*time.Minute, "reviews:submit"), controllers.SubmitReview)
		reviews.GET("/driver/:driverId", controllers.GetDriverReviews)
		reviews.GET("/can-review/:rideId", controllers.CheckCanReview)
	}

	admin := api.Group("/admin")
	admin.Use(middleware.AuthMiddleware(), middleware.AdminOnlyMiddleware(), middleware.GlobalRateLimiter(30, 1*time.Minute, "admin"))
	{
		admin.GET("/stats", controllers.AdminStats)
		admin.GET("/bookings", controllers.AdminBookings)
		admin.GET("/bookings/detail", controllers.AdminGetBookingDetails)
		admin.GET("/drivers", controllers.AdminDrivers)
		admin.POST("/drivers/:driverId/verify", controllers.AdminVerifyDriver)
		admin.POST("/drivers/:driverId/rekyc", controllers.AdminRequestReKYC)
		admin.DELETE("/drivers/:driverId", controllers.AdminDeleteDriver)
		admin.GET("/rides", controllers.AdminRidesList)
		admin.GET("/routes", controllers.AdminRoutesAnalytics)
		admin.GET("/parcels", controllers.AdminParcels)
		admin.GET("/users", controllers.AdminUsersList)
		admin.DELETE("/users/incomplete", controllers.AdminCleanupIncompleteUsers)
		admin.POST("/users/cleanup-incomplete", controllers.AdminCleanupIncompleteUsers)
		admin.GET("/reports/:type", controllers.AdminReports)
		admin.GET("/reviews/driver/:driverId", controllers.GetDriverReviews)
		admin.POST("/location/reindex", controllers.AdminReindexLocations)
	}
}
