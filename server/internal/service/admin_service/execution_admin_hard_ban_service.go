package admin_service

import (
	"context"
	"fmt"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ExecuteAdminHardBanService exécute le bannissement définitif d'un compte (Hard Ban immédiat).
func ExecuteAdminHardBanService(ctx context.Context, adminID int64, input admin_models.AdminHardBanInput) (admin_models.AdminHardBanOutput, error) {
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
			numan_log.Warn(ctx).Err(errSet).Int64("target_user_id", input.TargetUserID).Msg("Échec mise à jour TrustScore L1 lors du Hard Ban")
		}
	}

	// 2. Révocation immédiate des sessions L1 (Tombstone Blacklist + EnqueueDB Delete)
	sessions, errSess := postgres.FuncLoadAllUserSessions(ctx, input.TargetUserID)
	if errSess != nil {
		numan_log.Warn(ctx).Err(errSess).Int64("target_user_id", input.TargetUserID).Msg("Impossible de charger les sessions utilisateur pour révocation lors du Hard Ban")
	} else {
		for _, sess := range sessions {
			idxKey := fmt.Sprintf("%d:%s", input.TargetUserID, sess.FirebaseInstallationID)
			if errRev := redis.SessionBlacklist.SetPrimitive(ctx, idxKey, "revoked"); errRev != nil {
				numan_log.Warn(ctx).Err(errRev).Int64("target_user_id", input.TargetUserID).Int64("session_id", sess.ID).Msg("Échec inscription session en blacklist L1 lors du Hard Ban")
			}
			if errExp := redis.Expire(ctx, idxKey, 24*time.Hour); errExp != nil {
				numan_log.Warn(ctx).Err(errExp).Int64("target_user_id", input.TargetUserID).Int64("session_id", sess.ID).Msg("Échec TTL blacklist session L1 lors du Hard Ban")
			}
			if errQ := redis.EnqueueDB(ctx, sess.ID, input.TargetUserID, redis.EntitySession, redis.ActionDelete, sess, redis.TargetAll); errQ != nil {
				numan_log.Error(ctx).Err(errQ).Int64("target_user_id", input.TargetUserID).Int64("session_id", sess.ID).Msg("Échec EnqueueDB révocation session lors du Hard Ban")
			}
		}
	}

	// 3. Enregistrement du bannissement stéganographique (O(1) Redis + Table PostgreSQL)
	steganoMember := fmt.Sprintf("%d", input.TargetUserID)
	if redis.SteganoBanlist != nil {
		if errSAdd := redis.SteganoBanlist.SAdd(ctx, "global", steganoMember); errSAdd != nil {
			numan_log.Warn(ctx).Err(errSAdd).Int64("target_user_id", input.TargetUserID).Msg("Échec inscription stéganographique Redis L1 lors du Hard Ban")
		}
	}
	if errSteganoPG := postgres.FuncRegisterSteganoBan(ctx, input.TargetUserID, steganoMember, input.Reason, input.ReportID); errSteganoPG != nil {
		numan_log.Warn(ctx).Err(errSteganoPG).Int64("target_user_id", input.TargetUserID).Msg("Échec enregistrement bannissement stéganographique PostgreSQL L3 lors du Hard Ban")
	}

	// 4. Publication de l'événement majeur dans le Worker de réputation
	if errTrust := PublishTrustScoreEvent(ctx, input.TargetUserID, variables.TrustTriggerMajorInfraction, input.TargetUserID, input.Reason); errTrust != nil {
		numan_log.Warn(ctx).Err(errTrust).Int64("target_user_id", input.TargetUserID).Msg("Échec publication événement TrustScore lors du Hard Ban")
	}

	// 5. Clôture éventuelle du ticket associé avec feedback CGU
	if input.ReportID > 0 {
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
				numan_log.Warn(ctx).Err(errSave).Int64("report_id", ticket.ReportID).Msg("Échec sauvegarde ticket clôturé après Hard Ban")
			}
			if errRem := cache_service.RemoveTicketFromAllModerationQueues(ctx, ticket.ReportID); errRem != nil {
				numan_log.Warn(ctx).Err(errRem).Int64("report_id", ticket.ReportID).Msg("Échec retrait du ticket des files de modération après Hard Ban")
			}
			if errArch := postgres.FuncArchiveClosedReport(ctx, ticket.ReportID, variables.ReportStateClosed, fmt.Sprintf("Hard Ban exécuté par l'Administration : %s", input.Reason)); errArch != nil {
				numan_log.Warn(ctx).Err(errArch).Int64("report_id", ticket.ReportID).Msg("Échec archivage PostgreSQL L3 du ticket après Hard Ban")
			}
		}
	}

	numan_log.Warn(ctx).
		Int64("admin_id", adminID).
		Int64("banned_user_id", input.TargetUserID).
		Msg("Bannissement définitif (Hard Ban) exécuté par l'Administration.")

	return admin_models.AdminHardBanOutput{
		TargetUserID:    input.TargetUserID,
		Banned:          true,
		TrustScore:      variables.TrustScoreHardBan,
		CGUFeedbackNote: input.CGUFeedbackNote,
		ExecutedAt:      nowMs,
	}, nil
}
