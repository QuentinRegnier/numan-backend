package api

import (
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	admin_article_handlers "github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/article_handlers"
	admin_gdpr_handlers "github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/gdpr_handlers"
	admin_map_handlers "github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/map_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/variables_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/article_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/billing_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/comment_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/community_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/conversation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/feed_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/gdpr_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/like_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/map_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/media_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/member_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/message_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/notification_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/post_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/profile_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/relation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/report_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/repost_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/saved_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/search_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/security_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/sync_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/telemetry_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/two_factor_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_settings_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/websocket"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/gin-gonic/gin"
)

// SetupRoutes configure l'ensemble complet des middlewares et routes (mode monolith).
func SetupRoutes(r *gin.Engine) {
	SetupCommonMiddlewares(r)
	SetupWebSocketRoutes(r)
	SetupRESTRoutes(r)
}

// SetupCommonMiddlewares applique les middlewares globaux partagés entre REST et WebSocket.
func SetupCommonMiddlewares(r *gin.Engine) {
	// =========================================================================
	// 0. Middleware GLOBAL (S'applique à TOUTES les routes)
	// =========================================================================

	// 1. GUILLOTINE : Coupe les requêtes obèses avant même de les lire en RAM (Protège la RAM)
	r.Use(middleware.MaxBodySize())

	// 2. ANTI-SPAM : Bloque les attaques DDoS applicatives via Redis (Protège le CPU et BDD)
	r.Use(middleware.RateLimiter())

	// 3. CORS : Active la gestion automatique des OPTIONS et du CORS
	r.Use(middleware.CORSMiddleware())

	// 4. CLIENT META : Extrait l'IP client, le port source et le hash UA pour les logs techniques LCEN et l'audit CNIL
	r.Use(middleware.ClientMetaMiddleware())
}

// SetupWebSocketRoutes monte uniquement le point d'entrée WebSocket sécurisé (mode ws_node ou monolith).
func SetupWebSocketRoutes(r *gin.Engine) {
	wsGroup := r.Group("/")
	wsGroup.Use(middleware.JWTMiddleware())
	wsGroup.Use(middleware.HMACMiddleware())

	// --- Websocket ---
	wsGroup.GET("/ws", websocket.ServeWS)
}

