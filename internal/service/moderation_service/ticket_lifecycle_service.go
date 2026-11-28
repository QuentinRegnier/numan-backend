package moderation_service

import (
	"context"
	"fmt"

	"github.com/QuentinRegnier/numan-backend/internal/domain"
	"github.com/QuentinRegnier/numan-backend/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/internal/domain/models/report_models"
	"github.com/QuentinRegnier/numan-backend/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/internal/variables"
)

// ClaimTicketService permet à un modérateur de réclamer un ticket Pending pour traitement exclusif (verrou 48h).
func ClaimTicketService(ctx context.Context, modID int64, reportID int64) (*moderation_models.ModerationTicketPublicView, error) {
	if errVal := (&moderation_models.ClaimTicketInput{ReportID: reportID}).Validate(); errVal != nil {
		// Error already wrapped by moderation_models.ClaimTicketInput.Validate; propagate it without wrapping again.
		return nil, errVal
	}
	ticket, err := cache_service.GetModerationTicket(ctx, reportID)
	if err != nil {
		// Error already wrapped by cache_service.GetModerationTicket; propagate it without wrapping again.
		return nil, err
	}
	if ticket.State != variables.ReportStatePending {
		return nil, numan_error.NewConflict(numan_error.CodeConflict, "Ce ticket n'est pas en attente de traitement.", nil)
	}

	nowMs := domain.NowMillis()
	lockExpiresAtMs := nowMs + int64(variables.ModerationLockTTL.Milliseconds())

	acquired, errLock := cache_service.AcquireTicketLock(ctx, reportID, modID, lockExpiresAtMs, variables.ModerationLockTTL)
	if errLock != nil {
		// Error already wrapped by cache_service.AcquireTicketLock; propagate it without wrapping again.
		return nil, errLock
	}
	if !acquired {
		return nil, numan_error.NewConflict(numan_error.CodeConflict, "Ce ticket est déjà pris en charge par un autre modérateur.", nil)
	}

	if errRem := cache_service.RemoveTicketFromModerationQueue(ctx, variables.ModerationQueueActive, reportID); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Int64("report_id", reportID).Msg("Échec du retrait du ticket de la file active lors de la prise en charge")
	}

	ticket.State = variables.ReportStateInProgress
	ticket.ClaimedByModID = modID
	ticket.LockExpiresAtMs = lockExpiresAtMs
	ticket.UpdatedAt = nowMs

	if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
		if errRel := cache_service.ReleaseTicketLock(ctx, reportID); errRel != nil {
			numan_log.Warn(ctx).Err(errRel).Int64("report_id", reportID).Msg("Échec de libération du verrou après erreur de sauvegarde du ticket")
		}
		// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
		return nil, errSave
	}

	numan_log.Info(ctx).
		Entity("report", reportID).
		Int64("mod_id", modID).
		Msg("Ticket de modération réclamé avec succès (verrou exclusif 48h posé).")

	view := ToPublicTicketView(ticket, false)
	return &view, nil
}

// ReleaseTicketService permet au modérateur détenteur de libérer volontairement un ticket InProgress et le remettre en Pending.
func ReleaseTicketService(ctx context.Context, modID int64, modGrade int, reportID int64) (*moderation_models.ModerationTicketPublicView, error) {
	if errVal := (&moderation_models.ReleaseTicketInput{ReportID: reportID}).Validate(); errVal != nil {
		// Error already wrapped by moderation_models.ReleaseTicketInput.Validate; propagate it without wrapping again.
		return nil, errVal
	}
	ticket, err := cache_service.GetModerationTicket(ctx, reportID)
	if err != nil {
		// Error already wrapped by cache_service.GetModerationTicket; propagate it without wrapping again.
		return nil, err
	}
	if ticket.State != variables.ReportStateInProgress {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le ticket n'est pas en cours de traitement.", nil)
	}
	if ticket.ClaimedByModID != modID && modGrade != variables.UserGradeAdmin {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous n'êtes pas le modérateur assigné à ce ticket.", nil)
	}

	if errRel := cache_service.ReleaseTicketLock(ctx, reportID); errRel != nil {
		numan_log.Warn(ctx).Err(errRel).Int64("report_id", reportID).Msg("Échec de libération du verrou exclusif lors de la remise en file")
	}

	ticket.State = variables.ReportStatePending
	ticket.ClaimedByModID = 0
	ticket.LockExpiresAtMs = 0
	ticket.UpdatedAt = domain.NowMillis()

	if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
		// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
		return nil, errSave
	}
	if errIdx := cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueActive, reportID, ticket.PriorityScore); errIdx != nil {
		numan_log.Warn(ctx).Err(errIdx).Int64("report_id", reportID).Msg("Échec de ré-indexation du ticket libéré dans la file active")
	}

	numan_log.Info(ctx).
		Entity("report", reportID).
		Int64("mod_id", modID).
		Msg("Ticket de modération libéré et réintégré dans la file active.")

	view := ToPublicTicketView(ticket, false)
	return &view, nil
}

