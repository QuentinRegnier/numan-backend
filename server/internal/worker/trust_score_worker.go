package worker

import (
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"math"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infraPostgres "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/anti_ban_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"go.mongodb.org/mongo-driver/bson"
	libMongo "go.mongodb.org/mongo-driver/mongo"
)

const (
	trustScoreBatchMax       = 200
	trustScoreFlushInterval  = 2 * time.Second
	trustScoreMonthlyCronInt = 24 * time.Hour // Vérifie quotidiennement les comptes éligibles aux 30 jours sans infraction
)

// EnqueueTrustScoreEvent publie de manière non-bloquante un événement de réputation dans Redis.
func EnqueueTrustScoreEvent(ctx context.Context, evt moderation_models.TrustScoreEventPayload) error {
	if evt.OccurredAtMs == 0 {
		evt.OccurredAtMs = domain.NowMillis()
	}
	rawBytes, err := json.Marshal(evt)
	if err != nil {
		return err
	}
	return redis.WorkerQueue.RPush(ctx, variables.WorkerQueueTrustScore, string(rawBytes))
}

// IsSteganoBanned vérifie en O(1) RAM (avec fallback L3) si l'identifiant stéganographique est banni.
func IsSteganoBanned(ctx context.Context, userID int64) bool {
	if userID <= 0 || redis.SteganoBanlist == nil {
		return false
	}
	member := fmt.Sprintf("%d", userID)
	isMember, err := redis.SteganoBanlist.SIsMember(ctx, "global", member)
	if err == nil && isMember {
		return true
	}
	if infraPostgres.WriteDB() != nil {
		var banned bool
		errPg := infraPostgres.WriteDB().QueryRowContext(ctx, "SELECT moderation.func_is_stegano_banned($1)", userID).Scan(&banned)
		if errPg == nil && banned {
			if errAdd := redis.SteganoBanlist.SAdd(ctx, "global", member); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Worker("trust_score").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("trust_score_stegano_banlist_cache_failed")
			}
			return true
		}
	}
	return false
}

// ComputeTrustScoreDelta retourne le modificateur mathématique associé à un type d'événement.
func ComputeTrustScoreDelta(eventType string) (delta float64, isInfraction bool, isMajorBan bool, known bool) {
	switch eventType {
	case variables.TrustEventQuarantineApproved:
		return variables.TrustBonusQuarantineApproved, false, false, true
	case variables.TrustEventMonthlyClean:
		return variables.TrustBonusMonthlyClean, false, false, true
	case variables.TrustEventJustifiedReport:
		return variables.TrustBonusJustifiedReport, false, false, true
	case variables.TrustEventAbusiveReport:
		return variables.TrustMalusAbusiveReport, true, false, true
	case variables.TrustEventMinorInfraction:
		return variables.TrustMalusMinorInfraction, true, false, true
	case variables.TrustEventMajorInfraction:
		return -1.00, true, true, true
	default:
		return 0.0, false, false, false
	}
}

// ClampTrustScore borne strictement un flottant entre 0.00 et 1.00 (arrondi à 4 décimales contre la dérive IEEE-754).
func ClampTrustScore(score float64) float64 {
	if score <= variables.TrustScoreMin {
		return variables.TrustScoreMin
	}
	if score >= variables.TrustScoreMax {
		return variables.TrustScoreMax
	}
	return math.Round(score*10000) / 10000
}

