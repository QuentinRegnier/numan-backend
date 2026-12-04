package admin_service

import (
	"context"
	"fmt"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ResolveAdminAuditService permet à un Administrateur (Grade 4) de trancher l'audit des 3 blâmes.
func ResolveAdminAuditService(ctx context.Context, adminID int64, adminGrade int, input admin_models.ResolveAdminAuditInput) (admin_models.ResolveAdminAuditOutput, error) {
	if adminID <= 0 {
		return admin_models.ResolveAdminAuditOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification requise.", nil)
	}
	if adminGrade != variables.UserGradeAdmin {
		return admin_models.ResolveAdminAuditOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seul un Administrateur (Grade 4) peut statuer sur un audit de blâmes.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by admin_models.ResolveAdminAuditInput.Validate; propagate it without wrapping again.
		return admin_models.ResolveAdminAuditOutput{}, errVal
	}

	ticket, err := cache_service.GetModerationTicket(ctx, input.ReportID)
	if err != nil {
		// Error already wrapped by cache_service.GetModerationTicket; propagate it without wrapping again.
		return admin_models.ResolveAdminAuditOutput{}, err
	}
	if ticket.State != variables.ReportStateEscalated || ticket.EscalationType != "blame_quota_audit" {
		return admin_models.ResolveAdminAuditOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Ce ticket n'est pas un audit de quota de 3 blâmes en attente.", nil)
	}

	nowMs := domain.NowMillis()
	if errRem := cache_service.RemoveTicketFromModerationQueue(ctx, variables.ModerationQueueAdmin, ticket.ReportID); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Int64("report_id", ticket.ReportID).Msg("Échec retrait du ticket de la file admin lors de la résolution d'audit")
	}

	out := admin_models.ResolveAdminAuditOutput{}

	if input.Decision == "validate" {
		// DÉCISION FATALE : Confirmation des 3 blâmes -> Bannissement définitif (Hard Ban)
		_, errBan := ExecuteAdminHardBanService(ctx, adminID, admin_models.AdminHardBanInput{
			TargetUserID:    ticket.TargetOwnerID,
			ReportID:        ticket.ReportID,
			Reason:          fmt.Sprintf("Confirmation de l'audit des 3 blâmes : %s", input.Rationale),
			CGUFeedbackNote: "Sanction validée par l'Administration suite à 3 infractions répétées.",
		})
		if errBan != nil {
			// Error already wrapped by ExecuteAdminHardBanService; propagate it without wrapping again.
			return admin_models.ResolveAdminAuditOutput{}, errBan
		}
		out.TargetBanned = true

		// Récompense des modérateurs ayant instruit les blâmes (+0.02 de T_mod)
		modIDsToReward := make(map[int64]struct{})
		for _, b := range ticket.AuditBlameRecords {
			if b.ProposerModID > 0 {
				modIDsToReward[b.ProposerModID] = struct{}{}
			}
			if b.ValidatorModID > 0 {
				modIDsToReward[b.ValidatorModID] = struct{}{}
			}
		}
		for mID := range modIDsToReward {
			st, errSt := cache_service.GetOrInitModeratorStats(ctx, mID, variables.UserGradeModerator)
			if errSt != nil {
				// Error already wrapped by cache_service.GetOrInitModeratorStats; propagate it without wrapping again.
				return admin_models.ResolveAdminAuditOutput{}, errSt
			}
			st.ModeratorTrustScore = clampTrustUnit(st.ModeratorTrustScore + variables.ModTrustValidationBonus)
			if errSave := cache_service.SaveModeratorStats(ctx, st); errSave != nil {
				// Error already wrapped by cache_service.SaveModeratorStats; propagate it without wrapping again.
				return admin_models.ResolveAdminAuditOutput{}, errSave
			}
			out.RewardedModIDs = append(out.RewardedModIDs, mID)
		}

		ticket.ResolutionOutcome = "blames_validated_fatal_ban"
	} else {
		// PARDON / RÉVOCATION : Révocation totale ou partielle des blâmes infondés ou abusifs
		revokedSet := make(map[int64]bool)
		if len(input.RevokedBlameReportIDs) > 0 {
			for _, id := range input.RevokedBlameReportIDs {
				revokedSet[id] = true
			}
		} else {
			// Si aucun ID spécifique n'est spécifié, tous les blâmes audités sont révoqués
			for _, b := range ticket.AuditBlameRecords {
				revokedSet[b.ReportID] = true
			}
		}

		// Filtrage des blâmes : on sépare les blâmes révoqués des blâmes conservés
		var retainedBlames []moderation_models.BlameRecord
		modIDsToPenalize := make(map[int64]struct{})

		for _, b := range ticket.AuditBlameRecords {
			if revokedSet[b.ReportID] {
				// Blâme révoqué : on sanctionne uniquement ses deux modérateurs (A et B)
				if b.ProposerModID > 0 {
					modIDsToPenalize[b.ProposerModID] = struct{}{}
				}
				if b.ValidatorModID > 0 {
					modIDsToPenalize[b.ValidatorModID] = struct{}{}
				}
			} else {
				// Blâme maintenu
				retainedBlames = append(retainedBlames, b)
			}
		}

		// Rétablissement ou ajustement du compteur de blâmes de la cible
		targetStats, errStats := cache_service.GetOrInitModeratorStats(ctx, ticket.TargetOwnerID, 0)
		if errStats != nil {
			// Error already wrapped by cache_service.GetOrInitModeratorStats; propagate it without wrapping again.
			return admin_models.ResolveAdminAuditOutput{}, errStats
		}
		targetStats.BlameHistory = retainedBlames
		targetStats.BlameCount = len(retainedBlames)
		targetStats.UpdatedAt = nowMs
		if errSave := cache_service.SaveModeratorStats(ctx, targetStats); errSave != nil {
			// Error already wrapped by cache_service.SaveModeratorStats; propagate it without wrapping again.
			return admin_models.ResolveAdminAuditOutput{}, errSave
		}

		// Récompense de réputation suite à contestation gagnée (§C.13 : +0.08)
		if len(revokedSet) > 0 && ticket.TargetOwnerID > 0 {
			if errTrust := PublishTrustScoreEvent(
				ctx,
				ticket.TargetOwnerID,
				variables.TrustTriggerSuccessfulAppeal,
				ticket.TargetID,
				"Contestation gagnée : révocation de blâme injustifié par l'Administration",
			); errTrust != nil {
				numan_log.Warn(ctx).Err(errTrust).Int64("target_user_id", ticket.TargetOwnerID).Int64("report_id", ticket.ReportID).Msg("Échec publication événement TrustScore après révocation de blâme")
			}
		}

		// Application de la pénalité sévère T_mod (-0.25) sur les modérateurs des seuls blâmes révoqués
		for mID := range modIDsToPenalize {
			st, errSt := cache_service.GetOrInitModeratorStats(ctx, mID, variables.UserGradeModerator)
			if errSt != nil {
				// Error already wrapped by cache_service.GetOrInitModeratorStats; propagate it without wrapping again.
				return admin_models.ResolveAdminAuditOutput{}, errSt
			}
			st.ModeratorTrustScore = clampTrustUnit(st.ModeratorTrustScore - variables.ModTrustFalseBlamePenalty)
			out.PenalizedModIDs = append(out.PenalizedModIDs, mID)

			// Révocation automatique des privilèges si T_mod < 0.50
			if st.ModeratorTrustScore < variables.ModTrustRevocationThreshold {
				st.Grade = variables.UserGradeUser
				out.DemotedModIDs = append(out.DemotedModIDs, mID)
				numan_log.Warn(ctx).
					Int64("demoted_mod_id", mID).
					Float64("t_mod", st.ModeratorTrustScore).
					Msg("Révocation automatique des droits de modérateur suite à blâmes abusifs répétés.")

				// Mise à jour synchrone du cache SPEED L1
				if uLite, errU := cache_service.GetUserLite(ctx, mID); errU == nil && uLite.ID > 0 {
					uLite.Grade = variables.UserGradeUser
					if errUpd := cache_service.UpdateUserLiteInSpeedCache(ctx, uLite); errUpd != nil {
						numan_log.Warn(ctx).Err(errUpd).Int64("demoted_mod_id", mID).Msg("Échec mise à jour SPEED L1 lors de la rétrogradation d'un modérateur")
					}
				}

				// Persistance asynchrone du grade utilisateur via EnqueueDB (PostgreSQL / MongoDB)
				uPayload := auth_models.UserPayload{
					ID:        mID,
					Grade:     variables.UserGradeUser,
					UpdatedAt: nowMs,
				}
				if errQ := redis.EnqueueDB(ctx, mID, mID, redis.EntityUser, redis.ActionUpdate, uPayload, redis.TargetAll); errQ != nil {
					numan_log.Error(ctx).Err(errQ).Int64("demoted_mod_id", mID).Msg("Échec EnqueueDB de la rétrogradation du grade modérateur")
				}
			}
			if errSave := cache_service.SaveModeratorStats(ctx, st); errSave != nil {
				// Error already wrapped by cache_service.SaveModeratorStats; propagate it without wrapping again.
				return admin_models.ResolveAdminAuditOutput{}, errSave
			}
		}

		if len(retainedBlames) == 0 {
			ticket.ResolutionOutcome = "blames_revoked_pardon"
		} else {
			ticket.ResolutionOutcome = fmt.Sprintf("blames_partially_revoked_%d_retained", len(retainedBlames))
		}
	}

	ticket.State = variables.ReportStateClosed
	ticket.ReviewerRationale = pkg.CleanStr(input.Rationale)
	ticket.UpdatedAt = nowMs
	if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
		// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
		return admin_models.ResolveAdminAuditOutput{}, errSave
	}
	if errArch := postgres.FuncArchiveClosedReport(ctx, ticket.ReportID, variables.ReportStateClosed, fmt.Sprintf("Résolution Audit Administrateur : %s", ticket.ResolutionOutcome)); errArch != nil {
		numan_log.Warn(ctx).Err(errArch).Int64("report_id", ticket.ReportID).Msg("Échec archivage PostgreSQL L3 du ticket d'audit résolu")
	}

	out.Ticket = ToPublicTicketView(ticket, true)
	return out, nil
}