// RequestTicketInfoService gèle un ticket InProgress en attente d'un complément d'information du plaignant (minuteur 7j).
func RequestTicketInfoService(ctx context.Context, modID int64, modGrade int, input moderation_models.RequestTicketInfoInput) (*moderation_models.ModerationTicketPublicView, error) {
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.RequestTicketInfoInput.Validate; propagate it without wrapping again.
		return nil, errVal
	}
	ticket, err := cache_service.GetModerationTicket(ctx, input.ReportID)
	if err != nil {
		// Error already wrapped by cache_service.GetModerationTicket; propagate it without wrapping again.
		return nil, err
	}
	if ticket.State != variables.ReportStateInProgress {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le ticket doit être en cours de traitement pour demander un complément.", nil)
	}
	if ticket.ClaimedByModID != modID && modGrade != variables.UserGradeAdmin {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous n'êtes pas le modérateur assigné à ce ticket.", nil)
	}

	nowMs := domain.NowMillis()
	waitingUntilMs := nowMs + int64(variables.ModerationWaitingInfoTTL.Milliseconds())

	// Libération du verrou InProgress et enregistrement de l'échéance de 7 jours
	if errRel := cache_service.ReleaseTicketLock(ctx, input.ReportID); errRel != nil {
		numan_log.Warn(ctx).Err(errRel).Int64("report_id", input.ReportID).Msg("Échec de libération du verrou lors de la demande d'information")
	}
	if errSched := cache_service.ScheduleTicketWaitingInfoExpiration(ctx, input.ReportID, waitingUntilMs); errSched != nil {
		numan_log.Warn(ctx).Err(errSched).Int64("report_id", input.ReportID).Msg("Échec de planification de l'expiration WaitingForInfo")
	}

	ticket.State = variables.ReportStateWaitingForInfo
	ticket.InfoRequestMessage = pkg.CleanStr(input.Question)
	ticket.WaitingUntilMs = waitingUntilMs
	ticket.UpdatedAt = nowMs

	if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
		// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
		return nil, errSave
	}

	view := ToPublicTicketView(ticket, false)
	return &view, nil
}

// ReplyTicketInfoService permet au plaignant de répondre, ce qui réactive immédiatement le ticket en InProgress pour le même modérateur.
func ReplyTicketInfoService(ctx context.Context, callerID int64, callerGrade int, input moderation_models.ReplyTicketInfoInput) (*moderation_models.ModerationTicketPublicView, error) {
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.ReplyTicketInfoInput.Validate; propagate it without wrapping again.
		return nil, errVal
	}
	ticket, err := cache_service.GetModerationTicket(ctx, input.ReportID)
	if err != nil {
		// Error already wrapped by cache_service.GetModerationTicket; propagate it without wrapping again.
		return nil, err
	}
	if ticket.State != variables.ReportStateWaitingForInfo {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le ticket n'est pas en attente d'information.", nil)
	}

	isReporter := false
	for _, repID := range ticket.ReporterIDs {
		if repID == callerID {
			isReporter = true
			break
		}
	}
	if !isReporter && callerGrade != variables.UserGradeAdmin {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Seul le plaignant à l'origine du signalement peut répondre à cette demande.", nil)
	}

	nowMs := domain.NowMillis()
	lockExpiresAtMs := nowMs + int64(variables.ModerationLockTTL.Milliseconds())

	if errClear := cache_service.ClearTicketWaitingInfoExpiration(ctx, input.ReportID); errClear != nil {
		numan_log.Warn(ctx).Err(errClear).Int64("report_id", input.ReportID).Msg("Échec du nettoyage de l'expiration WaitingForInfo après réponse")
	}
	if ticket.ClaimedByModID > 0 {
		if _, errLock := cache_service.AcquireTicketLock(ctx, input.ReportID, ticket.ClaimedByModID, lockExpiresAtMs, variables.ModerationLockTTL); errLock != nil {
			numan_log.Warn(ctx).Err(errLock).Int64("report_id", input.ReportID).Msg("Échec de ré-acquisition du verrou après réponse du plaignant")
		}
	}

	ticket.State = variables.ReportStateInProgress
	ticket.InfoReplyMessage = pkg.CleanStr(input.Reply)
	ticket.WaitingUntilMs = 0
	ticket.LockExpiresAtMs = lockExpiresAtMs
	ticket.UpdatedAt = nowMs

	if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
		// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
		return nil, errSave
	}

	view := ToPublicTicketView(ticket, false)
	return &view, nil
}