func startTrustScoreWorker(ctx context.Context) {
	numan_log.Info(ctx).Worker("trust_score").Msg("trust_score_worker_started")
	go func() {
		flushInt := trustScoreFlushInterval
		if variables.TrustScoreFlushInterval > 0 {
			flushInt = variables.TrustScoreFlushInterval
		}
		ticker := time.NewTicker(flushInt)
		defer ticker.Stop()

		cronInt := trustScoreMonthlyCronInt
		if variables.TrustScoreMonthlyCronTick > 0 {
			cronInt = variables.TrustScoreMonthlyCronTick
		}
		monthlyTicker := time.NewTicker(cronInt)
		defer monthlyTicker.Stop()

		for {
			select {
			case <-ctx.Done():
				numan_log.Info(ctx).Worker("trust_score").Msg("trust_score_worker_stopped")
				return
			case <-ticker.C:
				drainAndProcessTrustEvents(ctx)
			case <-monthlyTicker.C:
				processMonthlyCleanBonus(ctx)
			}
		}
	}()
}

// ProcessMonthlyCleanBonus attribue le bonus d'ancienneté mensuelle (+0.05) aux comptes sans infraction depuis 30 jours (§C.13).
func ProcessMonthlyCleanBonus(ctx context.Context) {
	processMonthlyCleanBonus(ctx)
}

func processMonthlyCleanBonus(ctx context.Context) {
	if infraPostgres.ReadDB() == nil || !redis.IsReady() {
		return
	}
	thirtyDaysAgoMs := domain.NowMillis() - int64(30*24*time.Hour/time.Millisecond)

	rows, err := infraPostgres.ReadDB().QueryContext(
		ctx,
		`SELECT id FROM auth.users 
		 WHERE (last_infraction_at IS NULL OR last_infraction_at < $1)
		   AND created_at < $1
		   AND banned = false
		   AND trust_score < 1.00
		 LIMIT 100`,
		thirtyDaysAgoMs,
	)
	if err != nil {
		numan_log.Error(ctx).Err(err).Worker("trust_score").Dep(numan_log.DepPostgres).Msg("trust_score_monthly_bonus_query_failed")
		return
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Err(errClose).Worker("trust_score").Dep(numan_log.DepPostgres).Msg("trust_score_monthly_bonus_rows_close_failed")
		}
	}()

	for rows.Next() {
		var uID int64
		if errScan := rows.Scan(&uID); errScan != nil {
			numan_log.Warn(ctx).Err(errScan).Worker("trust_score").Dep(numan_log.DepPostgres).Msg("trust_score_monthly_bonus_row_scan_failed")
			continue
		}
		if uID > 0 {
			rateKey := fmt.Sprintf("monthly_clean:%d", uID)
			acquired, errLock := redis.WorkerQueue.SetNX(ctx, rateKey, "1", 30*24*time.Hour)
			if errLock != nil {
				numan_log.Warn(ctx).Err(errLock).Worker("trust_score").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, uID).Msg("trust_score_monthly_bonus_lock_failed")
				continue
			}
			if acquired {
				if errEnq := EnqueueTrustScoreEvent(ctx, moderation_models.TrustScoreEventPayload{
					EventID:      domain.NowMillis() + uID,
					UserID:       uID,
					EventType:    variables.TrustTriggerMonthlyClean,
					TargetID:     uID,
					Reason:       "Mois calendaire sans aucune infraction (+0.05)",
					OccurredAtMs: domain.NowMillis(),
				}); errEnq != nil {
					numan_log.Warn(ctx).Err(errEnq).Worker("trust_score").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, uID).Msg("trust_score_monthly_bonus_enqueue_failed")
				}
			}
		}
	}
	if errRows := rows.Err(); errRows != nil {
		numan_log.Warn(ctx).Err(errRows).Worker("trust_score").Dep(numan_log.DepPostgres).Msg("trust_score_monthly_bonus_rows_iter_failed")
	}
}

// DrainAndProcessTrustEvents dépile et traite immédiatement un lot d'événements de réputation (synchrone / testable).
func DrainAndProcessTrustEvents(ctx context.Context) {
	drainAndProcessTrustEvents(ctx)
}