// SetupRESTRoutes monte les routes publiques, sécurisées, admin et modération (mode api_node ou monolith).
func SetupRESTRoutes(r *gin.Engine) {
	// =========================================================================
	// 1. ROUTES PUBLIQUES (Aucune sécu ou sécu spécifique interne)
	// =========================================================================

	// Authentification (Sécu interne spécifique)
	r.POST("/signup", auth_handlers.SignUpHandler)                         //
	r.POST("/login", auth_handlers.LoginHandler)                           //
	r.POST("/check-username", user_settings_handlers.CheckUsernameHandler) //
	r.POST("/verify-2fa/email", two_factor_handlers.VerifyTwoFactorEmailHandler)
	r.POST("/verify-2fa/totp", two_factor_handlers.VerifyTwoFactorTOTPHandler)
	r.POST("/verify-2fa/passkey", two_factor_handlers.VerifyTwoFactorPasskeyHandler)
	r.POST("/verify-2fa/email/send", two_factor_handlers.SendTwoFactorEmailCodeHandler)

	// Renouvellement de Tokens (Ratchet / Master)
	// Ces routes gèrent leur propre sécurité (HMAC spécial, checks BDD...)
	r.POST("/refresh/jwt", security_handlers.RefreshJWT)
	r.POST("/refresh/master", security_handlers.RefreshMaster)

	// =========================================================================
	// 2. ROUTES SÉCURISÉES (JWT + HMAC + RATCHET)
	// Toutes les routes ci-dessous nécessitent :
	// - Un JWT valide (Identity)
	// - Une signature HMAC valide (Integrity & Anti-Replay)
	// =========================================================================

	// On crée un groupe "plat" qui applique les deux middlewares d'un coup
	secured := r.Group("/")
	secured.Use(middleware.JWTMiddleware())  // 1. Qui est-ce ? (Populate context with UserID & FirebaseInstallationIDs)
	secured.Use(middleware.HMACMiddleware()) // 2. Est-ce authentique ? (Check Signature with Redis Secret)

	// --- User ---
	secured.POST("/logout", auth_handlers.LogoutHandler)                  //
	secured.GET("/session/get", auth_handlers.GetSessionsHandler)         //
	secured.DELETE("/session/delete", auth_handlers.DeleteSessionHandler) //
	secured.POST("/profile/get", profile_handlers.GetProfileHandler)
	secured.POST("/certification", auth_handlers.AddCertificationHandler)
	secured.POST("/auth/2fa/setup", two_factor_handlers.SetupTwoFactorHandler)
	secured.POST("/auth/2fa/confirm", two_factor_handlers.ConfirmTwoFactorSetupHandler)
	secured.POST("/auth/2fa/disable", two_factor_handlers.DisableTwoFactorHandler)
	secured.GET("/auth/passkeys", two_factor_handlers.GetPasskeysHandler)
	secured.DELETE("/auth/passkeys", two_factor_handlers.DeletePasskeyHandler)

	// --- RGPD / Effacement de compte (Art. 17) ---
	secured.DELETE("/users/me", gdpr_handlers.RequestAccountDeletionHandler)
	secured.POST("/users/me/delete-request", gdpr_handlers.RequestAccountDeletionHandler)
	secured.POST("/users/me/cancel-deletion", gdpr_handlers.CancelAccountDeletionHandler)
	secured.GET("/users/me/deletion-status", gdpr_handlers.GetDeletionStatusHandler)

	// --- Recommandations d'Utilisateurs ---
	secured.POST("/users/recommendations", user_recommendation_handlers.GetUserRecommendationsHandler)
	secured.POST("/users/recommendations/force", user_recommendation_handlers.ForceUserRecommendationsHandler)
	secured.POST("/users/recommendations/skips", user_recommendation_handlers.SkipUserRecommendationHandler)

	// --- Recommandations de Communautés Publiques ---
	secured.POST("/communities/recommendations", community_recommendation_handlers.GetCommunityRecommendationsHandler)

	// --- Posts ---
	secured.POST("/feed/get", feed_handlers.GetFeedHandler)       //
	secured.POST("/feed/get/force", feed_handlers.GetFeedHandler) // Pull-To-Refresh explicite
	secured.POST("/posts/get", post_handlers.GetPostHandler)
	secured.POST("/posts/user/get", post_handlers.GetUserPostsHandler)                             // Profil d'un utilisateur (non)
	secured.POST("/posts/set", middleware.TrustScoreMiddleware(), post_handlers.CreatePostHandler) // Vérifie le TrustScore (<0.40 -> Quarantaine)
	secured.PUT("/posts/update", post_handlers.UpdatePostHandler)                                  //
	secured.DELETE("/posts/delete", post_handlers.DeletePostHandler)                               //

	// --- Notifications ---
	secured.POST("/notifications/get", notification_handlers.GetNotificationsHandler) //
	secured.POST("/notifications/read", notification_handlers.ReadNotificationsHandler)

	// --- Sync ---
	secured.PATCH("/sync/telemetry", telemetry_handlers.SyncTelemetryHandler) //
	secured.POST("/sync/inbox", sync_handlers.SyncInboxHandler)               //
	secured.POST("/sync/identity", sync_handlers.SyncIdentityHandler)         //
	secured.POST("/sync/activity", sync_handlers.SyncActivityHandler)         //
	secured.POST("/sync/deltas", sync_handlers.GetDeltasHandler)
	secured.POST("/sync/messages", sync_handlers.SyncMessagesHandler)
	// NL-7 : Synchronisation des interactions locales & multi-appareils
	secured.POST("/sync/interactions/delta", sync_handlers.SyncInteractionsDeltaHandler)
	secured.POST("/sync/interactions/ack", sync_handlers.AckInteractionsSyncHandler)
	secured.POST("/sync/interactions/snapshot", sync_handlers.RequestInteractionSnapshotHandler)
	secured.POST("/sync/interactions/snapshot/status", sync_handlers.GetInteractionSnapshotStatusHandler)
	secured.POST("/sync/interactions/snapshot/download", sync_handlers.DownloadInteractionSnapshotHandler)
	secured.POST("/sync/interactions/device/register", sync_handlers.RegisterInteractionDeviceHandler)
	secured.POST("/sync/interactions/device/invalidate", sync_handlers.InvalidateInteractionDeviceHandler)

	// --- Actions Sociales ---
	secured.POST("/like/post/set", like_handlers.LikePostHandler)       //
	secured.POST("/like/post/get", like_handlers.GetPostLikesHandler)   //
	secured.POST("/like/comment/set", like_handlers.LikeCommentHandler) //

	secured.POST("/comment/get", comment_handlers.GetCommentsHandler)        //
	secured.POST("/comment/set", comment_handlers.CreateCommentHandler)      //
	secured.PUT("/comment/update", comment_handlers.UpdateCommentHandler)    //
	secured.DELETE("/comment/delete", comment_handlers.DeleteCommentHandler) //

	secured.POST("/follow/set", relation_handlers.FollowHandler) //
	secured.POST("/follow/get", relation_handlers.GetFollowersHandler)
	secured.DELETE("/follow/delete", relation_handlers.UnFollowHandler) //
	secured.POST("/friend/set", relation_handlers.FriendHandler)        //
	secured.POST("/friend/get", relation_handlers.GetFriendsHandler)
	secured.DELETE("/friend/delete", relation_handlers.UnFriendHandler) //
	secured.POST("/block/set", relation_handlers.BlockHandler)          //
	secured.POST("/block/get", relation_handlers.GetBlockedUsersHandler)
	secured.DELETE("/block/delete", relation_handlers.UnBlockHandler) //

	secured.POST("/saved/get", saved_handlers.GetSavedPostsHandler)   //
	secured.POST("/saved/set", saved_handlers.SavePostHandler)        //
	secured.DELETE("/saved/delete", saved_handlers.UnsavePostHandler) //

	// Reposts (Republications — alias légers, POST JSON uniquement)
	secured.POST("/repost/set", repost_handlers.CreateRepostHandler)
	secured.POST("/repost/delete", repost_handlers.DeleteRepostHandler)
	secured.POST("/repost/user/get", repost_handlers.GetUserRepostsHandler)

	// --- Reglage ---
	secured.PUT("/settings/profile/update", user_settings_handlers.UpdateProfileHandler)             //
	secured.PUT("/settings/privacy/update", user_settings_handlers.UpdatePrivacyHandler)             //
	secured.PUT("/settings/notifications/update", user_settings_handlers.UpdateNotificationsHandler) //
	secured.PUT("/settings/display/update", user_settings_handlers.UpdateDisplayHandler)             //

	// --- Administration / Modération ---
	secured.POST("/ban", BanHandler)                                            // ℹ️❌
	secured.POST("/restriction", RestrictionHandler)                            // ℹ️❌
	secured.POST("/warning", WarningHandler)                                    // ℹ️❌
	secured.GET("/reports", LoadReportHandler)                                  // ℹ️❌
	secured.DELETE("/report", CloseReportHandler)                               // ℹ️❌
	secured.PUT("/report", UpdateManagerReportHandler)                          // ℹ️❌
	secured.GET("/information-user", LoadAdminInformationUserHandler)           // ℹ️❌
	secured.GET("/information-group", LoadAdminInformationGroupHandler)         // ℹ️❌
	secured.GET("/information-community", LoadAdminInformationCommunityHandler) // ℹ️❌
	secured.GET("/information-post", LoadAdminInformationPostHandler)           // ℹ️❌
	secured.GET("/information-comment", LoadAdminInformationCommentHandler)     // ℹ️❌
	secured.GET("/information-message", LoadAdminInformationMessageHandler)     // ℹ️❌

	// --- Messagerie / Groupes ---
	secured.POST("/conversation/user/get", conversation_handlers.GetUserConversationsHandler)                       //
	secured.POST("/conversation/get", conversation_handlers.GetConversationsHandler)                                //
	secured.POST("/conversation/members/get", member_handlers.GetConversationMembersHandler)                        //
	secured.POST("/conversation/suggest", conversation_handlers.SuggestContactsHandler)                             //
	secured.POST("/conversation/set", conversation_handlers.CreateConversationHandler)                              //
	secured.POST("/conversation/community/set", conversation_handlers.CreateCommunityHandler)                       //
	secured.POST("/conversation/community/members/requests/get", member_handlers.GetCommunityRequestsHandler)       //
	secured.POST("/conversation/community/members/requests/accept", member_handlers.AcceptCommunityRequestHandler)  //
	secured.POST("/conversation/community/members/requests/refusal", member_handlers.RefuseCommunityRequestHandler) // 	//
	secured.PUT("/conversation/update", conversation_handlers.UpdateConversationHandler)                            //
	secured.PATCH("/conversation/settings", member_handlers.UpdateMemberSettingsHandler)                            //
	secured.POST("/conversations/members/mute", member_handlers.MuteMemberHandler)
	secured.POST("/conversations/members/muted", member_handlers.GetMutedMembersHandler)
	secured.POST("/conversation/pin", conversation_handlers.PinConversationHandler)        //
	secured.DELETE("/conversation/unpin", conversation_handlers.UnpinConversationHandler)  //
	secured.DELETE("/conversation/delete", conversation_handlers.LeaveConversationHandler) //
	secured.POST("/conversation/watermarks/get", conversation_handlers.GetWatermarksHandler)
	secured.POST("/messages/get", message_handlers.GetMessagesHandler)                    //
	secured.POST("/messages/reactions/list", message_handlers.GetMessageReactionsHandler) //

	secured.POST("/group/user/set", conversation_handlers.AddMemberHandler) //
	secured.DELETE("/group/user/ban/set", member_handlers.BanMemberHandler) //
	secured.POST("/group/user/ban/get", member_handlers.GetBannedMembersHandler)
	secured.POST("/group/user/ban/delete", member_handlers.UnbanMembersHandler)
	secured.POST("/group/promote/set", member_handlers.PromoteMemberHandler)     //
	secured.DELETE("/group/promote/delete", member_handlers.DemoteMemberHandler) //
	secured.POST("/group/join", conversation_handlers.JoinGroupHandler)          //

	// --- Media (upload déporté sur serverless/upload) ---
	secured.POST("/media/sign", media_handlers.SignMediaHandler) //

	// --- Discovery Map & Points d'Intérêt (POI) ---
	secured.POST("/map/poi/get", map_handlers.GetPOIsInBBoxHandler)
	secured.POST("/map/poi/review/set", map_handlers.SetPOIReviewHandler)
	secured.POST("/map/poi/review/get", map_handlers.GetPOIReviewsHandler)
	secured.DELETE("/map/poi/review/delete", map_handlers.DeletePOIReviewHandler)

	// --- Articles Markdown (Public Object Storage) ---
	secured.POST("/articles/list", article_handlers.ListArticlesHandler)
	secured.POST("/articles/get", article_handlers.GetArticleHandler)

	// --- Recherche ---
	secured.POST("/search/autocomplete/text", search_handlers.AutocompleteTextHandler) //
	secured.POST("/search/autocomplete/tags", search_handlers.AutocompleteTagHandler)  //
	secured.POST("/search/post", search_handlers.SearchPostHandler)                    //

	// --- Report & Moderation Client ---
	secured.POST("/report", middleware.TrustScoreMiddleware(), report_handlers.CreateReportHandler) //
	secured.POST("/moderation/tickets/info/reply", moderation_handlers.ReplyTicketInfoHandler)

	// --- Billing & European Payment Platform (Canonical REST — zero URL business params) ---
	secured.POST("/billing/prices/list", billing_handlers.ListPublicPricesHandler)
	secured.POST("/billing/products/list", billing_handlers.ListPublicProductsHandler)
	secured.POST("/billing/quote", billing_handlers.QuoteHandler)
	secured.POST("/billing/checkout", middleware.BillingMutationRateLimiter("checkout", 5), billing_handlers.CreateCheckoutHandler)
	secured.GET("/billing/entitlement", billing_handlers.GetEntitlementHandler)
	secured.GET("/billing/subscription", billing_handlers.GetSubscriptionHandler)
	secured.POST("/billing/subscription/cancel", middleware.BillingMutationRateLimiter("cancel", 5), billing_handlers.CancelSubscriptionHandler)
	secured.POST("/billing/payments/list", billing_handlers.ListPaymentsHandler)
	secured.POST("/billing/orders/list", billing_handlers.ListUserOrdersHandler)
	secured.POST("/billing/invoices/list", billing_handlers.ListInvoicesHandler)
	secured.POST("/billing/invoices/download", middleware.BillingMutationRateLimiter("invoice_download", 10), billing_handlers.DownloadInvoiceHandler)
	secured.POST("/billing/credit-notes/download", middleware.BillingMutationRateLimiter("credit_note_download", 10), billing_handlers.DownloadCreditNoteHandler)

	// =========================================================================
	// 3. ROUTES ADMIN (JWT + HMAC + RATCHET + WireGuard + Rôle Admin)
	// Toutes les routes ci-dessous nécessitent :
	// - Un JWT valide (Identity)
	// - Une signature HMAC valide (Integrity & Anti-Replay)
	// =========================================================================
	adminGroup := r.Group("/admin")
	adminGroup.Use(middleware.JWTMiddleware())  // 1. Qui est-ce ? (Populate context with UserID & FirebaseInstallationIDs)
	adminGroup.Use(middleware.HMACMiddleware()) // 2. Est-ce authentique ? (Check Signature with Redis Secret)
	adminGroup.Use(middleware.AdminGuard())

	// L'équivalent de ton "Admin.PATCH" devient simplement l'utilisation de ce groupe
	adminGroup.PATCH("/variables/update", variables_handlers.UpdateVariablesHandler)
	adminGroup.GET("/variables/get", variables_handlers.GetVariablesHandler)
	adminGroup.POST("/moderation/audit/resolve", admin_handlers.ResolveAdminAuditHandler)
	adminGroup.POST("/moderation/hard-ban", admin_handlers.AdminHardBanHandler)
	adminGroup.POST("/moderation/pharos-package", admin_handlers.GeneratePHAROSPackageHandler)
	adminGroup.GET("/moderation/delegation-switch", admin_handlers.GetDelegationSwitchHandler)
	adminGroup.POST("/moderation/delegation-switch", admin_handlers.SetDelegationSwitchHandler)

	// Recherche de filiation visuelle & modération groupée (SHA-256 + PDQ + ORB + RANSAC)
	adminGroup.POST("/media/visual-search", admin_handlers.StartVisualSearchHandler)
	adminGroup.POST("/media/visual-search/:search_id/expand", admin_handlers.ExpandVisualSearchHandler)
	adminGroup.POST("/media/visual-search/:search_id/moderate", admin_handlers.BulkModerateVisualMatchesHandler)
	adminGroup.POST("/media/visual-search/:search_id/preserve", admin_handlers.PreserveVisualMatchesHandler)

	// --- Admin RGPD / Legal Hold (Coffre-Fort Judiciaire & LCEN) ---
	adminGroup.POST("/gdpr/legal-hold", admin_handlers.CreateLegalHoldHandler)
	adminGroup.POST("/gdpr/legal-hold/release", admin_handlers.ReleaseLegalHoldHandler)
	adminGroup.POST("/gdpr/erasure", admin_gdpr_handlers.AdminForceErasureHandler)
	adminGroup.POST("/gdpr/requisition/export", admin_gdpr_handlers.AdminExportRequisitionHandler)
	adminGroup.POST("/gdpr/replay-erasures", admin_gdpr_handlers.AdminReplayErasuresHandler)
	adminGroup.POST("/gdpr/redact-message", admin_gdpr_handlers.AdminRedactMessageHandler)

	// --- Admin Discovery Map & Points d'Intérêt (POI) ---
	adminGroup.POST("/map/poi/import", admin_map_handlers.ImportPOIsHandler)
	adminGroup.POST("/map/poi/set", admin_map_handlers.SetPOIHandler)
	adminGroup.PUT("/map/poi/update", admin_map_handlers.UpdatePOIHandler)
	adminGroup.DELETE("/map/poi/delete", admin_map_handlers.DeletePOIHandler)

	// --- Admin Articles Markdown & Public Object Storage ---
	adminGroup.POST("/articles/media/upload", admin_article_handlers.UploadArticleAssetHandler)
	adminGroup.POST("/articles/upload", admin_article_handlers.UploadArticleAssetHandler)
	adminGroup.POST("/articles/create", admin_article_handlers.CreateArticleHandler)
	adminGroup.POST("/articles/set", admin_article_handlers.CreateArticleHandler)
	adminGroup.PUT("/articles/update", admin_article_handlers.UpdateArticleHandler)
	adminGroup.DELETE("/articles/delete", admin_article_handlers.DeleteArticleHandler)
	adminGroup.POST("/articles/list", article_handlers.ListArticlesHandler)
	adminGroup.POST("/articles/get", article_handlers.GetArticleHandler)

	// --- Admin Recommandations de Communautés Publiques ---
	adminGroup.POST("/communities/pin", community_recommendation_handlers.PinCommunityHandler)
	adminGroup.POST("/communities/unpin", community_recommendation_handlers.UnpinCommunityHandler)
	adminGroup.POST("/communities/partner", community_recommendation_handlers.SetPartnerHandler)

	// --- Admin Topologie Cluster & Auto-Discovery par Datacenter ---
	adminGroup.GET("/cluster/topology", admin_handlers.GetClusterTopologyHandler)

	// --- Admin Télémétrie DC & Scheduler Sensible à l'Activité (POST JSON strict, zéro paramètre d'URL) ---
	adminGroup.POST("/telemetry/overview", admin_handlers.GetTelemetryOverviewHandler)
	adminGroup.POST("/scheduler/jobs", admin_handlers.GetSchedulerJobsHandler)
	adminGroup.POST("/scheduler/jobs/trigger", admin_handlers.TriggerSchedulerJobHandler)
	adminGroup.POST("/scheduler/pause", admin_handlers.PauseSchedulerHandler)
	adminGroup.POST("/scheduler/resume", admin_handlers.ResumeSchedulerHandler)

	// --- Admin Billing, Fiscal OSS/E-Reporting Exports, Refunds & Multi-Currency Price Catalog ---
	adminGroup.POST("/billing/exports/oss", billing_handlers.AdminOSSExportHandler)
	adminGroup.POST("/billing/exports/ereporting", billing_handlers.AdminEReportingExportHandler)
	adminGroup.POST("/billing/refund", billing_handlers.AdminRefundHandler)
	adminGroup.POST("/billing/vat-rates/set", billing_handlers.AdminUpsertVATRateHandler)
	adminGroup.POST("/billing/prices/create", billing_handlers.AdminCreatePriceHandler)
	adminGroup.POST("/billing/prices/get", billing_handlers.AdminGetPriceHandler)
	adminGroup.PUT("/billing/prices/update", billing_handlers.AdminUpdatePriceHandler)
	adminGroup.POST("/billing/prices/deactivate", billing_handlers.AdminDeactivatePriceHandler)
	adminGroup.POST("/billing/prices/list", billing_handlers.AdminListPricesHandler)
	adminGroup.POST("/billing/products/set", billing_handlers.AdminUpsertProductHandler)
	adminGroup.POST("/billing/products/list", billing_handlers.AdminListProductsHandler)
	adminGroup.POST("/billing/orders/list", billing_handlers.AdminListOrdersHandler)

	// =========================================================================
	// 4. ROUTES MODÉRATION (JWT + HMAC + Rôle Modérateur Grade >= 3 ou Admin)
	// =========================================================================
	modGroup := r.Group("/moderation")
	modGroup.Use(middleware.JWTMiddleware())
	modGroup.Use(middleware.HMACMiddleware())
	modGroup.Use(middleware.ModeratorGuard())

	modGroup.POST("/queue", moderation_handlers.GetModerationQueueHandler)
	modGroup.POST("/quarantine/review", moderation_handlers.ReviewQuarantineHandler)
	modGroup.POST("/content/takedown", moderation_handlers.TakedownContentHandler)
	modGroup.POST("/tickets/claim", moderation_handlers.ClaimTicketHandler)
	modGroup.POST("/tickets/release", moderation_handlers.ReleaseTicketHandler)
	modGroup.POST("/tickets/close", moderation_handlers.CloseTicketHandler)
	modGroup.POST("/tickets/info/request", moderation_handlers.RequestTicketInfoHandler)
	modGroup.POST("/tickets/blame/propose", moderation_handlers.ProposeBlameHandler)
	modGroup.POST("/tickets/blame/review", moderation_handlers.ReviewBlameHandler)
	modGroup.POST("/tickets/blame/final-vote", moderation_handlers.FinalVoteBlameHandler)
	modGroup.POST("/tickets/escalate", moderation_handlers.EscalateTicketHandler)
	modGroup.POST("/batch-like", moderation_handlers.ModBatchLikeHandler)
}

