package admin_service

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/anti_ban_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// enforceConfirmedHardBanBlock applique la séquence stricte fail-closed NL-10 :
//  1. Pose immédiate de `security:user_block_state:<uid> = pending` en Tier 1 Core (bloque instantanément l'utilisateur).
//  2. Suppression synchrone des sessions L1 (Sessions + SessionIndexes + SessionBlacklist), L2 Mongo et L3 PG,
//     invalidation UsersAuth, inscription SteganoBanlist et kick WebSocket cross-instance.
//  3. Vérification active (read-back) de Redis Core puis transition vers `blocked` + read-back final.
//
// Si une étape obligatoire échoue (ex. Redis Core indisponible), marque `failed` (restant fail-closed pour
// l'utilisateur) et retourne une erreur explicite — ne prétend JAMAIS `blocked`.
func enforceConfirmedHardBanBlock(
	ctx context.Context,
	targetUserID int64,
	sessions []auth_models.SessionsPayload,
) (string, error) {
	// 1. Fail-closed immédiat : si Redis Core est indisponible, refus strict (jamais de faux succès).
	if errPending := cache_service.SetUserBlockState(ctx, targetUserID, cache_service.UserBlockStatePending); errPending != nil {
		return cache_service.UserBlockStateFailed, errPending
	}

	failBlock := func(cause error, reasonMsg string) (string, error) {
		_ = cache_service.SetUserBlockState(ctx, targetUserID, cache_service.UserBlockStateFailed)
		if _, ok := numan_error.AsAppError(cause); ok {
			return cache_service.UserBlockStateFailed, cause
		}
		return cache_service.UserBlockStateFailed, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			reasonMsg,
			cause,
		)
	}

	targetIDStr := strconv.FormatInt(targetUserID, 10)

	// 2. Ajout obligatoire en SteganoBanlist + invalidation UsersAuth (Tier 1 Core)
	if redis.SteganoBanlist == nil || !redis.SteganoBanlist.IsReady() {
		return failBlock(redis.ErrNotInitialized, "Impossible de confirmer le blocage : SteganoBanlist indisponible.")
	}
	if errSteg := redis.SteganoBanlist.SAdd(ctx, "global", targetIDStr); errSteg != nil {
		return failBlock(errSteg, "Impossible de confirmer le blocage dans SteganoBanlist.")
	}
	if errInvAuth := cache_service.InvalidateUserAuthCache(ctx, targetUserID); errInvAuth != nil {
		numan_log.Warn(ctx).Err(errInvAuth).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("hard_ban_user_auth_invalidate_failed")
	}

	// 3. Suppression synchrone des sessions L1 (Sessions + SessionIndexes) + tombstones SessionBlacklist
	//    et mise en file Write-Behind en un seul pipeline Redis.
	if len(sessions) > 0 {
		enqueueItems := make([]redis.EnqueueItem, 0, len(sessions))
		for _, sess := range sessions {
			idxKey := targetIDStr + ":" + sess.FirebaseInstallationID
			if redis.SessionBlacklist != nil && redis.SessionBlacklist.IsReady() {
				if errRev := redis.SessionBlacklist.SetRawWithTTL(ctx, idxKey, "revoked", 24*time.Hour); errRev != nil {
					return failBlock(errRev, "Impossible de révoquer les sessions dans Redis Core.")
				}
			}
			if redis.Sessions != nil && redis.Sessions.IsReady() && sess.ID > 0 {
				if errDel := redis.Sessions.DeleteObject(ctx, sess.ID); errDel != nil {
					return failBlock(errDel, "Impossible de purger les sessions actives L1.")
				}
			}
			if redis.SessionIndexes != nil && redis.SessionIndexes.IsReady() && sess.FirebaseInstallationID != "" {
				_ = redis.SessionIndexes.DeleteObject(ctx, idxKey)
			}
			enqueueItems = append(enqueueItems, redis.EnqueueItem{
				ID:           sess.ID,
				PartitionKey: targetUserID,
				Entity:       redis.EntitySession,
				Action:       redis.ActionDelete,
				Data:         sess,
				Target:       redis.TargetAll,
			})
		}
		if errQ := redis.EnqueueDBBatch(ctx, enqueueItems); errQ != nil {
			numan_log.Warn(ctx).Err(errQ).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("hard_ban_session_revoke_enqueue_batch_failed")
		}
	}

	// 4. Purge synchrone parallèle des sessions L2 Mongo et L3 Postgres (empêche toute résurrection)
	var (
		errMongoSess error
		errPgSess    error
		wgPurge      sync.WaitGroup
	)
	wgPurge.Add(1)
	go func() {
		defer wgPurge.Done()
		errMongoSess = mongo.MongoDeleteAllUserSessions(ctx, targetUserID)
	}()
	if pgInfra.WriteDB() != nil {
		wgPurge.Add(1)
		go func() {
			defer wgPurge.Done()
			_, errPgSess = postgres.FuncDeleteAllUserSessionsPG(ctx, targetUserID)
		}()
	}
	wgPurge.Wait()
	if errMongoSess != nil {
		return failBlock(errMongoSess, "Impossible de purger les sessions MongoDB.")
	}
	if errPgSess != nil {
		return failBlock(errPgSess, "Impossible de purger les sessions PostgreSQL.")
	}

	// 5. Déconnexion forcée WebSocket locale + inter-instances via Redis Pub/Sub
	if errKick := cache_service.PublishForceKickUser(ctx, targetUserID); errKick != nil {
		return failBlock(errKick, "Impossible de confirmer la déconnexion WebSocket de l'utilisateur.")
	}

	// 6. Transition vers `blocked` + vérification active (read-back) dans Redis Core
	if errSetBlocked := cache_service.SetUserBlockState(ctx, targetUserID, cache_service.UserBlockStateBlocked); errSetBlocked != nil {
		return failBlock(errSetBlocked, "Impossible de finaliser l'état blocked dans Redis Core.")
	}
	if errVerify := cache_service.VerifyUserBlockState(ctx, targetUserID, cache_service.UserBlockStateBlocked); errVerify != nil {
		return failBlock(errVerify, "Échec de la vérification active du blocage dans Redis Core.")
	}

	return cache_service.UserBlockStateBlocked, nil
}