func drainAndProcessTrustEvents(ctx context.Context) {
	if redis.WorkerQueue == nil {
		return
	}
	var batch []moderation_models.TrustScoreEventPayload

	for i := 0; i < trustScoreBatchMax; i++ {
		raw, err := redis.WorkerQueue.LPop(ctx, variables.WorkerQueueTrustScore)
		if err != nil || raw == "" {
			break
		}
		var evt moderation_models.TrustScoreEventPayload
		if errUnmarshal := json.Unmarshal([]byte(raw), &evt); errUnmarshal == nil {
			if len(evt.UserIDs) > 0 {
				// Événement groupé (ex: mod_batch_like) -> expansion par utilisateur
				for _, uID := range evt.UserIDs {
					if uID > 0 {
						batch = append(batch, moderation_models.TrustScoreEventPayload{
							EventID:      evt.EventID,
							UserID:       uID,
							EventType:    evt.EventType,
							TargetID:     evt.TargetID,
							Reason:       evt.Reason,
							OccurredAtMs: evt.OccurredAtMs,
						})
					}
				}
			} else if evt.UserID > 0 {
				batch = append(batch, evt)
			}
		}
	}

	if len(batch) > 0 {
		processTrustScoreBatch(ctx, batch)
	}
}

type aggregatedTrustChange struct {
	UserID                  int64
	CurrentTrust            float64
	NewTrust                float64
	TotalDelta              float64
	QuarantinePostsApproved int
	IsInfraction            bool
	IsMinorInfraction       bool
	IsMajorBan              bool
	BanReason               string
	TargetID                int64
}