// ProposeBlameService initie la procédure de blâme Four-Eyes (Modérateur A -> PendingPeerReview avec pseudonyme HMAC).
func ProposeBlameService(ctx context.Context, modID int64, modGrade int, input moderation_models.ProposeBlameInput) (*moderation_models.ModerationTicketPublicView, error) {
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.ProposeBlameInput.Validate; propagate it without wrapping again.
		return nil, errVal
	}
	ticket, err := cache_service.GetModerationTicket(ctx, input.ReportID)
	if err != nil {
		// Error already wrapped by cache_service.GetModerationTicket; propagate it without wrapping again.
		return nil, err
	}
	if ticket.State != variables.ReportStateInProgress {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le ticket doit être en cours de traitement pour proposer un blâme.", nil)
	}
	if ticket.ClaimedByModID != modID && modGrade != variables.UserGradeAdmin {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous n'êtes pas le modérateur assigné à ce ticket.", nil)
	}

	nowMs := domain.NowMillis()

	if errRel := cache_service.ReleaseTicketLock(ctx, input.ReportID); errRel != nil {
		numan_log.Warn(ctx).Err(errRel).Int64("report_id", input.ReportID).Msg("Échec de libération du verrou lors de la proposition de blâme")
	}

	ticket.State = variables.ReportStatePendingPeerReview
	ticket.ProposerModID = modID
	ticket.ProposerPseudonym = ""
	ticket.BlameMotivation = pkg.CleanStr(input.Motivation)
	ticket.LockExpiresAtMs = 0
	ticket.UpdatedAt = nowMs

	if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
		// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
		return nil, errSave
	}

	// Indexation dans la sous-file de validation croisée
	if errIdx := cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueuePeerReview, ticket.ReportID, ticket.PriorityScore); errIdx != nil {
		numan_log.Warn(ctx).Err(errIdx).Int64("report_id", ticket.ReportID).Msg("Échec d'indexation du ticket dans la file de validation croisée")
	}

	numan_log.Info(ctx).
		Entity("report", input.ReportID).
		Msg("Proposition de blâme initiée (Four-Eyes en attente).")

	view := ToPublicTicketView(ticket, false)
	return &view, nil
}

