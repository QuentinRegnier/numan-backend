package variables

import (
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

func init() {
	positiveInt := func(v int) error {
		if v <= 0 {
			return numan_error.New("la valeur doit être strictement positive (> 0)")
		}
		return nil
	}
	nonNegativeInt := func(v int) error {
		if v < 0 {
			return numan_error.New("la valeur doit être positive ou nulle (>= 0)")
		}
		return nil
	}
	negativeInt := func(v int) error {
		if v >= 0 {
			return numan_error.New("la valeur de rétention de rang ZSET doit être strictement négative (< 0)")
		}
		return nil
	}
	positiveInt64 := func(v int64) error {
		if v <= 0 {
			return numan_error.New("la valeur doit être strictement positive (> 0)")
		}
		return nil
	}
	positiveFloat := func(v float64) error {
		if v <= 0 {
			return numan_error.New("la valeur doit être strictement positive (> 0)")
		}
		return nil
	}
	nonNegativeFloat := func(v float64) error {
		if v < 0 {
			return numan_error.New("la valeur doit être positive ou nulle (>= 0)")
		}
		return nil
	}
	unitRatioFloat := func(v float64) error {
		if v < 0 || v > 1 {
			return numan_error.New("la valeur doit être comprise dans l'intervalle [0.0, 1.0]")
		}
		return nil
	}
	positiveDuration := func(d time.Duration) error {
		if d <= 0 {
			return numan_error.New("la durée doit être strictement positive (> 0)")
		}
		return nil
	}
	nonNegativeDuration := func(d time.Duration) error {
		if d < 0 {
			return numan_error.New("la durée doit être positive ou nulle (>= 0)")
		}
		return nil
	}
	nonEmptyString := func(s string) error {
		if strings.TrimSpace(s) == "" {
			return numan_error.New("la chaîne ne peut pas être vide")
		}
		return nil
	}

	// 1. batch_constants.go
	registerBool("MongoBulkWriteOrdered", "batch", &MongoBulkWriteOrdered)

	// 2. cleaner_constants.go
	registerBool("RedisOrphanCleanerDryRun", "cleaner", &RedisOrphanCleanerDryRun)
	registerDuration("RedisOrphanGraceWindow", "cleaner", &RedisOrphanGraceWindow, positiveDuration, nil)
	registerInt("RedisOrphanScanCount", "cleaner", &RedisOrphanScanCount, positiveInt)
	registerInt("RedisOrphanPostgresBatchSize", "cleaner", &RedisOrphanPostgresBatchSize, positiveInt)
	registerInt("RedisOrphanUnlinkBatchSize", "cleaner", &RedisOrphanUnlinkBatchSize, positiveInt)
	registerInt("RedisOrphanMaxKeysPerCycle", "cleaner", &RedisOrphanMaxKeysPerCycle, positiveInt)

	// 3. comment_constants.go
	registerInt("CommentPriorityMultiplier", "comment", &CommentPriorityMultiplier, nonNegativeInt)

	// 4. conversation_constants.go
	registerInt("MaxPinConversation", "conversation", &MaxPinConversation, positiveInt)
	registerInt("MaxActiveParticipantsForBroadcast", "conversation", &MaxActiveParticipantsForBroadcast, positiveInt)
	registerInt("MaxZsetInbox", "conversation", &MaxZsetInbox, positiveInt)
	registerInt("CommunityMinCreationGrade", "conversation", &CommunityMinCreationGrade, nonNegativeInt)
	registerInt("MaxPublicCommunitiesColl", "conversation", &MaxPublicCommunitiesColl, positiveInt)

	// 5. feed_constants.go
	registerFloat64("SocialRatio", "feed", &SocialRatio, unitRatioFloat)
	registerFloat64("TagRatio", "feed", &TagRatio, unitRatioFloat)
	registerFloat64("GlobalRatio", "feed", &GlobalRatio, unitRatioFloat)
	registerDuration("FeedReloadDelay", "feed", &FeedReloadDelay, positiveDuration, nil)
	registerInt("FeedPageSize", "feed", &FeedPageSize, positiveInt)
	registerDuration("FeedWarmupCronInterval", "feed", &FeedWarmupCronInterval, positiveDuration, nil)
	registerInt64("FeedWarmupBatchSize", "feed", &FeedWarmupBatchSize, positiveInt64)
	registerInt64("FanOutVIPThreshold", "feed", &FanOutVIPThreshold, positiveInt64)
	registerInt("FanOutRetentionLimit", "feed", &FanOutRetentionLimit, negativeInt)
	registerInt("FanOutMaxPostsPerAuthorPerDay", "feed", &FanOutMaxPostsPerAuthorPerDay, positiveInt)
	registerInt("MailboxMaxPostsPerAuthor", "feed", &MailboxMaxPostsPerAuthor, positiveInt)
	registerInt("FeedMaxPostsPerAuthor", "feed", &FeedMaxPostsPerAuthor, positiveInt)

	// 6. graph_constants.go
	registerFloat64("GraphDecayLambda", "graph", &GraphDecayLambda, positiveFloat)
	registerFloat64("GraphLearningAlpha", "graph", &GraphLearningAlpha, unitRatioFloat)
	registerFloat64("GraphSurvivalEps", "graph", &GraphSurvivalEps, positiveFloat)
	registerInt("GraphTagMinLength", "graph", &GraphTagMinLength, positiveInt)

	// 7. interaction_constants.go
	registerInt("InteractionBatchThreshold", "interaction", &InteractionBatchThreshold, positiveInt)
	registerDuration("InteractionFlushInterval", "interaction", &InteractionFlushInterval, positiveDuration, nil)

	// 8. media_constants.go
	registerInt("MediaMaxPixels", "media", &MediaMaxPixels, positiveInt)
	registerInt("MediaMaxWidth", "media", &MediaMaxWidth, positiveInt)
	registerInt("MediaAvifQuality", "media", &MediaAvifQuality, func(v int) error {
		if v < 1 || v > 100 {
			return numan_error.New("la qualité AVIF doit être comprise entre 1 et 100")
		}
		return nil
	})
	registerInt("MediaAvifSpeed", "media", &MediaAvifSpeed, func(v int) error {
		if v < 0 || v > 10 {
			return numan_error.New("la vitesse AVIF doit être comprise entre 0 et 10")
		}
		return nil
	})

	// 9. member_constants.go
	registerInt("MaxAddMemberCount", "member", &MaxAddMemberCount, positiveInt)

	// 10. message_constants.go
	registerStringSlice("AllowedWidgetTypes", "message", &AllowedWidgetTypes, func(s []string) error {
		if len(s) == 0 {
			return numan_error.New("la liste des types de widgets autorisés ne peut pas être vide")
		}
		for _, item := range s {
			if strings.TrimSpace(item) == "" {
				return numan_error.New("un type de widget ne peut pas être vide")
			}
		}
		return nil
	})

	// 11. most_cache_constants.go
	registerInt("MaxStrictElements", "most_cache", &MaxStrictElements, positiveInt)
	registerInt("MaxTagElements", "most_cache", &MaxTagElements, positiveInt)
	registerInt("MaxPostsPerTagInRAM", "most_cache", &MaxPostsPerTagInRAM, positiveInt)
	registerInt("TDDMaxZSET", "most_cache", &TDDMaxZSET, positiveInt)
	registerInt("TDDCandidates", "most_cache", &TDDCandidates, positiveInt)
	registerInt("TDDFeedSize", "most_cache", &TDDFeedSize, positiveInt)
	registerFloat64("TDDSigmaHours", "most_cache", &TDDSigmaHours, positiveFloat)
	registerFloat64("TDDWeightView", "most_cache", &TDDWeightView, nonNegativeFloat)
	registerFloat64("TDDPhiReported", "most_cache", &TDDPhiReported, unitRatioFloat)
	registerFloat64("TDDHashtagWindowHours", "most_cache", &TDDHashtagWindowHours, positiveFloat)

	// 12. notification_constants.go
	registerInt("MaxZsetNotification", "notification", &MaxZsetNotification, positiveInt)
	registerDuration("PushWorkerBLPopTimeout", "notification", &PushWorkerBLPopTimeout, positiveDuration, nil)
	registerString("PushWorkerDefaultTitle", "notification", &PushWorkerDefaultTitle, nonEmptyString)
	registerString("PushWorkerDefaultBody", "notification", &PushWorkerDefaultBody, nonEmptyString)
	registerString("PushWorkerDefaultSound", "notification", &PushWorkerDefaultSound, nonEmptyString)
	registerString("PushWorkerDefaultChannel", "notification", &PushWorkerDefaultChannel, nonEmptyString)

	// 13. object_cache_constant.go
	registerDuration("StandardTTL", "object_cache", &StandardTTL, positiveDuration, func(d time.Duration) {
		if standardTTLHook != nil {
			standardTTLHook(d)
		}
	})
	registerInt("MaxZsetPostComment", "object_cache", &MaxZsetPostComment, positiveInt)
	registerInt("MaxPreviewPostComments", "object_cache", &MaxPreviewPostComments, func(v int) error {
		if v < 0 || v > MaxZsetPostComment {
			return numan_error.NewBadRequest(
				numan_error.CodeInvalidPayload,
				"MaxPreviewPostComments doit être compris entre 0 et MaxZsetPostComment.",
				nil,
			)
		}
		return nil
	})

	// 14. post_constants.go
	registerInt("MaxHashtagsPerPost", "post", &MaxHashtagsPerPost, positiveInt)
	registerInt("MaxIdentifiersPerPost", "post", &MaxIdentifiersPerPost, positiveInt)
	registerInt("MaxMediaPerPost", "post", &MaxMediaPerPost, positiveInt)

	// 15. recommendation_constants.go
	registerFloat64("TDDWeightLike", "recommendation", &TDDWeightLike, nonNegativeFloat)
	registerFloat64("TDDWeightComment", "recommendation", &TDDWeightComment, nonNegativeFloat)
	registerFloat64("TDDWeightMedia", "recommendation", &TDDWeightMedia, nonNegativeFloat)
	registerFloat64("TDDAlpha", "recommendation", &TDDAlpha, positiveFloat)
	registerFloat64("TDDBeta", "recommendation", &TDDBeta, positiveFloat)
	registerFloat64("TDDTheta", "recommendation", &TDDTheta, positiveFloat)
	registerFloat64("TDDLambdaDecay", "recommendation", &TDDLambdaDecay, positiveFloat)
	registerFloat64("TDDTGrace", "recommendation", &TDDTGrace, nonNegativeFloat)
	registerFloat64("TDDPhiMedia", "recommendation", &TDDPhiMedia, nonNegativeFloat)
	registerFloat64("TDDPhiGrade", "recommendation", &TDDPhiGrade, nonNegativeFloat)
	registerFloat64("TDDGradeMax", "recommendation", &TDDGradeMax, positiveFloat)
	registerFloat64("TDDGammaAuth", "recommendation", &TDDGammaAuth, nonNegativeFloat)
	registerFloat64("TDDRho", "recommendation", &TDDRho, unitRatioFloat)
	registerFloat64("TDDEta", "recommendation", &TDDEta, nonNegativeFloat)
	registerFloat64("TDDEtaP", "recommendation", &TDDEtaP, nonNegativeFloat)
	registerFloat64("TDDLambdaMMR", "recommendation", &TDDLambdaMMR, unitRatioFloat)
	registerFloat64("TDDDeltaInvalid", "recommendation", &TDDDeltaInvalid, unitRatioFloat)
	registerFloat64("TDDLSHConfidenceThreshold", "recommendation", &TDDLSHConfidenceThreshold, unitRatioFloat)
	registerDuration("TrendCronInterval", "recommendation", &TrendCronInterval, positiveDuration, nil)
	registerInt64("TrendTopPostsLimit", "recommendation", &TrendTopPostsLimit, positiveInt64)
	registerInt("HashtagCanonMinLength", "recommendation", &HashtagCanonMinLength, positiveInt)
	registerFloat64("HashtagCanonMaxDistance", "recommendation", &HashtagCanonMaxDistance, unitRatioFloat)

	// 16. reports_constants.go
	registerFloat64("ReportScoreFollowerMultiplier", "reports", &ReportScoreFollowerMultiplier, nonNegativeFloat)
	registerFloat64("ReportScoreCertifiedBonus", "reports", &ReportScoreCertifiedBonus, nonNegativeFloat)
	registerFloat64("ReportScorePartnerBonus", "reports", &ReportScorePartnerBonus, nonNegativeFloat)
	registerFloat64("ReportScoreStaffBonus", "reports", &ReportScoreStaffBonus, nonNegativeFloat)
	registerFloat64("ReportScoreViewMultiplier", "reports", &ReportScoreViewMultiplier, nonNegativeFloat)
	registerFloat64("ReportScoreLikeMultiplier", "reports", &ReportScoreLikeMultiplier, nonNegativeFloat)
	registerFloat64("ReportScoreCommentMultiplier", "reports", &ReportScoreCommentMultiplier, nonNegativeFloat)
	registerFloat64("ReportScoreDwellMultiplier", "reports", &ReportScoreDwellMultiplier, nonNegativeFloat)
	registerFloat64("ReportScoreCommentLikeMultiplier", "reports", &ReportScoreCommentLikeMultiplier, nonNegativeFloat)
	registerInt("MaxReportTargets", "reports", &MaxReportTargets, positiveInt)

	// 17. search_constants.go
	registerInt64("DefaultAutocompleteLimit", "search", &DefaultAutocompleteLimit, positiveInt64)
	registerInt64("DefaultGlobalSearchLimit", "search", &DefaultGlobalSearchLimit, positiveInt64)

	// 18. standart_constants.go
	registerInt("FetchBatchLimit", "standard", &FetchBatchLimit, positiveInt)
	registerInt("ToleranceTimeSeconds", "standard", &ToleranceTimeSeconds, positiveInt)
	registerInt("JWTExpirationSeconds", "standard", &JWTExpirationSeconds, positiveInt)
	registerInt("MasterTokenExpirationSeconds", "standard", &MasterTokenExpirationSeconds, positiveInt)

	// 19. telemetry_constants.go
	registerInt("MaxGhostScrollTime", "telemetry", &MaxGhostScrollTime, positiveInt)
	registerInt("MinCognitiveReadTime", "telemetry", &MinCognitiveReadTime, positiveInt)

	// 20. two_factor_constants.go
	registerDuration("TwoFactorPreAuthTTL", "security", &TwoFactorPreAuthTTL, positiveDuration, nil)
	registerInt("TwoFactorMaxAttempts", "security", &TwoFactorMaxAttempts, positiveInt)
	registerDuration("WebAuthnTimeoutMs", "security", &WebAuthnTimeoutMs, positiveDuration, nil)

	// 21. trust_score_constants.go
	registerFloat64("TrustScoreInitial", "trust_score", &TrustScoreInitial, unitRatioFloat)
	registerFloat64("TrustScoreInitialVIP", "trust_score", &TrustScoreInitialVIP, unitRatioFloat)
	registerFloat64("TrustThresholdStandard", "trust_score", &TrustThresholdStandard, unitRatioFloat)
	registerFloat64("TrustThresholdVIP", "trust_score", &TrustThresholdVIP, unitRatioFloat)
	registerInt("TrustOnboardingPostsRequired", "trust_score", &TrustOnboardingPostsRequired, positiveInt)
	registerFloat64("TrustOnboardingStepBonus", "trust_score", &TrustOnboardingStepBonus, unitRatioFloat)
	registerFloat64("TrustELOMinKBonus", "trust_score", &TrustELOMinKBonus, unitRatioFloat)
	registerFloat64("TrustELOMinKMalus", "trust_score", &TrustELOMinKMalus, positiveFloat)
	registerFloat64("TrustELOMalusBase", "trust_score", &TrustELOMalusBase, positiveFloat)
	registerFloat64("TrustBonusQuarantineApproved", "trust_score", &TrustBonusQuarantineApproved, unitRatioFloat)
	registerFloat64("TrustBonusVerifiedIdentity", "trust_score", &TrustBonusVerifiedIdentity, unitRatioFloat)
	registerFloat64("TrustBonusSuccessfulAppeal", "trust_score", &TrustBonusSuccessfulAppeal, unitRatioFloat)
	registerFloat64("TrustBonusMonthlyClean", "trust_score", &TrustBonusMonthlyClean, unitRatioFloat)
	registerFloat64("TrustBonusLikedByAdmin", "trust_score", &TrustBonusLikedByAdmin, unitRatioFloat)
	registerFloat64("TrustBonusJustifiedReport", "trust_score", &TrustBonusJustifiedReport, unitRatioFloat)
	registerFloat64("TrustBonusModBatchLike", "trust_score", &TrustBonusModBatchLike, unitRatioFloat)
	registerFloat64("TrustMalusSpamDetectedAuto", "trust_score", &TrustMalusSpamDetectedAuto, unitRatioFloat)
	registerFloat64("TrustMalusMutedInPublicComm", "trust_score", &TrustMalusMutedInPublicComm, unitRatioFloat)
	registerFloat64("TrustMalusAbusiveReport", "trust_score", &TrustMalusAbusiveReport, unitRatioFloat)
	registerFloat64("TrustMalusMinorInfraction", "trust_score", &TrustMalusMinorInfraction, unitRatioFloat)
	registerFloat64("TrustMalusMajorInfraction", "trust_score", &TrustMalusMajorInfraction, unitRatioFloat)
	registerDuration("TrustScoreFlushInterval", "trust_score", &TrustScoreFlushInterval, positiveDuration, nil)
	registerDuration("TrustScoreMonthlyCronTick", "trust_score", &TrustScoreMonthlyCronTick, positiveDuration, nil)
	registerDuration("ModerationExpirationCronTick", "trust_score", &ModerationExpirationCronTick, positiveDuration, nil)
	registerFloat64("ModerationWeightIA", "trust_score", &ModerationWeightIA, positiveFloat)
	registerFloat64("ModerationWeightSignalPost", "trust_score", &ModerationWeightSignalPost, positiveFloat)
	registerFloat64("ModerationWeightSignalMsg", "trust_score", &ModerationWeightSignalMsg, positiveFloat)
	registerFloat64("ReportExpSteepness", "trust_score", &ReportExpSteepness, positiveFloat)
	registerFloat64("ReportLogDampingFactor", "trust_score", &ReportLogDampingFactor, nonNegativeFloat)
	registerFloat64("AIRiskDeficitFactor", "trust_score", &AIRiskDeficitFactor, nonNegativeFloat)
	registerFloat64("AuthorTrustShieldFactor", "trust_score", &AuthorTrustShieldFactor, nonNegativeFloat)
	registerFloat64("ModerationEcoLogFactor", "trust_score", &ModerationEcoLogFactor, nonNegativeFloat)
	registerFloat64("ModerationYouthBonusMax", "trust_score", &ModerationYouthBonusMax, nonNegativeFloat)
	registerFloat64("ModerationYouthDecayLambda", "trust_score", &ModerationYouthDecayLambda, positiveFloat)
	registerFloat64("ModerationAgingHalfLifeHours", "trust_score", &ModerationAgingHalfLifeHours, positiveFloat)
	registerFloat64("ModerationWeightTargetPost", "trust_score", &ModerationWeightTargetPost, positiveFloat)
	registerFloat64("ModerationWeightTargetComment", "trust_score", &ModerationWeightTargetComment, positiveFloat)
	registerFloat64("ModerationWeightTargetProfile", "trust_score", &ModerationWeightTargetProfile, positiveFloat)
	registerFloat64("ModerationWeightTargetMessage", "trust_score", &ModerationWeightTargetMessage, positiveFloat)
	registerFloat64("ModerationWeightTargetConv", "trust_score", &ModerationWeightTargetConv, positiveFloat)
	registerFloat64("ModerationWeightOriginUser", "trust_score", &ModerationWeightOriginUser, positiveFloat)
	registerFloat64("ModerationWeightOriginAutoAI", "trust_score", &ModerationWeightOriginAutoAI, positiveFloat)
	registerFloat64("ModerationWeightOriginHybrid", "trust_score", &ModerationWeightOriginHybrid, positiveFloat)
	registerFloat64("ModerationWeightOriginSystem", "trust_score", &ModerationWeightOriginSystem, positiveFloat)
	registerFloat64("ReportGravitySpam", "trust_score", &ReportGravitySpam, positiveFloat)
	registerFloat64("ReportGravityHarassmentMoral", "trust_score", &ReportGravityHarassmentMoral, positiveFloat)
	registerFloat64("ReportGravityHarassmentSexual", "trust_score", &ReportGravityHarassmentSexual, positiveFloat)
	registerFloat64("ReportGravityHateSpeech", "trust_score", &ReportGravityHateSpeech, positiveFloat)
	registerFloat64("ReportGravityIdentityTheft", "trust_score", &ReportGravityIdentityTheft, positiveFloat)
	registerFloat64("ReportGravityNonConsensual", "trust_score", &ReportGravityNonConsensual, positiveFloat)
	registerFloat64("ReportGravityIllegalContent", "trust_score", &ReportGravityIllegalContent, positiveFloat)
	registerFloat64("ReportGravityAIPornography", "trust_score", &ReportGravityAIPornography, positiveFloat)
	registerFloat64("ReportGravityOther", "trust_score", &ReportGravityOther, positiveFloat)
	registerFloat64("AIAutoReportThreshold", "trust_score", &AIAutoReportThreshold, unitRatioFloat)
	registerFloat64("AIAutoReportMessageThreshold", "trust_score", &AIAutoReportMessageThreshold, unitRatioFloat)
	registerFloat64("AIAutoQuarantineThreshold", "trust_score", &AIAutoQuarantineThreshold, unitRatioFloat)
	registerBool("ModerationAdminDelegationEnabled", "trust_score", &ModerationAdminDelegationEnabled)
	registerFloat64("SuperModeratorTrustThreshold", "trust_score", &SuperModeratorTrustThreshold, unitRatioFloat)
	registerInt("BlameQuotaForAudit", "trust_score", &BlameQuotaForAudit, positiveInt)
	registerFloat64("ModTrustInitial", "trust_score", &ModTrustInitial, unitRatioFloat)
	registerFloat64("ModTrustValidationBonus", "trust_score", &ModTrustValidationBonus, unitRatioFloat)
	registerFloat64("ModTrustFalseBlamePenalty", "trust_score", &ModTrustFalseBlamePenalty, unitRatioFloat)
	registerFloat64("ModTrustRevocationThreshold", "trust_score", &ModTrustRevocationThreshold, unitRatioFloat)

	// 22. user_reco_constants.go
	registerFloat64("UserRecoMutualFriendWeight", "user_recommendation", &UserRecoMutualFriendWeight, nonNegativeFloat)
	registerFloat64("UserRecoGeoDecayScaleKm", "user_recommendation", &UserRecoGeoDecayScaleKm, positiveFloat)
	registerInt("UserRecoMaxCandidates", "user_recommendation", &UserRecoMaxCandidates, positiveInt)
	registerInt("UserRecoTopK", "user_recommendation", &UserRecoTopK, positiveInt)
	registerDuration("UserRecoComputeLockTTL", "user_recommendation", &UserRecoComputeLockTTL, positiveDuration, nil)
	registerDuration("UserRecoListTTL", "user_recommendation", &UserRecoListTTL, positiveDuration, nil)
	registerDuration("UserRecoSyncWaitTimeout", "user_recommendation", &UserRecoSyncWaitTimeout, positiveDuration, nil)
	registerInt("UserRecoActiveWindowDays", "user_recommendation", &UserRecoActiveWindowDays, positiveInt)
	registerInt("UserRecoCronBatchSize", "user_recommendation", &UserRecoCronBatchSize, positiveInt)

	// 23. community_reco_constants.go (17 variables hot-reloadables)
	boundedFloat := func(minVal, maxVal float64) func(float64) error {
		return func(v float64) error {
			if v < minVal || v > maxVal {
				return numan_error.Errorf("doit être compris entre %g et %g", minVal, maxVal)
			}
			return nil
		}
	}
	boundedPositiveFloat := func(maxVal float64) func(float64) error {
		return func(v float64) error {
			if v <= 0 || v > maxVal {
				return numan_error.Errorf("doit être strictement positif et <= %g", maxVal)
			}
			return nil
		}
	}
	boundedInt := func(minVal, maxVal int) func(int) error {
		return func(v int) error {
			if v < minVal || v > maxVal {
				return numan_error.Errorf("doit être compris entre %d et %d", minVal, maxVal)
			}
			return nil
		}
	}

	registerFloat64("CommunityRecoWeightMembers", "community_recommendation", &CommunityRecoWeightMembers, boundedFloat(0, CommunityRecoMaxMultiplier))
	registerFloat64("CommunityRecoWeightDynamism", "community_recommendation", &CommunityRecoWeightDynamism, boundedFloat(0, CommunityRecoMaxMultiplier))
	registerFloat64("CommunityRecoWeightGrowth", "community_recommendation", &CommunityRecoWeightGrowth, boundedFloat(0, CommunityRecoMaxMultiplier))
	registerFloat64("CommunityRecoTrustAlphaOwner", "community_recommendation", &CommunityRecoTrustAlphaOwner, unitRatioFloat)
	registerFloat64("CommunityRecoTrustAlphaAdmin", "community_recommendation", &CommunityRecoTrustAlphaAdmin, unitRatioFloat)
	registerFloat64("CommunityRecoTrustAlphaMember", "community_recommendation", &CommunityRecoTrustAlphaMember, unitRatioFloat)
	registerFloat64("CommunityRecoTrustPriorMean", "community_recommendation", &CommunityRecoTrustPriorMean, unitRatioFloat)
	registerFloat64("CommunityRecoTrustPriorStrength", "community_recommendation", &CommunityRecoTrustPriorStrength, boundedFloat(0, CommunityRecoMaxPriorStrength))
	registerInt("CommunityRecoTrustMemberSampleCap", "community_recommendation", &CommunityRecoTrustMemberSampleCap, boundedInt(1, CommunityRecoMaxMemberSampleCap))
	registerFloat64("CommunityRecoModeMultFreeChat", "community_recommendation", &CommunityRecoModeMultFreeChat, boundedPositiveFloat(CommunityRecoMaxMultiplier))
	registerFloat64("CommunityRecoModeMultSubreddit", "community_recommendation", &CommunityRecoModeMultSubreddit, boundedPositiveFloat(CommunityRecoMaxMultiplier))
	registerFloat64("CommunityRecoModeMultAnnouncement", "community_recommendation", &CommunityRecoModeMultAnnouncement, boundedPositiveFloat(CommunityRecoMaxMultiplier))
	registerFloat64("CommunityRecoPartnerMultiplier", "community_recommendation", &CommunityRecoPartnerMultiplier, boundedPositiveFloat(CommunityRecoMaxMultiplier))
	registerFloat64("CommunityRecoFreshnessBoost", "community_recommendation", &CommunityRecoFreshnessBoost, boundedFloat(0, CommunityRecoMaxMultiplier))
	registerInt("CommunityRecoFreshnessDays", "community_recommendation", &CommunityRecoFreshnessDays, boundedInt(1, CommunityRecoMaxFreshnessDays))
	registerFloat64("CommunityRecoFriendBoostGamma", "community_recommendation", &CommunityRecoFriendBoostGamma, boundedFloat(0, CommunityRecoMaxMultiplier))
	registerInt("CommunityRecoFriendEvalCap", "community_recommendation", &CommunityRecoFriendEvalCap, boundedInt(1, CommunityRecoMaxFriendEvalCap))

	// 24. retention_constants.go (28 variables hot-reloadables — 0s = suppression immédiate au prochain cron/worker)
	registerDuration("PostSoftDeleteRetention", "retention", &PostSoftDeleteRetention, nonNegativeDuration, nil)
	registerDuration("CommentSoftDeleteRetention", "retention", &CommentSoftDeleteRetention, nonNegativeDuration, nil)
	registerDuration("MessageSoftDeleteRetention", "retention", &MessageSoftDeleteRetention, nonNegativeDuration, nil)
	registerDuration("POISoftDeleteRetention", "retention", &POISoftDeleteRetention, nonNegativeDuration, nil)
	registerDuration("POIReviewSoftDeleteRetention", "retention", &POIReviewSoftDeleteRetention, nonNegativeDuration, nil)
	registerDuration("ArticleSoftDeleteRetention", "retention", &ArticleSoftDeleteRetention, nonNegativeDuration, nil)
	registerDuration("MediaSoftDeleteRetention", "retention", &MediaSoftDeleteRetention, nonNegativeDuration, nil)
	registerDuration("MediaRejectedRetention", "retention", &MediaRejectedRetention, nonNegativeDuration, nil)
	registerDuration("MediaPendingUploadRetention", "retention", &MediaPendingUploadRetention, nonNegativeDuration, nil)
	registerDuration("ArticlePendingMediaRetention", "retention", &ArticlePendingMediaRetention, nonNegativeDuration, nil)
	registerDuration("AbortedMultipartRetention", "retention", &AbortedMultipartRetention, nonNegativeDuration, nil)
	registerDuration("ExpiredSessionRetention", "retention", &ExpiredSessionRetention, nonNegativeDuration, nil)
	registerDuration("SyncLedgerRetention", "retention", &SyncLedgerRetention, nonNegativeDuration, nil)
	registerDuration("OrphanConversationRetention", "retention", &OrphanConversationRetention, nonNegativeDuration, nil)

	registerDuration("AccountDeletionGracePeriod", "retention", &AccountDeletionGracePeriod, nonNegativeDuration, nil)
	registerInt("AccountErasureBatchSize", "retention", &AccountErasureBatchSize, positiveInt)
	registerBool("DMPrivateMediaPurgeOnAccountDelete", "retention", &DMPrivateMediaPurgeOnAccountDelete)
	registerBool("S3EnablePrefixSweepOnAccountDelete", "retention", &S3EnablePrefixSweepOnAccountDelete)

	registerDuration("LCENActivityLogRetention", "retention", &LCENActivityLogRetention, nonNegativeDuration, nil)
	registerDuration("LCENAccountMetaRetention", "retention", &LCENAccountMetaRetention, nonNegativeDuration, nil)
	registerDuration("LCENCivilIdentityRetention", "retention", &LCENCivilIdentityRetention, nonNegativeDuration, nil)
	registerDuration("DSAModerationActiveRetention", "retention", &DSAModerationActiveRetention, nonNegativeDuration, nil)
	registerDuration("ModerationProbativeArchiveRetention", "retention", &ModerationProbativeArchiveRetention, nonNegativeDuration, nil)
	registerDuration("IllicitContentVaultRetention", "retention", &IllicitContentVaultRetention, nonNegativeDuration, nil)
	registerDuration("VaultAccessAuditRetention", "retention", &VaultAccessAuditRetention, nonNegativeDuration, nil)
	registerDuration("SteganoBanRetention", "retention", &SteganoBanRetention, nonNegativeDuration, nil)

	registerDuration("MediaHardDeleteLeaseDuration", "retention", &MediaHardDeleteLeaseDuration, positiveDuration, nil)
	registerInt("MediaHardDeleteBatchSize", "retention", &MediaHardDeleteBatchSize, positiveInt)
	registerDuration("MediaBlobGracePeriod", "retention", &MediaBlobGracePeriod, nonNegativeDuration, nil)
	registerDuration("MediaBlobHardDeleteLeaseDuration", "retention", &MediaBlobHardDeleteLeaseDuration, positiveDuration, nil)
	registerInt("MediaBlobHardDeleteBatchSize", "retention", &MediaBlobHardDeleteBatchSize, positiveInt)

	// 25. billing_constants.go (European Payment Platform, VAT/OSS, FX & Subscription dynamic policy)
	boundedGraceDuration := func(d time.Duration) error {
		if d < 0 {
			return numan_error.New("la durée de grâce d'abonnement doit être positive ou nulle (>= 0s)")
		}
		if d > MaxBillingSubscriptionGracePeriod {
			return numan_error.Errorf("la durée de grâce d'abonnement dépasse la borne maximale autorisée (%s)", MaxBillingSubscriptionGracePeriod.String())
		}
		return nil
	}
	boundedCommercialMarginBps := func(v int64) error {
		if v < 0 || v > MaxBillingFXCommercialMarginBps {
			return numan_error.Errorf("la marge commerciale FX doit être comprise entre 0 et %d bps", MaxBillingFXCommercialMarginBps)
		}
		return nil
	}
	registerDuration("BillingSubscriptionGracePeriod", "billing", &BillingSubscriptionGracePeriod, boundedGraceDuration, func(newGrace time.Duration) {
		if billingGracePeriodHook != nil {
			billingGracePeriodHook(newGrace)
		}
	})
	registerInt64("BillingFXCommercialMarginBps", "billing", &BillingFXCommercialMarginBps, boundedCommercialMarginBps)
	registerDuration("BillingFXCommercialMaxAge", "billing", &BillingFXCommercialMaxAge, positiveDuration, nil)
	registerDuration("BillingFXTaxMaxAge", "billing", &BillingFXTaxMaxAge, positiveDuration, nil)
	registerDuration("BillingFXSwissTurnoverMaxAge", "billing", &BillingFXSwissTurnoverMaxAge, positiveDuration, nil)
	registerBool("UKSalesEnabled", "billing", &UKSalesEnabled)
	registerBool("CHSalesEnabled", "billing", &CHSalesEnabled)
	registerBool("OSSModeEnabled", "billing", &OSSModeEnabled)
	registerInt("SEPAGracePeriodHours", "billing", &SEPAGracePeriodHours, positiveInt)
	registerInt64("EUOSSThresholdEURMinor", "billing", &EUOSSThresholdEURMinor, positiveInt64)
	registerInt64("EUOSSAlertEURMinor", "billing", &EUOSSAlertEURMinor, positiveInt64)
	registerInt64("CHVATThresholdCHFMinor", "billing", &CHVATThresholdCHFMinor, positiveInt64)
	registerBool("BillingFranchiseEnabled", "billing", &BillingFranchiseEnabled)
	registerStringSlice("BillingAllowedRedirectHosts", "billing", &BillingAllowedRedirectHosts, nil)
	registerInt("BillingMaxRetries", "billing", &BillingMaxRetries, positiveInt)
	registerInt("BillingRetryIntervalHours", "billing", &BillingRetryIntervalHours, positiveInt)
	registerBool("BillingAllowOneOffPasses", "billing", &BillingAllowOneOffPasses)
	registerBool("BillingAllowAutoRenewToggle", "billing", &BillingAllowAutoRenewToggle)
	registerBool("BillingEmailSubscriptionActivatedEnabled", "billing", &BillingEmailSubscriptionActivatedEnabled)
	registerBool("BillingEmailRenewalSucceededEnabled", "billing", &BillingEmailRenewalSucceededEnabled)
	registerBool("BillingEmailExpiryReminderEnabled", "billing", &BillingEmailExpiryReminderEnabled)
	registerInt("BillingExpiryReminderDays", "billing", &BillingExpiryReminderDays, func(v int) error {
		if v < 1 || v > 30 {
			return numan_error.New("le délai de rappel avant expiration doit être compris entre 1 et 30 jours")
		}
		return nil
	})
	registerBool("BillingEmailSubscriptionExpiredEnabled", "billing", &BillingEmailSubscriptionExpiredEnabled)
	registerBool("BillingChargebackAutoBanEnabled", "billing", &BillingChargebackAutoBanEnabled)
	registerBool("BillingChargebackBlockUserCheckout", "billing", &BillingChargebackBlockUserCheckout)
	registerString("BillingAppBaseURL", "billing", &BillingAppBaseURL, func(s string) error {
		trimmed := strings.TrimSpace(s)
		if !strings.HasPrefix(strings.ToLower(trimmed), "https://") {
			return numan_error.New("BILLING_APP_BASE_URL doit être une URL HTTPS valide")
		}
		return nil
	})

	// 26. vision_constants.go (Indexation visuelle PDQ/ORB/RANSAC & calibration empirique)
	registerString("VisionAlgoVersion", "vision", &VisionAlgoVersion, nonEmptyString)
	registerInt("VisionIndexMaxRetries", "vision", &VisionIndexMaxRetries, positiveInt)
	registerInt("VisionBackfillBatchSize", "vision", &VisionBackfillBatchSize, positiveInt)
	registerInt("VisionPDQBatchSize", "vision", &VisionPDQBatchSize, positiveInt)
	registerInt("VisionORBBatchSize", "vision", &VisionORBBatchSize, positiveInt)
	registerInt("VisionRebuildBatchSize", "vision", &VisionRebuildBatchSize, positiveInt)
	registerInt("VisionIntegrityBatchSize", "vision", &VisionIntegrityBatchSize, positiveInt)
	registerInt("VisionPDQStrongThreshold", "vision", &VisionPDQStrongThreshold, func(v int) error {
		if v < 0 || v > 256 {
			return numan_error.New("la distance de Hamming PDQ doit être comprise entre 0 et 256")
		}
		return nil
	})
	registerInt("VisionPDQProbableThreshold", "vision", &VisionPDQProbableThreshold, func(v int) error {
		if v < 0 || v > 256 {
			return numan_error.New("la distance de Hamming PDQ doit être comprise entre 0 et 256")
		}
		return nil
	})
	registerInt("VisionORBMaxKeypoints", "vision", &VisionORBMaxKeypoints, positiveInt)
	registerFloat64("VisionORBLoweRatio", "vision", &VisionORBLoweRatio, unitRatioFloat)
	registerInt("VisionRANSACMinInliersStrong", "vision", &VisionRANSACMinInliersStrong, positiveInt)
	registerInt("VisionRANSACMinInliersProbable", "vision", &VisionRANSACMinInliersProbable, positiveInt)
	registerInt("VisionORBMinMatchedPointsProbable", "vision", &VisionORBMinMatchedPointsProbable, positiveInt)
	registerInt("VisionORBMinMatchedPointsReview", "vision", &VisionORBMinMatchedPointsReview, positiveInt)
	registerFloat64("VisionRANSACReprojThreshold", "vision", &VisionRANSACReprojThreshold, positiveFloat)
	registerInt("VisionRANSACMaxCandidates", "vision", &VisionRANSACMaxCandidates, positiveInt)

	// 27. anti_ban_evasion_constants.go (Attestation matérielle mobile, scoring risque & quarantaine silencieuse)
	registerBool("AttestationEnforcementEnabled", "anti_ban_evasion", &AttestationEnforcementEnabled)
	registerBool("AttestationRequireIOSAppAttest", "anti_ban_evasion", &AttestationRequireIOSAppAttest)
	registerBool("AttestationRequireIOSDeviceCheck", "anti_ban_evasion", &AttestationRequireIOSDeviceCheck)
	registerBool("AttestationRequireAndroidPlayIntegrity", "anti_ban_evasion", &AttestationRequireAndroidPlayIntegrity)
	registerBool("AttestationAndroidRequireStrong", "anti_ban_evasion", &AttestationAndroidRequireStrong)
	registerBool("AttestationRequireWebTurnstile", "anti_ban_evasion", &AttestationRequireWebTurnstile)
	registerDuration("AttestationHTTPTimeout", "anti_ban_evasion", &AttestationHTTPTimeout, positiveDuration, nil)

	registerFloat64("TrustScoreSilentQuarantine", "anti_ban_evasion", &TrustScoreSilentQuarantine, func(v float64) error {
		if v <= TrustScoreHardBan || v >= TrustThresholdStandard {
			return numan_error.New("TrustScoreSilentQuarantine doit être strictement compris entre 0.00 et TrustThresholdStandard")
		}
		return nil
	})
	registerInt("SignupRiskQuarantineThreshold", "anti_ban_evasion", &SignupRiskQuarantineThreshold, positiveInt)
	registerDuration("SignupVelocityWindow", "anti_ban_evasion", &SignupVelocityWindow, positiveDuration, nil)
	registerInt("SignupVelocitySubnetThreshold", "anti_ban_evasion", &SignupVelocitySubnetThreshold, positiveInt)
	registerInt("SignupVelocityUAHashThreshold", "anti_ban_evasion", &SignupVelocityUAHashThreshold, positiveInt)
	registerDuration("RecentBanSubnetTTL", "anti_ban_evasion", &RecentBanSubnetTTL, positiveDuration, nil)
	registerInt("BannedMediaPDQHammingThreshold", "anti_ban_evasion", &BannedMediaPDQHammingThreshold, func(v int) error {
		if v < 0 || v > 256 {
			return numan_error.New("la distance de Hamming PDQ doit être comprise entre 0 et 256")
		}
		return nil
	})
	registerInt("BannedMediaPDQScanMaxPages", "anti_ban_evasion", &BannedMediaPDQScanMaxPages, positiveInt)
	registerInt("BannedMediaPDQScanPageSize", "anti_ban_evasion", &BannedMediaPDQScanPageSize, positiveInt)
	registerInt("SignupRiskScoreSubnetVelocity", "anti_ban_evasion", &SignupRiskScoreSubnetVelocity, nonNegativeInt)
	registerInt("SignupRiskScoreUAHashVelocity", "anti_ban_evasion", &SignupRiskScoreUAHashVelocity, nonNegativeInt)
	registerInt("SignupRiskScoreRecentBanSubnet", "anti_ban_evasion", &SignupRiskScoreRecentBanSubnet, nonNegativeInt)
	registerInt("SignupRiskScoreSuspiciousDevice", "anti_ban_evasion", &SignupRiskScoreSuspiciousDevice, nonNegativeInt)
	registerInt("SignupRiskScoreMissingAttestation", "anti_ban_evasion", &SignupRiskScoreMissingAttestation, nonNegativeInt)
	registerInt("SignupRiskScoreWebNoHardwareAttest", "anti_ban_evasion", &SignupRiskScoreWebNoHardwareAttest, nonNegativeInt)
}