// BanHandler godoc
// @Summary      Ban a User (Mock)
// @Description  **Ban a User (Mock)**
// @Description
// @Description  Mock endpoint to ban a user. Returns a hardcoded JSON response.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: user banned"
// @Router       /ban [post]
func BanHandler(c *gin.Context) {
	// TODO: gérer les bans
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "user banned"})
}

// RestrictionHandler godoc
// @Summary      Restrict a User (Mock)
// @Description  **Restrict a User (Mock)**
// @Description
// @Description  Mock endpoint to restrict a user. Returns a hardcoded JSON response.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: user restricted"
// @Router       /restriction [post]
func RestrictionHandler(c *gin.Context) {
	// TODO: gérer les restrictions
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "user restricted"})
}

// WarningHandler godoc
// @Summary      Warn a User (Mock)
// @Description  **Warn a User (Mock)**
// @Description
// @Description  Mock endpoint to warn a user. Returns a hardcoded JSON response.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: user warned"
// @Router       /warning [post]
func WarningHandler(c *gin.Context) {
	// TODO: gérer les avertissements
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "user warned"})
}

// LoadReportHandler godoc
// @Summary      Load Reports (Mock)
// @Description  **Load Reports (Mock)**
// @Description
// @Description  Mock endpoint to load reports. Returns a hardcoded JSON response.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string][]string "reports: list of reports"
// @Router       /reports [get]
func LoadReportHandler(c *gin.Context) {
	// TODO: charger les rapports depuis la base
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"reports": []string{"reports 1", "reports 2"}})
}