// ReviewBlameProposalService permet au Modérateur B de valider ou contredire la proposition de blâme sans connaître l'identité de Mod A.
func ReviewBlameProposalService(ctx context.Context, modID int64, modGrade int, input moderation_models.ReviewBlameInput) (*moderation_models.ModerationTicketPublicView, error) {
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.ReviewBlameInput.Validate; propagate it without wrapping again.
		return nil, errVal
	}
	ticket, err := cache_service.GetModerationTicket(ctx, input.ReportID)
	if err != nil {
		// Error already wrapped by cache_service.GetModerationTicket; propagate it without wrapping again.
		return nil, err
	}
	if ticket.State != variables.ReportStatePendingPeerReview {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le ticket n'est pas en attente de revue par un pair.", nil)
	}

	// INTERDICTION ABSOLUE D'AUTO-VALIDATION (§C.10.2) : L'erreur NE DOIT PAS révéler l'identité de Mod A
	if ticket.ProposerModID == modID && modGrade != variables.UserGradeAdmin {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Le modérateur proposant ne peut pas valider sa propre proposition de blâme.", nil)
	}

	nowMs := domain.NowMillis()
	if errRem := cache_service.RemoveTicketFromModerationQueue(ctx, variables.ModerationQueuePeerReview, input.ReportID); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Int64("report_id", input.ReportID).Msg("Échec du retrait du ticket de la file de validation croisée")
	}

	// CAS 1 : CONSENSUS ATTEINT (Validation du blâme)
	if input.Decision == "validate" {
		targetStats, errStats := cache_service.GetOrInitModeratorStats(ctx, ticket.TargetOwnerID, 0)
		if errStats != nil {
			// Error already wrapped by cache_service.GetOrInitModeratorStats; propagate it without wrapping again.
			return nil, errStats
		}

		newBlame := moderation_models.BlameRecord{
			ReportID:       ticket.ReportID,
			TargetType:     ticket.TargetType,
			TargetID:       ticket.TargetID,
			ProposerModID:  ticket.ProposerModID,
			ValidatorModID: modID,
			Motivation:     ticket.BlameMotivation,
			CreatedAt:      nowMs,
		}
		targetStats.BlameHistory = append(targetStats.BlameHistory, newBlame)
		targetStats.BlameCount++
		targetStats.UpdatedAt = nowMs
		if errSaveStats := cache_service.SaveModeratorStats(ctx, targetStats); errSaveStats != nil {
			// Error already wrapped by cache_service.SaveModeratorStats; propagate it without wrapping again.
			return nil, errSaveStats
		}

		// Sanction sur le contenu cible (Soft-Delete) et sur le Trust Score de l'auteur
		applyContentSoftDelete(ctx, ticket.TargetType, ticket.TargetID)
		if errTrust := PublishTrustScoreEvent(ctx, ticket.TargetOwnerID, variables.TrustTriggerMinorInfraction, ticket.TargetID, "Blâme confirmé par consensus Four-Eyes"); errTrust != nil {
			numan_log.Warn(ctx).Err(errTrust).Int64("report_id", ticket.ReportID).Int64("target_owner_id", ticket.TargetOwnerID).Msg("Échec de publication de l'événement TrustScore après validation de blâme")
		}

		// AUDIT DES 3 BLÂMES (§C.11) : Si le quota est atteint, émettre un Super-Report Système en Escalated
		if targetStats.BlameCount == variables.BlameQuotaForAudit {
			triggerThreeBlameSystemAudit(ctx, ticket.TargetOwnerID, targetStats.BlameHistory)
		}

		ticket.State = variables.ReportStateClosed
		ticket.ReviewerModID = modID
		ticket.ReviewerRationale = pkg.CleanStr(input.Rationale)
		ticket.ResolutionOutcome = "blame_validated"
		ticket.UpdatedAt = nowMs

		if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
			// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
			return nil, errSave
		}
		if errArch := postgres.FuncArchiveClosedReport(ctx, ticket.ReportID, variables.ReportStateClosed, fmt.Sprintf("Blâme validé par consensus modérateur : %s", ticket.BlameMotivation)); errArch != nil {
			numan_log.Warn(ctx).Err(errArch).Int64("report_id", ticket.ReportID).Msg("Échec d'archivage PostgreSQL L3 du ticket de blâme validé")
		}

		// Récompense les signaleurs initiaux
		for _, repID := range ticket.ReporterIDs {
			if errTrust := PublishTrustScoreEvent(ctx, repID, variables.TrustTriggerJustifiedReport, ticket.TargetID, "Signalement justifié validé par modération"); errTrust != nil {
				numan_log.Warn(ctx).Err(errTrust).Int64("report_id", ticket.ReportID).Int64("reporter_id", repID).Msg("Échec de publication de l'événement TrustScore pour le signaleur")
			}
		}

		view := ToPublicTicketView(ticket, false)
		return &view, nil
	}

	// CAS 2 : CONTRADICTION (Modérateur B s'oppose au blâme)
	ticket.ReviewerModID = modID
	ticket.ReviewerRationale = pkg.CleanStr(input.Rationale)
	ticket.EscalationType = "blame_contradiction"
	ticket.UpdatedAt = nowMs

	delegationEnabled := variables.ModerationAdminDelegationEnabled
	if delegationEnabled {
		// Délégation active : redirection vers la file Super-Modérateurs (T_mod > 0.90)
		ticket.State = variables.ReportStatePendingFinalVote
		if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
			// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
			return nil, errSave
		}
		if errIdx := cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueFinalVote, ticket.ReportID, ticket.PriorityScore); errIdx != nil {
			numan_log.Warn(ctx).Err(errIdx).Int64("report_id", ticket.ReportID).Msg("Échec d'indexation du ticket dans la file de vote final")
		}
		numan_log.Warn(ctx).Entity("report", ticket.ReportID).Msg("Contradiction de blâme : déléguée au vote final des Super-Modérateurs.")
	} else {
		// Délégation inactive : escalade directe vers les Administrateurs (Grade 4)
		ticket.State = variables.ReportStateEscalated
		if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
			// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
			return nil, errSave
		}
		if errIdx := cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueAdmin, ticket.ReportID, ticket.PriorityScore); errIdx != nil {
			numan_log.Warn(ctx).Err(errIdx).Int64("report_id", ticket.ReportID).Msg("Échec d'indexation du ticket dans la file Administrateur")
		}
		numan_log.Warn(ctx).Entity("report", ticket.ReportID).Msg("Contradiction de blâme : escaladée à la file Administrateur.")
	}

	view := ToPublicTicketView(ticket, false)
	return &view, nil
}

