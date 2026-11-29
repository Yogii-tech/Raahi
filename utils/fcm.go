package utils

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"firebase.google.com/go/v4/messaging"
	"go.mongodb.org/mongo-driver/bson"
	"google.golang.org/api/option"
	"raahi-backend/config"
)

// webAppURL returns the canonical HTTPS origin of the GoRaahi web app.
// It reads WEB_APP_URL from the environment (set in Cloud Run / .env).
// Falls back to https://goraahi.in so existing deployments need no change.
func webAppURL() string {
	u := strings.TrimRight(os.Getenv("WEB_APP_URL"), "/")
	if u == "" {
		u = "https://goraahi.in"
	}
	return u
}

// absURL converts a relative path (e.g. "/logo192.png") to an absolute URL
// using webAppURL() as the base. Absolute URLs are returned unchanged.
func absURL(path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	return webAppURL() + "/" + strings.TrimLeft(path, "/")
}

var fcmClient *messaging.Client
var firebaseAuthClient *auth.Client

// InitFCM initializes the Firebase Admin SDK using available credentials.
// It tries the following in order:
// 1. FIREBASE_CREDENTIALS_FILE environment variable (path to JSON file)
// 2. FIREBASE_SERVICE_ACCOUNT_JSON environment variable (raw JSON string)
// 3. "serviceAccountKey.json" in the current working directory
// 4. Google Application Default Credentials (ADC) on Cloud Run/GCP
func InitFCM() {
	var app *firebase.App
	var err error
	ctx := context.Background()

	fbProjectID := os.Getenv("FIREBASE_PROJECT_ID")
	if fbProjectID == "" {
		fbProjectID = "project-4e312d2c-0d4c-4929-860" // fallback for backward compat
	}
	fbConfig := &firebase.Config{
		ProjectID: fbProjectID,
	}

	credFile := os.Getenv("FIREBASE_CREDENTIALS_FILE")
	serviceAccountJSON := os.Getenv("FIREBASE_SERVICE_ACCOUNT_JSON")

	if credFile != "" {
		if _, statErr := os.Stat(credFile); statErr == nil {
			opt := option.WithCredentialsFile(credFile)
			app, err = firebase.NewApp(ctx, fbConfig, opt)
			if err == nil {
				log.Printf("[FCM] Initialized using FIREBASE_CREDENTIALS_FILE (%s)", credFile)
			}
		}
	}

	if app == nil && serviceAccountJSON != "" {
		opt := option.WithCredentialsJSON([]byte(serviceAccountJSON))
		app, err = firebase.NewApp(ctx, fbConfig, opt)
		if err == nil {
			log.Println("[FCM] Initialized using FIREBASE_SERVICE_ACCOUNT_JSON env var")
		}
	}

	if app == nil {
		defaultKeyPath := "serviceAccountKey.json"
		if _, statErr := os.Stat(defaultKeyPath); statErr == nil {
			opt := option.WithCredentialsFile(defaultKeyPath)
			app, err = firebase.NewApp(ctx, fbConfig, opt)
			if err == nil {
				log.Println("[FCM] Initialized using local serviceAccountKey.json")
			}
		}
	}

	if app == nil {
		// Fallback to Application Default Credentials (ADC) on Google Cloud Run
		app, err = firebase.NewApp(ctx, fbConfig)
		if err == nil {
			log.Println("[FCM] Initialized using Google Application Default Credentials (ADC)")
		}
	}

	if err != nil || app == nil {
		log.Printf("[FCM] Failed to initialize Firebase app: %v", err)
		return
	}

	client, err := app.Messaging(ctx)
	if err != nil {
		log.Printf("[FCM] Failed to get FCM client: %v", err)
	} else {
		fcmClient = client
		log.Println("[FCM] Firebase Cloud Messaging initialized successfully")
	}

	aClient, aErr := app.Auth(ctx)
	if aErr != nil {
		log.Printf("[Firebase Auth] Failed to get Auth client: %v", aErr)
	} else {
		firebaseAuthClient = aClient
		log.Println("[Firebase Auth] Firebase Auth client initialized successfully")
	}
}

func GetFirebaseAuth() *auth.Client {
	return firebaseAuthClient
}

// CollectTokens takes a legacy single token string and a slice of token strings,
// and returns a deduplicated list of non-empty tokens.
func CollectTokens(legacyToken string, tokenList []string) []string {
	seen := make(map[string]bool)
	var result []string
	if strings.TrimSpace(legacyToken) != "" {
		t := strings.TrimSpace(legacyToken)
		seen[t] = true
		result = append(result, t)
	}
	for _, t := range tokenList {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			result = append(result, t)
		}
	}
	return result
}

// SendPushToTokens sends a push notification to one or multiple FCM device tokens.
func SendPushToTokens(tokens []string, title, body string, data map[string]string) {
	if err := SendPushToTokensErr(tokens, title, body, data); err != nil {
		log.Printf("[FCM] SendPushToTokens warning: %v", err)
	}
}