// CloseReportHandler godoc
// @Summary      Close Report (Mock)
// @Description  **Close Report (Mock)**
// @Description
// @Description  Mock endpoint to close a report. Returns a hardcoded JSON response.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: report closed"
// @Router       /report [delete]
func CloseReportHandler(c *gin.Context) {
	// TODO: fermer un rapport
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "report closed"})
}

// UpdateManagerReportHandler godoc
// @Summary      Update Manager Report (Mock)
// @Description  **Update Manager Report (Mock)**
// @Description
// @Description  Mock endpoint to update manager report. Returns a hardcoded JSON response.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: update manager report"
// @Router       /report [put]
func UpdateManagerReportHandler(c *gin.Context) {
	// TODO: gérer la mise à jour du manager d'un rapport
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "update manager report"})
}

// LoadAdminInformationUserHandler godoc
// @Summary      Load Admin Info for User (Mock)
// @Description  **Load Admin Info for User (Mock)**
// @Description
// @Description  Mock endpoint.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: information user"
// @Router       /information-user [get]
func LoadAdminInformationUserHandler(c *gin.Context) {
	// TODO: charger les informations d'un utilisateur
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "information user"})
}

// LoadAdminInformationGroupHandler godoc
// @Summary      Load Admin Info for Group (Mock)
// @Description  **Load Admin Info for Group (Mock)**
// @Description
// @Description  Mock endpoint.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: information group"
// @Router       /information-group [get]
func LoadAdminInformationGroupHandler(c *gin.Context) {
	// TODO: charger les informations d'un groupe
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "information group"})
}