// ResolveFinalVoteService permet à un Super-Modérateur indépendant (T_mod > 0.90) ou à un Admin de trancher une contradiction.
func ResolveFinalVoteService(ctx context.Context, modID int64, modGrade int, input moderation_models.FinalVoteBlameInput) (*moderation_models.ModerationTicketPublicView, error) {
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.FinalVoteBlameInput.Validate; propagate it without wrapping again.
		return nil, errVal
	}
	ticket, err := cache_service.GetModerationTicket(ctx, input.ReportID)
	if err != nil {
		// Error already wrapped by cache_service.GetModerationTicket; propagate it without wrapping again.
		return nil, err
	}
	if ticket.State != variables.ReportStatePendingFinalVote && ticket.State != variables.ReportStateEscalated {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Ce ticket n'est pas en attente de vote d'arbitrage final.", nil)
	}

	// Mod C doit impérativement être distinct de Mod A et Mod B
	if (ticket.ProposerModID == modID || ticket.ReviewerModID == modID) && modGrade != variables.UserGradeAdmin {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "L'arbitre du vote final doit être un modérateur tiers indépendant.", nil)
	}

	// Vérification de la qualification Super-Modérateur (T_mod > 0.90)
	modStats, errStats := cache_service.GetOrInitModeratorStats(ctx, modID, modGrade)
	if errStats != nil {
		// Error already wrapped by cache_service.GetOrInitModeratorStats; propagate it without wrapping again.
		return nil, errStats
	}
	if modStats.ModeratorTrustScore <= variables.SuperModeratorTrustThreshold && modGrade != variables.UserGradeAdmin {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Seul un Super-Modérateur (fiabilité > 0.90) ou un Administrateur peut voter l'arbitrage final.", nil)
	}

	nowMs := domain.NowMillis()
	if errRem := cache_service.RemoveTicketFromModerationQueue(ctx, variables.ModerationQueueFinalVote, input.ReportID); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Int64("report_id", input.ReportID).Msg("Échec du retrait du ticket de la file de vote final")
	}
	if errRem := cache_service.RemoveTicketFromModerationQueue(ctx, variables.ModerationQueueAdmin, input.ReportID); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Int64("report_id", input.ReportID).Msg("Échec du retrait du ticket de la file Administrateur")
	}

	ticket.FinalVoterModID = modID
	ticket.State = variables.ReportStateClosed
	ticket.ResolutionOutcome = input.Decision
	ticket.UpdatedAt = nowMs

	if input.Decision == "confirm_blame" {
		targetStats, errTargetStats := cache_service.GetOrInitModeratorStats(ctx, ticket.TargetOwnerID, 0)
		if errTargetStats != nil {
			// Error already wrapped by cache_service.GetOrInitModeratorStats; propagate it without wrapping again.
			return nil, errTargetStats
		}
		targetStats.BlameHistory = append(targetStats.BlameHistory, moderation_models.BlameRecord{
			ReportID:        ticket.ReportID,
			TargetType:      ticket.TargetType,
			TargetID:        ticket.TargetID,
			ProposerModID:   ticket.ProposerModID,
			ValidatorModID:  ticket.ReviewerModID,
			FinalVoterModID: modID,
			Motivation:      ticket.BlameMotivation,
			CreatedAt:       nowMs,
		})
		targetStats.BlameCount++
		targetStats.UpdatedAt = nowMs
		if errSaveStats := cache_service.SaveModeratorStats(ctx, targetStats); errSaveStats != nil {
			// Error already wrapped by cache_service.SaveModeratorStats; propagate it without wrapping again.
			return nil, errSaveStats
		}

		applyContentSoftDelete(ctx, ticket.TargetType, ticket.TargetID)
		if errTrust := PublishTrustScoreEvent(ctx, ticket.TargetOwnerID, variables.TrustTriggerMinorInfraction, ticket.TargetID, "Blâme confirmé par arbitrage final"); errTrust != nil {
			numan_log.Warn(ctx).Err(errTrust).Int64("report_id", ticket.ReportID).Int64("target_owner_id", ticket.TargetOwnerID).Msg("Échec de publication de l'événement TrustScore après arbitrage final")
		}

		if targetStats.BlameCount == variables.BlameQuotaForAudit {
			triggerThreeBlameSystemAudit(ctx, ticket.TargetOwnerID, targetStats.BlameHistory)
		}
		if errArch := postgres.FuncArchiveClosedReport(ctx, ticket.ReportID, variables.ReportStateClosed, fmt.Sprintf("Blâme confirmé lors du vote final : %s", input.Rationale)); errArch != nil {
			numan_log.Warn(ctx).Err(errArch).Int64("report_id", ticket.ReportID).Msg("Échec d'archivage PostgreSQL L3 du ticket confirmé lors du vote final")
		}
	} else {
		// Rejet du blâme : clôture sans pénalité sur la cible
		if errArch := postgres.FuncArchiveClosedReport(ctx, ticket.ReportID, variables.ReportStateClosed, fmt.Sprintf("Blâme rejeté lors du vote final : %s", input.Rationale)); errArch != nil {
			numan_log.Warn(ctx).Err(errArch).Int64("report_id", ticket.ReportID).Msg("Échec d'archivage PostgreSQL L3 du ticket rejeté lors du vote final")
		}
	}

	if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
		// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
		return nil, errSave
	}

	view := ToPublicTicketView(ticket, false)
	return &view, nil
}

