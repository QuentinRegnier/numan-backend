package worker

import (
	"context"
	json "github.com/goccy/go-json"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_recommendation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	pgRepo "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/user_recommendation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # WORKER & CRON : SYSTÈME DE RECOMMANDATION D'UTILISATEURS
// ############################################################################

// UserRecoCronStats regroupe les métriques d'exécution d'un cycle du Cron de rafraîchissement.
type UserRecoCronStats struct {
	UsersScanned    int
	JobsEnqueued    int
	SkippedLocked   int
	SkippedInactive int
	ErrorsCount     int
	DurationMs      int64
}

// handleUserRecommendationEvents traite les événements ActionGenerateUserRecommendations dépilés par les workers Redis.
func handleUserRecommendationEvents(ctx context.Context, events []redis.AsyncEvent) {
	if len(events) == 0 {
		return
	}

	processedUsers := make(map[int64]struct{})

	for _, evt := range events {
		if evt.Action != redis.ActionGenerateUserRecommendations && evt.Type != redis.EntityUserRecommendation {
			continue
		}
		if evt.Action != redis.ActionGenerateUserRecommendations {
			continue
		}

		select {
		case <-ctx.Done():
			return
		default:
		}

		targetUserID := evt.ID
		if evt.Payload != nil {
			if rawBytes, errMarshal := json.Marshal(evt.Payload); errMarshal == nil {
				var jobPayload user_recommendation_models.GenerateUserRecommendationsJobPayload
				if errUnmarshal := json.Unmarshal(rawBytes, &jobPayload); errUnmarshal == nil && jobPayload.UserID > 0 {
					targetUserID = jobPayload.UserID
				}
			}
		}

		if targetUserID <= 0 {
			continue
		}
		if _, alreadyDone := processedUsers[targetUserID]; alreadyDone {
			continue
		}
		processedUsers[targetUserID] = struct{}{}

		if err := user_recommendation_service.GenerateUserRecommendations(ctx, targetUserID); err != nil {
			numan_log.Error(ctx).
				Err(err).
				Worker("user_recommendation").
				TargetUserID(targetUserID).
				Msg("user_reco_generation_failed")
		}
	}
}

// RunUserRecommendationRefreshCronCycle exécute un cycle complet de rafraîchissement par lots (batch)
// pour les utilisateurs actifs et éligibles en respectant les verrous de calcul et l'arrêt gracieux.
func RunUserRecommendationRefreshCronCycle(ctx context.Context) UserRecoCronStats {
	startTime := time.Now()
	stats := UserRecoCronStats{}

	batchSize := variables.UserRecoCronBatchSize
	if batchSize <= 0 {
		batchSize = 200
	}

	activeWindowDays := variables.UserRecoActiveWindowDays
	if activeWindowDays <= 0 {
		activeWindowDays = 30
	}
	cutoffTimeMs := domain.TimeToMillis(domain.NowTime().Add(-time.Duration(activeWindowDays) * 24 * time.Hour))

	offset := 0
	for {
		select {
		case <-ctx.Done():
			stats.DurationMs = time.Since(startTime).Milliseconds()
			numan_log.Info(ctx).
				Worker("user_recommendation").
				Int("users_scanned", stats.UsersScanned).
				Int("jobs_enqueued", stats.JobsEnqueued).
				Int("skipped_locked", stats.SkippedLocked).
				Int("skipped_inactive", stats.SkippedInactive).
				Int("errors_count", stats.ErrorsCount).
				Latency(time.Duration(stats.DurationMs) * time.Millisecond).
				Msg("user_reco_cron_interrupted")
			return stats
		default:
		}

		batchUserIDs, errBatch := loadUserBatchForRecoCron(ctx, batchSize, offset)
		if errBatch != nil {
			stats.ErrorsCount++
			numan_log.Error(ctx).Err(errBatch).Worker("user_recommendation").Int("offset", offset).Msg("user_reco_batch_load_failed")
			break
		}
		if len(batchUserIDs) == 0 {
			break
		}

		for _, userID := range batchUserIDs {
			select {
			case <-ctx.Done():
				break
			default:
			}

			if userID <= 0 {
				continue
			}
			stats.UsersScanned++

			if !isUserActiveAndEligibleForRecoCron(ctx, userID, cutoffTimeMs) {
				stats.SkippedInactive++
				continue
			}

			// Respect du verrou de calcul (lock:user_reco:compute:{user_id})
			acquired, errLock := cache_service.AcquireUserRecoComputeLock(ctx, userID)
			if errLock != nil {
				stats.ErrorsCount++
				numan_log.Warn(ctx).Err(errLock).Worker("user_recommendation").Dep(numan_log.DepRedis).TargetUserID(userID).Msg("user_reco_compute_lock_failed")
				continue
			}
			if !acquired {
				stats.SkippedLocked++
				continue
			}

			if errEnq := user_recommendation_service.EnqueueGenerateUserRecommendations(ctx, userID, false, "cron_refresh"); errEnq != nil {
				stats.ErrorsCount++
				numan_log.Warn(ctx).Err(errEnq).Worker("user_recommendation").Dep(numan_log.DepRedis).TargetUserID(userID).Msg("user_reco_enqueue_failed")
				continue
			}
			stats.JobsEnqueued++
		}

		offset += len(batchUserIDs)
		if len(batchUserIDs) < batchSize {
			break
		}
	}

	stats.DurationMs = time.Since(startTime).Milliseconds()
	numan_log.Info(ctx).
		Worker("user_recommendation").
		Int("users_scanned", stats.UsersScanned).
		Int("jobs_enqueued", stats.JobsEnqueued).
		Int("skipped_locked", stats.SkippedLocked).
		Int("skipped_inactive", stats.SkippedInactive).
		Int("errors_count", stats.ErrorsCount).
		Latency(time.Duration(stats.DurationMs) * time.Millisecond).
		Msg("user_reco_cron_completed")

	return stats
}

// loadUserBatchForRecoCron récupère un lot paginé d'identifiants utilisateurs depuis PostgreSQL L3
// ou depuis l'index lexicographique Redis L1 si PostgreSQL n'est pas initialisé.
func loadUserBatchForRecoCron(ctx context.Context, limit int, offset int) ([]int64, error) {
	if postgres.PostgresDB != nil {
		usersBatch, errPg := pgRepo.FuncLoadUsersPaginated(ctx, limit, offset)
		if errPg != nil {
			// Error already wrapped by pgRepo.FuncLoadUsersPaginated; propagate it without wrapping again.
			return nil, errPg
		}
		ids := make([]int64, 0, len(usersBatch))
		for _, u := range usersBatch {
			if u.ID > 0 {
				ids = append(ids, u.ID)
			}
		}
		return ids, nil
	}

	if redis.UsersLex != nil {
		start := int64(offset)
		stop := int64(offset + limit - 1)
		lexEntries, errLex := redis.UsersLex.ZRange(ctx, variables.LexicographicGlobalKey, start, stop)
		if errLex != nil {
			return nil, errLex
		}
		ids := make([]int64, 0, len(lexEntries))
		for _, entry := range lexEntries {
			parts := strings.Split(entry, ":")
			if len(parts) == 2 {
				if id := pkg.ParseInt64(parts[1]); id > 0 {
					ids = append(ids, id)
				}
			}
		}
		return ids, nil
	}

	return []int64{}, nil
}

// isUserActiveAndEligibleForRecoCron vérifie qu'un utilisateur est éligible (non banni, non désactivé)
// et a eu une activité récente (>= cutoffTimeMs ou en ligne).
func isUserActiveAndEligibleForRecoCron(ctx context.Context, userID int64, cutoffTimeMs int64) bool {
	if redis.UsersAuth != nil {
		var u auth_models.UserPayload
		if err := redis.UsersAuth.GetObjectInt64(ctx, userID, &u); err == nil && u.ID != 0 {
			if u.Banned || u.Desactivated {
				return false
			}
			if u.UpdatedAt >= cutoffTimeMs || u.CreatedAt >= cutoffTimeMs {
				return true
			}
		}
	}

	if cache_service.IsUserOnline(ctx, userID) {
		return true
	}

	if profile, errTel := cache_service.GetTelemetryProfile(ctx, userID); errTel == nil && profile.TimestampMs >= cutoffTimeMs {
		return true
	}

	if redis.InboxActivity != nil {
		if ts, errAct := redis.InboxActivity.GetInt64(ctx, userID); errAct == nil && ts >= cutoffTimeMs {
			return true
		}
	}

	return false
}