func processTrustScoreBatch(ctx context.Context, events []moderation_models.TrustScoreEventPayload) {
	aggregated := make(map[int64]*aggregatedTrustChange)

	for _, evt := range events {
		if evt.UserID <= 0 {
			continue
		}
		agg, exists := aggregated[evt.UserID]
		if !exists {
			currentScore := variables.TrustScoreInitial
			approvedCount := 0
			var liteUser lite_models.UserLiteRequest
			if redis.UsersLite != nil {
				if errL1 := redis.UsersLite.GetObject(ctx, evt.UserID, &liteUser); errL1 == nil && liteUser.ID != 0 {
					currentScore = liteUser.TrustScore
					approvedCount = liteUser.QuarantinePostsApproved
				}
			}
			agg = &aggregatedTrustChange{
				UserID:                  evt.UserID,
				CurrentTrust:            currentScore,
				NewTrust:                currentScore,
				QuarantinePostsApproved: approvedCount,
			}
			aggregated[evt.UserID] = agg
		}

		newTrust, delta, newApproved, spec, ok := moderation_service.ComputeAsymmetricELO(agg.NewTrust, evt.EventType, agg.QuarantinePostsApproved)
		if !ok {
			// Fallback compatibilité
			d, isInf, isMajor, known := ComputeTrustScoreDelta(evt.EventType)
			if !known {
				continue
			}
			newTrust = ClampTrustScore(agg.NewTrust + d)
			delta = newTrust - agg.NewTrust
			spec.IsMajorBan = isMajor
			spec.IsPositive = !isInf
			spec.IsMinorStrike = isInf && !isMajor
		}

		agg.NewTrust = newTrust
		agg.TotalDelta += delta
		agg.QuarantinePostsApproved = newApproved

		if !spec.IsPositive {
			agg.IsInfraction = true
		}
		if spec.IsMinorStrike {
			agg.IsMinorInfraction = true
			agg.TargetID = evt.TargetID
		}
		if spec.IsMajorBan {
			agg.IsMajorBan = true
			agg.BanReason = evt.Reason
			agg.TargetID = evt.TargetID
		} else if evt.Reason != "" && agg.BanReason == "" {
			agg.BanReason = evt.Reason
		}
	}

	if len(aggregated) == 0 {
		return
	}

	var mongoUpdates []mongo.UserTrustScoreUpdate
	var mongoModels []libMongo.WriteModel
	now := domain.NowTime()
	nowMs := domain.TimeToMillis(now)

	for userID, change := range aggregated {
		var newScore float64 = change.NewTrust
		var isBanned bool = change.IsMajorBan

		// 1. Mise à jour atomique dans PostgreSQL (L3 - Source de vérité)
		if infraPostgres.WriteDB() != nil {
			errPg := infraPostgres.WriteDB().QueryRowContext(
				ctx,
				"SELECT new_score, is_banned FROM auth.func_apply_trust_score_delta($1, $2, $3, $4, $5)",
				userID, change.TotalDelta, change.IsInfraction, change.IsMajorBan, change.BanReason,
			).Scan(&newScore, &isBanned)
			if errPg != nil {
				numan_log.Error(ctx).Err(errPg).Worker("trust_score").Dep(numan_log.DepPostgres).Int64(numan_log.LogKeyUserID, userID).Msg("trust_score_postgres_apply_failed")
				continue
			}
		} else {
			continue
		}

		newScore = ClampTrustScore(newScore)

		// 2. Mise à jour du Speed Cache Redis (L1 - UserLite)
		var liteUser lite_models.UserLiteRequest
		if redis.UsersLite != nil {
			if errL1 := redis.UsersLite.GetObject(ctx, userID, &liteUser); errL1 == nil && liteUser.ID != 0 {
				liteUser.TrustScore = newScore
				liteUser.QuarantinePostsApproved = change.QuarantinePostsApproved
				if errSet := redis.UsersLite.SetObject(ctx, userID, liteUser); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Worker("trust_score").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("trust_score_users_lite_update_failed")
				}
			}
		}

		// 3. Synchronisation avec le profil de Télémétrie L1 (ConfidenceScore)
		if redis.TelemetryProfiles != nil {
			var telLite lite_models.TelemetryProfileLite
			if errTel := redis.TelemetryProfiles.GetObject(ctx, userID, &telLite); errTel == nil {
				telLite.ConfidenceScore = newScore
				telLite.TimestampMs = nowMs
				if errSet := redis.TelemetryProfiles.SetObject(ctx, userID, telLite); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Worker("trust_score").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("trust_score_telemetry_sync_failed")
				}
			}
		}

		// 4. Si minor_infraction confirmée, masquer le contenu cible
		if change.IsMinorInfraction && change.TargetID > 0 {
			if post, errPost := object_cache_service.GetPostFromObjectCache(ctx, change.TargetID); errPost == nil {
				post.Visibility = variables.PostVisibilitySoftDeleted
				if errSet := object_cache_service.SetPostInObjectCache(ctx, post); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Worker("trust_score").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).PostID(change.TargetID).Msg("trust_score_sanctioned_post_hide_failed")
				}
			}
		}

		// 5. Préparation des mises à jour MongoDB (L2)
		lastInf := int64(0)
		if change.IsInfraction {
			lastInf = nowMs
		}
		mongoUpdates = append(mongoUpdates, mongo.UserTrustScoreUpdate{
			UserID:                  userID,
			TrustScore:              newScore,
			Banned:                  isBanned,
			BanReason:               change.BanReason,
			QuarantinePostsApproved: change.QuarantinePostsApproved,
			LastInfractionAt:        lastInf,
		})

		setFields := bson.M{
			"trust_score":               newScore,
			"banned":                    isBanned,
			"quarantine_posts_approved": change.QuarantinePostsApproved,
			"updated_at":                nowMs,
			"last_use":                  now,
		}
		if change.IsInfraction {
			setFields["last_infraction_at"] = nowMs
		}
		if isBanned && change.BanReason != "" {
			setFields["ban_reason"] = change.BanReason
		}
		mongoModels = append(mongoModels, libMongo.NewUpdateOneModel().
			SetFilter(bson.M{"id": userID}).
			SetUpdate(bson.M{"$set": setFields}))

		// 6. Actions critiques en cas de Hard Ban (Score == 0.00) ou d'Infraction Majeure
		if isBanned || change.IsMajorBan {
			enforceHardBanAndSteganoRevocation(ctx, userID, change)
		}
	}

	// 7. Exécution du BulkWrite MongoDB (L2)
	if len(mongoUpdates) > 0 {
		if errMongo := mongo.BulkUpdateUserTrustScores(ctx, mongoUpdates); errMongo != nil {
			numan_log.Error(ctx).Err(errMongo).Worker("trust_score").Dep(numan_log.DepMongo).Count(len(mongoUpdates)).Msg("trust_score_mongo_bulk_update_failed")
		}
	}
}