// SendPushToTokensErr sends a push notification to one or multiple FCM tokens
// and returns an error if dispatch fails.
func SendPushToTokensErr(tokens []string, title, body string, data map[string]string) error {
	validTokens := CollectTokens("", tokens)
	if len(validTokens) == 0 {
		return fmt.Errorf("no valid FCM tokens provided")
	}
	if len(validTokens) == 1 {
		return SendPushNotification(validTokens[0], title, body, data)
	}
	return SendMulticastPushErr(validTokens, title, body, data)
}

// removeFCMToken cleans up stale tokens from the database when a user uninstalls the app or token expires
func removeFCMToken(token string) {
	removeFCMTokenWithContext(context.Background(), token)
}

func removeFCMTokenWithContext(parent context.Context, token string) {
	if config.Database == nil {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()

	usersCol := config.Database.Collection("users")
	_, pullErr := usersCol.UpdateMany(
		ctx,
		bson.M{"fcm_tokens": token},
		bson.M{"$pull": bson.M{"fcm_tokens": token}},
	)
	_, unsetErr := usersCol.UpdateMany(
		ctx,
		bson.M{"fcm_token": token},
		bson.M{"$unset": bson.M{"fcm_token": ""}},
	)
	if pullErr != nil || unsetErr != nil {
		log.Printf("[FCM] Failed to remove stale token from DB (pull=%v, unset=%v)", pullErr, unsetErr)
	} else {
		log.Printf("[FCM] Successfully removed stale token from DB")
	}
}

const fcmMulticastBatchSize = 500

func cloneFCMData(title, body string, data map[string]string) map[string]string {
	cloned := make(map[string]string, len(data)+2)
	for k, v := range data {
		if k == "" {
			continue
		}
		cloned[k] = v
	}
	if _, ok := cloned["title"]; !ok && title != "" {
		cloned["title"] = title
	}
	if _, ok := cloned["body"]; !ok && body != "" {
		cloned["body"] = body
	}
	return cloned
}

func buildWebpushTag(data map[string]string) string {
	if data == nil {
		return ""
	}
	notifType := strings.TrimSpace(data["type"])
	if notifType == "" {
		notifType = "general"
	}
	key := strings.TrimSpace(data["relatedId"])
	if key == "" {
		key = strings.TrimSpace(data["bookingId"])
	}
	if key == "" {
		key = strings.TrimSpace(data["notificationId"])
	}
	if key == "" {
		return ""
	}
	return notifType + "-" + key
}

func buildFCMPlatformConfigs(title, body string, data map[string]string) (*messaging.AndroidConfig, *messaging.APNSConfig, *messaging.WebpushConfig) {
	targetLink := webAppURL()
	if u, ok := data["url"]; ok && u != "" {
		targetLink = absURL(u)
	}

	androidCfg := &messaging.AndroidConfig{
		Priority: "high",
		Notification: &messaging.AndroidNotification{
			ChannelID:             "raahi_high_importance",
			Sound:                 "default",
			DefaultSound:          true,
			DefaultVibrateTimings: true,
		},
	}

	apnsCfg := &messaging.APNSConfig{
		Headers: map[string]string{
			"apns-priority":  "10",
			"apns-push-type": "alert",
		},
		Payload: &messaging.APNSPayload{
			Aps: &messaging.Aps{
				Alert: &messaging.ApsAlert{
					Title: title,
					Body:  body,
				},
				Sound:            "default",
				Badge:            intPtr(1),
				MutableContent:   true,
				ContentAvailable: true,
			},
		},
	}

	webNotif := &messaging.WebpushNotification{
		Title:              title,
		Body:               body,
		RequireInteraction: true,
		// Icon and Badge MUST be absolute HTTPS URLs — relative paths are rejected by Chrome.
		Icon:  absURL("/logo192.png"),
		Badge: absURL("/logo192.png"),
	}
	if tag := buildWebpushTag(data); tag != "" {
		webNotif.Tag = tag
	}

	webpushCfg := &messaging.WebpushConfig{
		Headers: map[string]string{
			"Urgency": "high",
			"TTL":     "86400",
		},
		Notification: webNotif,
		FCMOptions: &messaging.WebpushFCMOptions{
			Link: targetLink,
		},
	}

	return androidCfg, apnsCfg, webpushCfg
}

// SendPushNotification sends a push notification to a single FCM device token.
// The notification block makes the OS display it on the lock screen even when the app is closed.
// The data block carries extra key-value pairs for deep-linking inside the app.
func SendPushNotification(fcmToken, title, body string, data map[string]string) error {
	if fcmClient == nil {
		log.Printf("[FCM] Error: FCM client is nil!")
		return fmt.Errorf("FCM client is not initialized on server")
	}
	if fcmToken == "" {
		return fmt.Errorf("FCM token is empty")
	}

	payloadData := cloneFCMData(title, body, data)
	androidCfg, apnsCfg, webpushCfg := buildFCMPlatformConfigs(title, body, payloadData)
	msg := &messaging.Message{
		Token: fcmToken,
		Notification: &messaging.Notification{
			Title: title,
			Body:  body,
		},
		Data:    payloadData,
		Android: androidCfg,
		APNS:    apnsCfg,
		Webpush: webpushCfg,
	}

	var err error
	var resp string

	for attempt := 1; attempt <= 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, err = fcmClient.Send(ctx, msg)
		cancel()
		if err == nil {
			log.Printf("[FCM] Push sent successfully: %s", resp)
			return nil
		}

		if messaging.IsUnregistered(err) {
			log.Printf("[FCM] Token is unregistered. Cleaning up DB...")
			tok := fcmToken
			SubmitBackgroundTask(func(bgCtx context.Context) {
				removeFCMTokenWithContext(bgCtx, tok)
			})
			return fmt.Errorf("FCM token is unregistered/invalid: %v", err)
		}

		if messaging.IsUnavailable(err) || messaging.IsInternal(err) {
			log.Printf("[FCM] Transient error on attempt %d: %v. Retrying...", attempt, err)
			time.Sleep(500 * time.Millisecond)
			continue
		}

		break
	}

	log.Printf("[FCM] Failed to send push after retries: %v", err)
	return err
}

