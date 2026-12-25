package admin_service

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/anti_ban_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ExecuteAdminHardBanService exécute le bannissement définitif d'un compte (Hard Ban immédiat).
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

	// 1. Mise à 0.00 et marquage du compte banni en cache SPEED L1
	userLite, errLite := cache_service.GetUserLite(ctx, input.TargetUserID)
	if errLite == nil && userLite.ID > 0 {
		userLite.TrustScore = variables.TrustScoreHardBan
		if errSet := redis.UsersLite.SetObject(ctx, input.TargetUserID, userLite); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).TargetUserID(input.TargetUserID).Msg("hard_ban_trust_score_cache_update_failed")
		}
	}

	// 2. Révocation immédiate des sessions L1 (Tombstone Blacklist + EnqueueDB Delete)
	sessions, errSess := postgres.FuncLoadAllUserSessions(ctx, input.TargetUserID)
	if errSess != nil {
		numan_log.Warn(ctx).Err(errSess).Dep(numan_log.DepPostgres).TargetUserID(input.TargetUserID).Msg("hard_ban_sessions_load_failed")
	} else {
		targetIDStr := strconv.FormatInt(input.TargetUserID, 10)
		for _, sess := range sessions {
			idxKey := targetIDStr + ":" + sess.FirebaseInstallationID
			if errRev := redis.SessionBlacklist.SetRawWithTTL(ctx, idxKey, "revoked", 24*time.Hour); errRev != nil {
				numan_log.Warn(ctx).Err(errRev).Dep(numan_log.DepRedis).TargetUserID(input.TargetUserID).SessionID(sess.ID).Msg("hard_ban_session_blacklist_set_failed")
			}
			if errQ := redis.EnqueueDB(ctx, sess.ID, input.TargetUserID, redis.EntitySession, redis.ActionDelete, sess, redis.TargetAll); errQ != nil {
				numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Entity(string(redis.EntitySession), sess.ID).Action(numan_log.ActionDelete).TargetUserID(input.TargetUserID).SessionID(sess.ID).Msg("hard_ban_session_revoke_enqueue_failed")
			}
		}
	}

	// 3. Enregistrement complet anti-réinscription (SteganoBan + email_hash/phone_hash + appareils + certifications + DeviceCheck)
	steganoMember := strconv.FormatInt(input.TargetUserID, 10)
	anti_ban_service.EnforceAntiEvasionOnHardBan(ctx, input.TargetUserID, steganoMember, input.Reason, input.ReportID, sessions)

	// 4. Publication de l'événement majeur dans le Worker de réputation
	if errTrust := PublishTrustScoreEvent(ctx, input.TargetUserID, variables.TrustTriggerMajorInfraction, input.TargetUserID, input.Reason); errTrust != nil {
		numan_log.Warn(ctx).Err(errTrust).Dep(numan_log.DepRedis).TargetUserID(input.TargetUserID).Msg("hard_ban_trust_event_publish_failed")
	}

	// 5. Clôture éventuelle du ticket associé avec feedback CGU (ignorée si l'appelant gère déjà la clôture/archivage)
	if !skipTicketClosure && input.ReportID > 0 {
		if ticket, errTicket := cache_service.GetModerationTicket(ctx, input.ReportID); errTicket == nil {
			ticket.State = variables.ReportStateClosed
			ticket.CGUFeedbackNote = pkg.CleanStr(input.CGUFeedbackNote)
			ticket.ResolutionOutcome = "hard_ban_executed"
			ticket.UpdatedAt = nowMs
			if errTicketVal := ticket.Validate(); errTicketVal != nil {
				// Error already wrapped by moderation_models.ModerationTicketRecord.Validate; propagate it without wrapping again.
				return admin_models.AdminHardBanOutput{}, errTicketVal
			}
			if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
				numan_log.Warn(ctx).Err(errSave).Dep(numan_log.DepRedis).ReportID(ticket.ReportID).Msg("hard_ban_ticket_cache_save_failed")
			}
			if errRem := cache_service.RemoveTicketFromAllModerationQueues(ctx, ticket.ReportID); errRem != nil {
				numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).ReportID(ticket.ReportID).Msg("hard_ban_ticket_queue_remove_failed")
			}
			if errArch := postgres.FuncArchiveClosedReport(ctx, ticket.ReportID, variables.ReportStateClosed, fmt.Sprintf("Hard Ban exécuté par l'Administration : %s", input.Reason)); errArch != nil {
				numan_log.Warn(ctx).Err(errArch).Dep(numan_log.DepPostgres).ReportID(ticket.ReportID).Msg("hard_ban_ticket_archive_failed")
			}
		}
	}

	numan_log.Info(ctx).
		TargetUserID(input.TargetUserID).
		ReportID(input.ReportID).
		Msg("admin_hard_ban_executed")

	return admin_models.AdminHardBanOutput{
		TargetUserID:    input.TargetUserID,
		Banned:          true,
		TrustScore:      variables.TrustScoreHardBan,
		CGUFeedbackNote: input.CGUFeedbackNote,
		ExecutedAt:      nowMs,
	}, nil
}