// EscalateTicketService escalade un ticket InProgress vers la file Administrateur pour hard ban ou clarification CGU.
func EscalateTicketService(ctx context.Context, modID int64, modGrade int, input moderation_models.EscalateTicketInput) (*moderation_models.ModerationTicketPublicView, error) {
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.EscalateTicketInput.Validate; propagate it without wrapping again.
		return nil, errVal
	}
	ticket, err := cache_service.GetModerationTicket(ctx, input.ReportID)
	if err != nil {
		// Error already wrapped by cache_service.GetModerationTicket; propagate it without wrapping again.
		return nil, err
	}
	if ticket.State != variables.ReportStateInProgress {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le ticket doit être en cours de traitement pour être escaladé.", nil)
	}
	if ticket.ClaimedByModID != modID && modGrade != variables.UserGradeAdmin {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous n'êtes pas le modérateur assigné à ce ticket.", nil)
	}

	nowMs := domain.NowMillis()

	if errRel := cache_service.ReleaseTicketLock(ctx, input.ReportID); errRel != nil {
		numan_log.Warn(ctx).Err(errRel).Int64("report_id", input.ReportID).Msg("Échec de libération du verrou lors de l'escalade du ticket")
	}

	ticket.State = variables.ReportStateEscalated
	ticket.EscalationType = input.EscalationType
	ticket.EscalationReason = pkg.CleanStr(input.Reason)
	ticket.CGUFeedbackNote = pkg.CleanStr(input.CGUFeedbackNote)
	ticket.LockExpiresAtMs = 0
	ticket.UpdatedAt = nowMs

	if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
		// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
		return nil, errSave
	}

	if errIdx := cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueAdmin, ticket.ReportID, ticket.PriorityScore); errIdx != nil {
		numan_log.Warn(ctx).Err(errIdx).Int64("report_id", ticket.ReportID).Msg("Échec d'indexation du ticket escaladé dans la file Administrateur")
	}

	numan_log.Warn(ctx).
		Entity("report", input.ReportID).
		Str("type", input.EscalationType).
		Msg("Ticket escaladé avec succès vers la file Administrateur.")

	view := ToPublicTicketView(ticket, true)
	return &view, nil
}