// SendMulticastPush sends the same notification to multiple FCM tokens (e.g. admin broadcast).
func SendMulticastPush(tokens []string, title, body string, data map[string]string) {
	if err := SendMulticastPushErr(tokens, title, body, data); err != nil {
		log.Printf("[FCM] Multicast push warning: %v", err)
	}
}

// SendMulticastPushErr sends the same notification to multiple FCM tokens in batches of 500
// and returns an error if FCM is uninitialized or dispatch fails.
func SendMulticastPushErr(tokens []string, title, body string, data map[string]string) error {
	if fcmClient == nil {
		return fmt.Errorf("FCM client is not initialized on server")
	}
	validTokens := CollectTokens("", tokens)
	if len(validTokens) == 0 {
		return fmt.Errorf("no valid FCM tokens provided")
	}

	payloadData := cloneFCMData(title, body, data)
	androidCfg, apnsCfg, webpushCfg := buildFCMPlatformConfigs(title, body, payloadData)
	var staleTokens []string
	var totalSuccess, totalFailure int
	var firstErr error

	for start := 0; start < len(validTokens); start += fcmMulticastBatchSize {
		end := start + fcmMulticastBatchSize
		if end > len(validTokens) {
			end = len(validTokens)
		}
		batch := validTokens[start:end]

		msg := &messaging.MulticastMessage{
			Tokens: batch,
			Notification: &messaging.Notification{
				Title: title,
				Body:  body,
			},
			Data:    payloadData,
			Android: androidCfg,
			APNS:    apnsCfg,
			Webpush: webpushCfg,
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, err := fcmClient.SendEachForMulticast(ctx, msg)
		cancel()
		if err != nil {
			log.Printf("[FCM] Multicast push batch (%d-%d) failed: %v", start, end, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		totalSuccess += resp.SuccessCount
		totalFailure += resp.FailureCount

		if resp.FailureCount > 0 {
			for i, response := range resp.Responses {
				if response.Error != nil {
					if firstErr == nil {
						firstErr = response.Error
					}
					if messaging.IsUnregistered(response.Error) {
						staleTokens = append(staleTokens, batch[i])
					}
				}
			}
		}
	}

	log.Printf("[FCM] Multicast push: %d success, %d failure (tokens=%d)", totalSuccess, totalFailure, len(validTokens))

	// Clean up any stale tokens in bulk
	if len(staleTokens) > 0 {
		tokensToRemove := append([]string(nil), staleTokens...)
		SubmitBackgroundTask(func(bgCtx context.Context) {
			if config.Database == nil {
				return
			}
			ctxCleanup, cancel := context.WithTimeout(bgCtx, 10*time.Second)
			defer cancel()

			usersCol := config.Database.Collection("users")
			_, pullErr := usersCol.UpdateMany(
				ctxCleanup,
				bson.M{"fcm_tokens": bson.M{"$in": tokensToRemove}},
				bson.M{"$pull": bson.M{"fcm_tokens": bson.M{"$in": tokensToRemove}}},
			)
			_, unsetErr := usersCol.UpdateMany(
				ctxCleanup,
				bson.M{"fcm_token": bson.M{"$in": tokensToRemove}},
				bson.M{"$unset": bson.M{"fcm_token": ""}},
			)
			if pullErr != nil || unsetErr != nil {
				log.Printf("[FCM] Failed to bulk remove stale tokens (pull=%v, unset=%v)", pullErr, unsetErr)
			} else {
				log.Printf("[FCM] Successfully removed %d stale tokens", len(tokensToRemove))
			}
		})
	}

	if totalSuccess == 0 && firstErr != nil {
		return firstErr
	}
	return nil
}

func intPtr(i int) *int {
	return &i
}