// LoadAdminInformationCommunityHandler godoc
// @Summary      Load Admin Info for Community (Mock)
// @Description  **Load Admin Info for Community (Mock)**
// @Description
// @Description  Mock endpoint.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: information community"
// @Router       /information-community [get]
func LoadAdminInformationCommunityHandler(c *gin.Context) {
	// TODO: charger les informations d'une communauté
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "information community"})
}

// LoadAdminInformationPostHandler godoc
// @Summary      Load Admin Info for Post (Mock)
// @Description  **Load Admin Info for Post (Mock)**
// @Description
// @Description  Mock endpoint.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: information post_service"
// @Router       /information-post [get]
func LoadAdminInformationPostHandler(c *gin.Context) {
	// TODO: charger les informations d'un post_service
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "information post_service"})
}

// LoadAdminInformationCommentHandler godoc
// @Summary      Load Admin Info for Comment (Mock)
// @Description  **Load Admin Info for Comment (Mock)**
// @Description
// @Description  Mock endpoint.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: information comment"
// @Router       /information-comment [get]
func LoadAdminInformationCommentHandler(c *gin.Context) {
	// TODO: charger les informations d'un commentaire
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "information comment"})
}

// LoadAdminInformationMessageHandler godoc
// @Summary      Load Admin Info for Message (Mock)
// @Description  **Load Admin Info for Message (Mock)**
// @Description
// @Description  Mock endpoint.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Success      200 {object} map[string]string "message: information message"
// @Router       /information-message [get]
func LoadAdminInformationMessageHandler(c *gin.Context) {
	// TODO: charger les informations d'un message
	jsoncodec.WriteJSON(c, http.StatusOK, gin.H{"message": "information message"})
}