// CloseTicketService clôture un ticket, enregistre l'archivage en base froide et envoie le feedback réputationnel aux signaleurs.
func CloseTicketService(ctx context.Context, _ int64, isDismiss bool, rationale string, reportID int64) (*moderation_models.CloseTicketOutput, error) {
	closeInput := moderation_models.CloseTicketInput{
		ReportID:  reportID,
		IsDismiss: isDismiss,
		Rationale: rationale,
	}
	if errVal := closeInput.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.CloseTicketInput.Validate; propagate it without wrapping again.
		return nil, errVal
	}
	ticket, err := cache_service.GetModerationTicket(ctx, reportID)
	if err != nil {
		// Error already wrapped by cache_service.GetModerationTicket; propagate it without wrapping again.
		return nil, err
	}
	nowMs := domain.NowMillis()

	ticket.State = variables.ReportStateClosed
	ticket.ReviewerRationale = pkg.CleanStr(rationale)
	ticket.UpdatedAt = nowMs

	outcome := "confirmed"
	if isDismiss {
		outcome = "dismissed"
		ticket.ResolutionOutcome = outcome
		for _, repID := range ticket.ReporterIDs {
			if errTrust := PublishTrustScoreEvent(ctx, repID, variables.TrustTriggerAbusiveReport, ticket.TargetID, "Signalement rejeté comme infondé ou abusif"); errTrust != nil {
				numan_log.Warn(ctx).Err(errTrust).Int64("report_id", ticket.ReportID).Int64("reporter_id", repID).Msg("Échec de publication de l'événement TrustScore pour signalement abusif")
			}
		}
	} else {
		ticket.ResolutionOutcome = outcome
		for _, repID := range ticket.ReporterIDs {
			if errTrust := PublishTrustScoreEvent(ctx, repID, variables.TrustTriggerJustifiedReport, ticket.TargetID, "Signalement justifié confirmé par modérateur"); errTrust != nil {
				numan_log.Warn(ctx).Err(errTrust).Int64("report_id", ticket.ReportID).Int64("reporter_id", repID).Msg("Échec de publication de l'événement TrustScore pour signalement justifié")
			}
		}
	}

	if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
		// Error already wrapped by cache_service.SaveModerationTicket; propagate it without wrapping again.
		return nil, errSave
	}
	if errArch := postgres.FuncArchiveClosedReport(ctx, ticket.ReportID, variables.ReportStateClosed, rationale); errArch != nil {
		numan_log.Warn(ctx).Err(errArch).Int64("report_id", ticket.ReportID).Msg("Échec d'archivage PostgreSQL L3 lors de la clôture du ticket")
	}
	if errRem := cache_service.RemoveTicketFromAllModerationQueues(ctx, ticket.ReportID); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Int64("report_id", ticket.ReportID).Msg("Échec du retrait du ticket clôturé des files de modération")
	}
	if errRel := cache_service.ReleaseTicketLock(ctx, ticket.ReportID); errRel != nil {
		numan_log.Warn(ctx).Err(errRel).Int64("report_id", ticket.ReportID).Msg("Échec de libération du verrou lors de la clôture du ticket")
	}
	if errClear := cache_service.ClearTicketWaitingInfoExpiration(ctx, ticket.ReportID); errClear != nil {
		numan_log.Warn(ctx).Err(errClear).Int64("report_id", ticket.ReportID).Msg("Échec du nettoyage de l'expiration WaitingForInfo lors de la clôture du ticket")
	}

	return &moderation_models.CloseTicketOutput{
		ReportID:   ticket.ReportID,
		State:      variables.ReportStateClosed,
		Outcome:    outcome,
		ArchivedAt: nowMs,
	}, nil
}