// ExecuteAdminHardBanService exécute le bannissement définitif d'un compte (Hard Ban immédiat)
// et ne retourne HTTP 200 `{block_status: "blocked"}` qu'après vérification effective du blocage (NL-10).
func ExecuteAdminHardBanService(ctx context.Context, adminID int64, input admin_models.AdminHardBanInput) (admin_models.AdminHardBanOutput, error) {
	return executeAdminHardBan(ctx, adminID, input, false)
}

func executeAdminHardBan(ctx context.Context, adminID int64, input admin_models.AdminHardBanInput, skipTicketClosure bool) (admin_models.AdminHardBanOutput, error) {
	if adminID <= 0 {
		return admin_models.AdminHardBanOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by admin_models.AdminHardBanInput.Validate; propagate it without wrapping again.
		return admin_models.AdminHardBanOutput{}, errVal
	}
	nowMs := domain.NowMillis()

	// 1. Chargement des sessions existantes avant purge synchrone
	sessions, errSess := postgres.FuncLoadAllUserSessions(ctx, input.TargetUserID)
	if errSess != nil {
		numan_log.Warn(ctx).Err(errSess).Dep(numan_log.DepPostgres).TargetUserID(input.TargetUserID).Msg("hard_ban_sessions_load_failed")
	}

	// 2. Application & vérification stricte fail-closed du blocage (pending -> purge L1/L2/L3 + kick WS -> blocked)
	blockStatus, errBlock := enforceConfirmedHardBanBlock(ctx, input.TargetUserID, sessions)
	if errBlock != nil {
		return admin_models.AdminHardBanOutput{
			TargetUserID:    input.TargetUserID,
			Banned:          false,
			BlockStatus:     blockStatus,
			TrustScore:      variables.TrustScoreHardBan,
			CGUFeedbackNote: input.CGUFeedbackNote,
			ExecutedAt:      nowMs,
		}, errBlock
	}

	// 3, 4 & 5. Parallélisation post-confirmation (le blocage effectif NL-10 est déjà vérifié ci-dessus) :
	// - Mise à 0.00 en cache SPEED L1
	// - Enregistrement complet anti-réinscription (SteganoBan + email/phone hash + appareils + certifications + DeviceCheck)
	// - Publication de l'événement majeur dans le Worker de réputation
	steganoMember := strconv.FormatInt(input.TargetUserID, 10)
	var wgPost sync.WaitGroup
	wgPost.Add(3)
	go func() {
		defer wgPost.Done()
		userLite, errLite := cache_service.GetUserLite(ctx, input.TargetUserID)
		if errLite == nil && userLite.ID > 0 {
			userLite.TrustScore = variables.TrustScoreHardBan
			if errSet := redis.UsersLite.SetObject(ctx, input.TargetUserID, userLite); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).TargetUserID(input.TargetUserID).Msg("hard_ban_trust_score_cache_update_failed")
			}
		}
	}()
	go func() {
		defer wgPost.Done()
		anti_ban_service.EnforceAntiEvasionOnHardBan(ctx, input.TargetUserID, steganoMember, input.Reason, input.ReportID, sessions)
	}()
	go func() {
		defer wgPost.Done()
		if errTrust := PublishTrustScoreEvent(ctx, input.TargetUserID, variables.TrustTriggerMajorInfraction, input.TargetUserID, input.Reason); errTrust != nil {
			numan_log.Warn(ctx).Err(errTrust).Dep(numan_log.DepRedis).TargetUserID(input.TargetUserID).Msg("hard_ban_trust_event_publish_failed")
		}
	}()
	wgPost.Wait()

	// 6. Clôture éventuelle du ticket associé avec feedback CGU (ignorée si l'appelant gère déjà la clôture/archivage)
	if !skipTicketClosure && input.ReportID > 0 {
		if ticket, errTicket := cache_service.GetModerationTicket(ctx, input.ReportID); errTicket == nil {
			ticket.State = variables.ReportStateClosed
			ticket.CGUFeedbackNote = pkg.CleanStr(input.CGUFeedbackNote)
			ticket.ResolutionOutcome = "hard_ban_executed"
			ticket.UpdatedAt = nowMs
			if errTicketVal := ticket.Validate(); errTicketVal != nil {
				return admin_models.AdminHardBanOutput{}, errTicketVal
			}
			if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
				numan_log.Warn(ctx).Err(errSave).Dep(numan_log.DepRedis).ReportID(ticket.ReportID).Msg("hard_ban_ticket_cache_save_failed")
			}
			if errRem := cache_service.RemoveTicketFromAllModerationQueues(ctx, ticket.ReportID); errRem != nil {
				numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).ReportID(ticket.ReportID).Msg("hard_ban_ticket_queue_remove_failed")
			}
			if pgInfra.WriteDB() != nil {
				if errArch := postgres.FuncArchiveClosedReport(ctx, ticket.ReportID, variables.ReportStateClosed, fmt.Sprintf("Hard Ban exécuté par l'Administration : %s", input.Reason)); errArch != nil {
					return admin_models.AdminHardBanOutput{
						TargetUserID: input.TargetUserID,
						Banned:       false,
						BlockStatus:  cache_service.UserBlockStateFailed,
						ExecutedAt:   nowMs,
					}, errArch
				}
			}
		}
	}

	numan_log.Info(ctx).
		TargetUserID(input.TargetUserID).
		ReportID(input.ReportID).
		Str("block_status", blockStatus).
		Msg("admin_hard_ban_executed")

	return admin_models.AdminHardBanOutput{
		TargetUserID:    input.TargetUserID,
		Banned:          true,
		BlockStatus:     blockStatus,
		TrustScore:      variables.TrustScoreHardBan,
		CGUFeedbackNote: input.CGUFeedbackNote,
		ExecutedAt:      nowMs,
	}, nil
}