func enforceHardBanAndSteganoRevocation(ctx context.Context, userID int64, change *aggregatedTrustChange) {
	// NL-10 : Pose immédiate de l'état autoritaire de blocage + purge L2/L3 + kick WebSocket cross-instance.
	_ = cache_service.SetUserBlockState(ctx, userID, cache_service.UserBlockStatePending)
	_ = cache_service.InvalidateUserAuthCache(ctx, userID)
	_ = mongo.MongoDeleteAllUserSessions(ctx, userID)

	// A. Révocation immédiate de toutes les sessions de l'utilisateur (Tombstone L1 + Purge L2/L3)
	sessions, errSess := postgres.FuncLoadAllUserSessions(ctx, userID)
	if errSess != nil {
		numan_log.Error(ctx).Err(errSess).Worker("trust_score").Dep(numan_log.DepPostgres).Int64(numan_log.LogKeyUserID, userID).Msg("trust_score_user_sessions_load_failed")
	} else {
		for _, sess := range sessions {
			idxKey := fmt.Sprintf("%d:%s", userID, sess.FirebaseInstallationID)
			// Utilisation de la méthode DDD correcte (SetPrimitive) et d'un TTL pour ne pas fuir la RAM
			if errRevoke := redis.SessionBlacklist.SetPrimitive(ctx, idxKey, "revoked"); errRevoke != nil {
				numan_log.Error(ctx).Err(errRevoke).Worker("trust_score").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).SessionID(sess.ID).Msg("trust_score_session_blacklist_failed")
			}
			if redis.Sessions != nil && redis.Sessions.IsReady() && sess.ID > 0 {
				_ = redis.Sessions.DeleteObject(ctx, sess.ID)
			}
			if redis.SessionIndexes != nil && redis.SessionIndexes.IsReady() && sess.FirebaseInstallationID != "" {
				_ = redis.SessionIndexes.DeleteObject(ctx, idxKey)
			}
			if errEnq := redis.EnqueueDB(ctx, sess.ID, userID, redis.EntitySession, redis.ActionDelete, sess, redis.TargetAll); errEnq != nil {
				numan_log.Error(ctx).Err(errEnq).Worker("trust_score").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).SessionID(sess.ID).Msg("trust_score_session_delete_enqueue_failed")
			}
		}
	}
	if infraPostgres.WriteDB() != nil {
		_, _ = postgres.FuncDeleteAllUserSessionsPG(ctx, userID)
	}
	_ = cache_service.PublishForceKickUser(ctx, userID)

	// B. Bannissement stéganographique + persistance complète anti-réinscription (email_hash, phone_hash, appareils, certifications)
	reason := change.BanReason
	if reason == "" {
		reason = "Infraction majeure confirmée (bannissement stéganographique)"
	}
	steganoID := fmt.Sprintf("A:%d", userID)
	anti_ban_service.EnforceAntiEvasionOnHardBan(ctx, userID, steganoID, reason, change.TargetID, sessions)
	_ = cache_service.SetUserBlockState(ctx, userID, cache_service.UserBlockStateBlocked)

	numan_log.Info(ctx).
		Worker("trust_score").
		Int64(numan_log.LogKeyUserID, userID).
		Bool("major_infraction", change.IsMajorBan).
		Msg("trust_score_hard_ban_enforced")
}