// triggerThreeBlameSystemAudit génère un Super-Report Système escaladé en file Administrateur lors du 3ème blâme.
func triggerThreeBlameSystemAudit(ctx context.Context, targetUserID int64, history []moderation_models.BlameRecord) {
	nowMs := domain.NowMillis()
	superReportID := pkg.GenerateID()

	superReport := &moderation_models.ModerationTicketRecord{
		ReportID:          superReportID,
		TargetType:        variables.ReportTargetUser,
		TargetID:          targetUserID,
		TargetOwnerID:     targetUserID,
		Category:          variables.ReportCatOther,
		ReportOrigin:      variables.ReportOriginSystem,
		State:             variables.ReportStateEscalated,
		Reason:            "Quota de 3 blâmes consécutifs atteint (Audit Administrateur requis)",
		StaticBaseScore:   100.0,
		PriorityScore:     100.0,
		EscalationType:    "blame_quota_audit",
		AuditBlameRecords: history,
		CreatedAt:         nowMs,
		UpdatedAt:         nowMs,
	}
	reportPayload := report_models.ReportPayload{
		ID:                superReportID,
		ReporterID:        0,
		ReportOrigin:      variables.ReportOriginSystem,
		ReportOriginLabel: variables.ReportOriginLabelSystem,
		TargetType:        variables.ReportTargetUser,
		TargetIDs:         []int64{targetUserID},
		TargetOwnerID:     targetUserID,
		Category:          variables.ReportCatOther,
		Reason:            superReport.Reason,
		State:             variables.ReportStateEscalated,
		Importance:        100.0,
		CreatedAt:         nowMs,
		UpdatedAt:         nowMs,
	}
	if errVal := superReport.Validate(); errVal != nil {
		numan_log.Error(ctx).Err(errVal).Int64("target_user_id", targetUserID).Msg("Super-Report d'audit invalide.")
		return
	}
	if errVal := reportPayload.Validate(); errVal != nil {
		numan_log.Error(ctx).Err(errVal).Int64("target_user_id", targetUserID).Msg("Payload du Super-Report d'audit invalide.")
		return
	}

	if errSave := cache_service.SaveModerationTicket(ctx, superReport); errSave != nil {
		numan_log.Warn(ctx).Err(errSave).Int64("super_report_id", superReportID).Msg("Échec de sauvegarde L1 du Super-Report d'audit")
	}
	if errIdx := cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueAdmin, superReportID, superReport.PriorityScore); errIdx != nil {
		numan_log.Warn(ctx).Err(errIdx).Int64("super_report_id", superReportID).Msg("Échec d'indexation L1 du Super-Report d'audit en file Administrateur")
	}
	if errQ := redis.EnqueueDB(ctx, superReportID, 0, redis.EntityReport, redis.ActionCreate, reportPayload, redis.TargetPostgres); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Int64("super_report_id", superReportID).Msg("Échec du Write-Behind lors de la génération du Super-Report d'audit")
	}

	numan_log.Warn(ctx).
		Int64("super_report_id", superReportID).
		Int64("target_user_id", targetUserID).
		Msg("ALERTE SYSTÈME : Quota de 3 blâmes atteint. Super-Report d'audit Administrateur généré.")
}

func applyContentSoftDelete(ctx context.Context, targetType int, targetID int64) {
	if targetType == variables.ReportTargetPost {
		post, err := object_cache_service.GetPostFromObjectCache(ctx, targetID)
		if err != nil {
			if !numan_error.Is(err, redis.ErrNotFound) {
				numan_log.Warn(ctx).Err(err).Int64("post_id", targetID).Msg("Échec de lecture L1 du post lors du soft-delete de modération")
			}
			return
		}
		post.Visibility = variables.PostVisibilitySoftDeleted
		if errSet := object_cache_service.SetPostInObjectCache(ctx, post); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Int64("post_id", targetID).Msg("Échec de mise à jour L1 du post lors du soft-delete de modération")
		}
	}
}
