package admin_service

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/anti_ban_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	json "github.com/goccy/go-json"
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
	if input.Decision == "validate" {
		return resolveAdminAuditValidate(ctx, ticket, input, nowMs)
	}
	return resolveAdminAuditRevoke(ctx, ticket, input, nowMs)
}

func resolveAdminAuditValidate(
	ctx context.Context,
	ticket *moderation_models.ModerationTicketRecord,
	input admin_models.ResolveAdminAuditInput,
	nowMs int64,
) (admin_models.ResolveAdminAuditOutput, error) {
	const cguFeedback = "Sanction validée par l'Administration suite à 3 infractions répétées."
	reason := "Confirmation de l'audit des 3 blâmes : " + input.Rationale
	hardBanInput := admin_models.AdminHardBanInput{
		TargetUserID:    ticket.TargetOwnerID,
		ReportID:        ticket.ReportID,
		Reason:          reason,
		CGUFeedbackNote: cguFeedback,
	}
	if errVal := hardBanInput.Validate(); errVal != nil {
		return admin_models.ResolveAdminAuditOutput{}, errVal
	}

	// Déduplication sans map pour les cas usuels (<= 8 modérateurs)
	var modIDsArr [8]int64
	modIDs := modIDsArr[:0]
	for _, b := range ticket.AuditBlameRecords {
		if b.ProposerModID > 0 {
			modIDs = appendUniqueInt64(modIDs, b.ProposerModID)
		}
		if b.ValidatorModID > 0 {
			modIDs = appendUniqueInt64(modIDs, b.ValidatorModID)
		}
	}

	if len(modIDs) > 0 && redis.ModeratorStats == nil {
		return admin_models.ResolveAdminAuditOutput{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Cache ModeratorStats non initialisé",
			numan_error.New("ModeratorStats nil"),
		)
	}

	targetUserID := ticket.TargetOwnerID
	steganoMember := strconv.FormatInt(targetUserID, 10)

	// Phase 2 : chargement parallèle des sessions PostgreSQL (L3) et du prefetch Redis Core L1 unique.
	var (
		sessions []auth_models.SessionsPayload
		errSess  error
		sessWG   sync.WaitGroup
	)
	sessWG.Add(1)
	go func() {
		defer sessWG.Done()
		sessions, errSess = postgres.FuncLoadAllUserSessions(ctx, targetUserID)
	}()

	prefetch := redis.PrefetchAuditCoreL1(ctx, targetUserID, targetUserID > 0, modIDs)
	if prefetch.ModStatsErr != nil {
		sessWG.Wait()
		return admin_models.ResolveAdminAuditOutput{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire les statistiques de gouvernance.",
			prefetch.ModStatsErr,
		)
	}

	var (
		targetLite      lite_models.UserLiteRequest
		targetLiteFound bool
		targetAuth      auth_models.UserPayload
		targetAuthFound bool
	)
	if prefetch.TargetLiteFound {
		if errUn := redis.UnmarshalMsgPackString(prefetch.TargetLiteRaw, &targetLite); errUn == nil && targetLite.ID > 0 {
			targetLiteFound = true
		}
	}
	if prefetch.TargetAuthFound {
		if errUn := redis.UnmarshalMsgPackString(prefetch.TargetAuthRaw, &targetAuth); errUn == nil && targetAuth.ID > 0 {
			targetAuthFound = true
		}
	}

	modStats := make([]*moderation_models.ModeratorStatsRecord, len(modIDs))
	var missingModIdxArr [8]int
	missingModIndices := missingModIdxArr[:0]
	for i, mID := range modIDs {
		if prefetch.ModStatsFound[i] {
			var st moderation_models.ModeratorStatsRecord
			if errUn := redis.UnmarshalMsgPackString(prefetch.ModStatsRaw[i], &st); errUn == nil && st.UserID == mID {
				modStats[i] = &st
				continue
			}
		}
		missingModIndices = append(missingModIndices, i)
	}

	// Préparation du payload TrustScore (CPU uniquement) et du ticket clôturé
	trustPayloadBytes, errTrustBuild := buildTrustScoreEventBytes(targetUserID, variables.TrustTriggerMajorInfraction, targetUserID, reason)
	if errTrustBuild != nil {
		numan_log.Warn(ctx).Err(errTrustBuild).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("hard_ban_trust_event_publish_failed")
	}

	ticket.CGUFeedbackNote = cguFeedback
	ticket.ResolutionOutcome = "blames_validated_fatal_ban"
	ticket.State = variables.ReportStateClosed
	ticket.ReviewerRationale = pkg.CleanStr(input.Rationale)
	ticket.UpdatedAt = nowMs

	out := admin_models.ResolveAdminAuditOutput{
		TargetBanned:   true,
		RewardedModIDs: make([]int64, len(modIDs)),
	}
	copy(out.RewardedModIDs, modIDs)

	// ── VOIE RAPIDE B : ModStats déjà en L1, mais profil cible absent de L1 UsersAuth ──
	// Permet de lancer la cascade L2->L3 du profil cible + FuncRegisterSteganoBan en parallèle
	// du pipeline Redis (ModStats + Ticket + Queue + SteganoBanlist + TrustScore) -> FuncArchiveClosedReport.
	if len(missingModIndices) == 0 && !targetAuthFound {
		modWrites := applyValidateModRewards(modStats, nowMs)

		var targetWG sync.WaitGroup
		targetWG.Add(1)
		go func() {
			defer targetWG.Done()
			var resolvedAuth auth_models.UserPayload
			if targetUserID > 0 {
				if found := cache_service.GetUsersAuthBatchSkipL1(ctx, []int64{targetUserID}, false); found != nil {
					resolvedAuth = found[targetUserID]
				}
			}

			var (
				hydratedLite  lite_models.UserLiteRequest
				hasLiteWrite  bool
				lexMember     string
				langKey       int
				langUID       int64
				userAuthWrite []redis.AuditObjectWrite
			)
			if resolvedAuth.ID > 0 {
				userAuthWrite = []redis.AuditObjectWrite{{ID: resolvedAuth.ID, Data: resolvedAuth}}
				if targetLiteFound {
					targetLite.TrustScore = variables.TrustScoreHardBan
					hydratedLite = targetLite
					hasLiteWrite = true
				} else {
					settingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, targetUserID)
					if errSettings != nil {
						numan_log.Warn(ctx).Err(errSettings).TargetUserID(targetUserID).Msg("user_lite_settings_load_failed")
					}
					hydratedLite, lexMember, langKey, langUID = buildHardBanUserLite(resolvedAuth, settingsPayload)
					hasLiteWrite = true
				}
			} else if targetLiteFound {
				targetLite.TrustScore = variables.TrustScoreHardBan
				hydratedLite = targetLite
				hasLiteWrite = true
			}

			sessWG.Wait()
			if errSess != nil {
				numan_log.Warn(ctx).Err(errSess).Dep(numan_log.DepPostgres).TargetUserID(targetUserID).Msg("hard_ban_sessions_load_failed")
				sessions = nil
			}

			antiPlan := anti_ban_service.PrepareAntiEvasionEnforcement(
				targetUserID, resolvedAuth, steganoMember, reason, ticket.ReportID, sessions,
			)
			sessionBlacklists, sessionEnqueues := buildSessionRevocationOps(targetUserID, steganoMember, sessions)

			targetOps := redis.AuditCoreCommitOps{
				UserLexMember:     lexMember,
				UserLangKey:       langKey,
				UserLangUID:       langUID,
				UserAuthWrites:    userAuthWrite,
				SessionBlacklists: sessionBlacklists,
				EnqueueItems:      sessionEnqueues,
				BanSetAdds:        antiPlan.BanSetAdds,
				RecentSubnets:     antiPlan.RecentSubnets,
			}
			if hasLiteWrite {
				targetOps.UserLiteWrites = []redis.AuditObjectWrite{{ID: targetUserID, Data: hydratedLite}}
			}

			hasTargetRedisOps := hasLiteWrite || len(userAuthWrite) > 0 || len(sessionBlacklists) > 0 ||
				len(sessionEnqueues) > 0 || len(antiPlan.BanSetAdds) > 0 || len(antiPlan.RecentSubnets) > 0 ||
				lexMember != "" || langUID > 0

			if hasTargetRedisOps {
				var l3WG sync.WaitGroup
				l3WG.Add(1)
				go func() {
					defer l3WG.Done()
					anti_ban_service.PersistAntiEvasionL3AndAttestation(ctx, &antiPlan)
				}()
				tRes := redis.CommitAuditCorePipeline(ctx, targetOps)
				logTargetCommitWarnings(ctx, targetUserID, tRes)
				l3WG.Wait()
			} else {
				anti_ban_service.PersistAntiEvasionL3AndAttestation(ctx, &antiPlan)
			}
		}()

		mainOps := redis.AuditCoreCommitOps{
			RemoveQueueName:     variables.ModerationQueueAdmin,
			RemoveQueueReportID: ticket.ReportID,
			SteganoBanUserID:    targetUserID,
			TrustScoreQueueKey:  variables.WorkerQueueTrustScore,
			TrustScorePayload:   trustPayloadBytes,
			ModStatsWrites:      modWrites,
			TicketReportID:      ticket.ReportID,
			TicketData:          ticket,
		}
		commitRes := redis.CommitAuditCorePipeline(ctx, mainOps)
		logMainCommitWarnings(ctx, targetUserID, ticket.ReportID, commitRes)

		if errCommit := checkCriticalAuditCommitErrors(commitRes); errCommit != nil {
			targetWG.Wait()
			return admin_models.ResolveAdminAuditOutput{}, errCommit
		}

		archiveClosedAuditReport(ctx, ticket.ReportID, ticket.ResolutionOutcome)
		targetWG.Wait()

		numan_log.Info(ctx).
			TargetUserID(targetUserID).
			ReportID(ticket.ReportID).
			Msg("admin_hard_ban_executed")
		out.Ticket = ToPublicTicketView(ticket, true)
		return out, nil
	}

	// ── VOIE A / C : Résolution groupée des éventuels ModeratorStats manquants + profil cible ──
	var userAuthHydrateWrites []redis.AuditObjectWrite
	if len(missingModIndices) > 0 {
		missingModIDs := make([]int64, len(missingModIndices))
		for k, idx := range missingModIndices {
			missingModIDs[k] = modIDs[idx]
		}
		fallbackL1 := redis.PrefetchUsersLiteAndAuthL1(ctx, missingModIDs)

		var batchLookupArr [10]int64
		batchLookupIDs := batchLookupArr[:0]
		if !targetAuthFound && targetUserID > 0 {
			batchLookupIDs = appendUniqueInt64(batchLookupIDs, targetUserID)
		}

		var unresolvedModPosArr [8]int
		unresolvedModPos := unresolvedModPosArr[:0]
		for k, idx := range missingModIndices {
			mID := modIDs[idx]
			if fallbackL1.LiteFound[k] {
				var uLite lite_models.UserLiteRequest
				if errUn := redis.UnmarshalMsgPackString(fallbackL1.LiteRaw[k], &uLite); errUn == nil && uLite.ID > 0 {
					modStats[idx] = initModStatsFromLite(mID, variables.UserGradeModerator, uLite, nowMs)
					continue
				}
			}
			if fallbackL1.AuthFound[k] {
				var uAuth auth_models.UserPayload
				if errUn := redis.UnmarshalMsgPackString(fallbackL1.AuthRaw[k], &uAuth); errUn == nil && uAuth.ID > 0 {
					modStats[idx] = initModStatsFromAuth(mID, variables.UserGradeModerator, uAuth, nowMs)
					continue
				}
			}
			batchLookupIDs = appendUniqueInt64(batchLookupIDs, mID)
			unresolvedModPos = append(unresolvedModPos, idx)
		}

		var foundUsers map[int64]auth_models.UserPayload
		if len(batchLookupIDs) > 0 {
			foundUsers = cache_service.GetUsersAuthBatchSkipL1(ctx, batchLookupIDs, false)
			if len(foundUsers) > 0 {
				userAuthHydrateWrites = make([]redis.AuditObjectWrite, 0, len(foundUsers))
				for uid, u := range foundUsers {
					userAuthHydrateWrites = append(userAuthHydrateWrites, redis.AuditObjectWrite{ID: uid, Data: u})
				}
			}
		}

		if !targetAuthFound && foundUsers != nil {
			if u, ok := foundUsers[targetUserID]; ok && u.ID > 0 {
				targetAuth = u
				targetAuthFound = true
			}
		}

		for _, idx := range unresolvedModPos {
			mID := modIDs[idx]
			if foundUsers != nil {
				if u, ok := foundUsers[mID]; ok && u.ID > 0 {
					modStats[idx] = initModStatsFromAuth(mID, variables.UserGradeModerator, u, nowMs)
					continue
				}
			}
			modStats[idx] = &moderation_models.ModeratorStatsRecord{
				UserID:              mID,
				ModeratorTrustScore: variables.ModTrustInitial,
				Grade:               variables.UserGradeModerator,
				UpdatedAt:           nowMs,
			}
		}
	}

	modWrites := applyValidateModRewards(modStats, nowMs)

	// Si UsersLite(target) était absent de L1 mais le compte existe, charger UserSettings + écrire UsersLite en parallèle
	// de la persistance L3 anti-évasion et du commit principal Redis/PG.
	var (
		bgWG            sync.WaitGroup
		inlineLiteWrite []redis.AuditObjectWrite
	)
	if targetLiteFound {
		targetLite.TrustScore = variables.TrustScoreHardBan
		inlineLiteWrite = []redis.AuditObjectWrite{{ID: targetUserID, Data: targetLite}}
	}
	// NL-10 : Ne pas réhydrater UsersSettings/UsersLex/UsersLang ni UsersAuth pour un utilisateur hard-banni.
	userAuthHydrateWrites = nil

	sessWG.Wait()
	if errSess != nil {
		numan_log.Warn(ctx).Err(errSess).Dep(numan_log.DepPostgres).TargetUserID(targetUserID).Msg("hard_ban_sessions_load_failed")
		sessions = nil
	}

	// NL-10 : Application & confirmation effective du blocage (pending -> purge sessions L1/L2/L3 + kick WS -> blocked vérifié).
	blockStatus, errBlock := enforceConfirmedHardBanBlock(ctx, targetUserID, sessions)
	if errBlock != nil {
		bgWG.Wait()
		return admin_models.ResolveAdminAuditOutput{
			TargetBanned: false,
			BlockStatus:  blockStatus,
		}, errBlock
	}

	antiPlan := anti_ban_service.PrepareAntiEvasionEnforcement(
		targetUserID, targetAuth, steganoMember, reason, ticket.ReportID, sessions,
	)
	sessionBlacklists, sessionEnqueues := buildSessionRevocationOps(targetUserID, steganoMember, sessions)

	// Phase 3 : Persistance L3 anti-évasion synchrone (NL-10 : obligatoire avant HTTP 200)
	anti_ban_service.PersistAntiEvasionL3AndAttestation(ctx, &antiPlan)

	ops := redis.AuditCoreCommitOps{
		RemoveQueueName:     variables.ModerationQueueAdmin,
		RemoveQueueReportID: ticket.ReportID,
		UserLiteWrites:      inlineLiteWrite,
		UserAuthWrites:      userAuthHydrateWrites,
		SessionBlacklists:   sessionBlacklists,
		EnqueueItems:        sessionEnqueues,
		SteganoBanUserID:    targetUserID,
		BanSetAdds:          antiPlan.BanSetAdds,
		RecentSubnets:       antiPlan.RecentSubnets,
		TrustScoreQueueKey:  variables.WorkerQueueTrustScore,
		TrustScorePayload:   trustPayloadBytes,
		ModStatsWrites:      modWrites,
		TicketReportID:      ticket.ReportID,
		TicketData:          ticket,
	}
	commitRes := redis.CommitAuditCorePipeline(ctx, ops)
	logMainCommitWarnings(ctx, targetUserID, ticket.ReportID, commitRes)
	logTargetCommitWarnings(ctx, targetUserID, commitRes)

	if errCommit := checkCriticalAuditCommitErrors(commitRes); errCommit != nil {
		bgWG.Wait()
		return admin_models.ResolveAdminAuditOutput{
			TargetBanned: false,
			BlockStatus:  cache_service.UserBlockStateFailed,
		}, errCommit
	}

	if errArch := archiveClosedAuditReportStrict(ctx, ticket.ReportID, ticket.ResolutionOutcome); errArch != nil {
		bgWG.Wait()
		return admin_models.ResolveAdminAuditOutput{
			TargetBanned: false,
			BlockStatus:  cache_service.UserBlockStateFailed,
		}, errArch
	}
	bgWG.Wait()

	numan_log.Info(ctx).
		TargetUserID(targetUserID).
		ReportID(ticket.ReportID).
		Str("block_status", blockStatus).
		Msg("admin_hard_ban_executed")

	out.BlockStatus = blockStatus
	out.Ticket = ToPublicTicketView(ticket, true)
	return out, nil
}

func resolveAdminAuditRevoke(
	ctx context.Context,
	ticket *moderation_models.ModerationTicketRecord,
	input admin_models.ResolveAdminAuditInput,
	nowMs int64,
) (admin_models.ResolveAdminAuditOutput, error) {
	revokedSet := make(map[int64]bool, len(input.RevokedBlameReportIDs)+len(ticket.AuditBlameRecords))
	if len(input.RevokedBlameReportIDs) > 0 {
		for _, id := range input.RevokedBlameReportIDs {
			revokedSet[id] = true
		}
	} else {
		for _, b := range ticket.AuditBlameRecords {
			revokedSet[b.ReportID] = true
		}
	}

	retainedBlames := make([]moderation_models.BlameRecord, 0, len(ticket.AuditBlameRecords))
	var modIDsArr [8]int64
	modIDsToPenalize := modIDsArr[:0]

	for _, b := range ticket.AuditBlameRecords {
		if revokedSet[b.ReportID] {
			if b.ProposerModID > 0 {
				modIDsToPenalize = appendUniqueInt64(modIDsToPenalize, b.ProposerModID)
			}
			if b.ValidatorModID > 0 {
				modIDsToPenalize = appendUniqueInt64(modIDsToPenalize, b.ValidatorModID)
			}
		} else {
			retainedBlames = append(retainedBlames, b)
		}
	}

	if redis.ModeratorStats == nil {
		return admin_models.ResolveAdminAuditOutput{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Cache ModeratorStats non initialisé",
			numan_error.New("ModeratorStats nil"),
		)
	}

	// Prefetch groupé de ModeratorStats pour la cible + tous les modérateurs pénalisés (1 RTT)
	var allStatsIDsArr [10]int64
	allStatsIDs := allStatsIDsArr[:0]
	allStatsIDs = append(allStatsIDs, ticket.TargetOwnerID)
	for _, mID := range modIDsToPenalize {
		allStatsIDs = appendUniqueInt64(allStatsIDs, mID)
	}

	prefetch := redis.PrefetchAuditCoreL1(ctx, 0, false, allStatsIDs)
	if prefetch.ModStatsErr != nil {
		return admin_models.ResolveAdminAuditOutput{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire les statistiques de gouvernance.",
			prefetch.ModStatsErr,
		)
	}

	statsByID := make(map[int64]*moderation_models.ModeratorStatsRecord, len(allStatsIDs))
	var missingStatsIDsArr [10]int64
	missingStatsIDs := missingStatsIDsArr[:0]
	for i, uid := range allStatsIDs {
		if prefetch.ModStatsFound[i] {
			var st moderation_models.ModeratorStatsRecord
			if errUn := redis.UnmarshalMsgPackString(prefetch.ModStatsRaw[i], &st); errUn == nil && st.UserID == uid {
				statsByID[uid] = &st
				continue
			}
		}
		missingStatsIDs = append(missingStatsIDs, uid)
	}

	var (
		userAuthHydrateWrites []redis.AuditObjectWrite
		prefetchedModLites    map[int64]lite_models.UserLiteRequest
	)
	if len(missingStatsIDs) > 0 {
		fallbackL1 := redis.PrefetchUsersLiteAndAuthL1(ctx, missingStatsIDs)
		var batchLookupArr [10]int64
		batchLookupIDs := batchLookupArr[:0]
		var unresolvedIDsArr [10]int64
		unresolvedIDs := unresolvedIDsArr[:0]

		for k, uid := range missingStatsIDs {
			defGrade := variables.UserGradeModerator
			if uid == ticket.TargetOwnerID {
				defGrade = 0
			}
			if fallbackL1.LiteFound[k] {
				var uLite lite_models.UserLiteRequest
				if errUn := redis.UnmarshalMsgPackString(fallbackL1.LiteRaw[k], &uLite); errUn == nil && uLite.ID > 0 {
					statsByID[uid] = initModStatsFromLite(uid, defGrade, uLite, nowMs)
					if prefetchedModLites == nil {
						prefetchedModLites = make(map[int64]lite_models.UserLiteRequest, len(missingStatsIDs))
					}
					prefetchedModLites[uid] = uLite
					continue
				}
			}
			if fallbackL1.AuthFound[k] {
				var uAuth auth_models.UserPayload
				if errUn := redis.UnmarshalMsgPackString(fallbackL1.AuthRaw[k], &uAuth); errUn == nil && uAuth.ID > 0 {
					statsByID[uid] = initModStatsFromAuth(uid, defGrade, uAuth, nowMs)
					continue
				}
			}
			batchLookupIDs = appendUniqueInt64(batchLookupIDs, uid)
			unresolvedIDs = append(unresolvedIDs, uid)
		}

		var foundUsers map[int64]auth_models.UserPayload
		if len(batchLookupIDs) > 0 {
			foundUsers = cache_service.GetUsersAuthBatchSkipL1(ctx, batchLookupIDs, false)
			if len(foundUsers) > 0 {
				userAuthHydrateWrites = make([]redis.AuditObjectWrite, 0, len(foundUsers))
				for uid, u := range foundUsers {
					userAuthHydrateWrites = append(userAuthHydrateWrites, redis.AuditObjectWrite{ID: uid, Data: u})
				}
			}
		}

		for _, uid := range unresolvedIDs {
			defGrade := variables.UserGradeModerator
			if uid == ticket.TargetOwnerID {
				defGrade = 0
			}
			if foundUsers != nil {
				if u, ok := foundUsers[uid]; ok && u.ID > 0 {
					statsByID[uid] = initModStatsFromAuth(uid, defGrade, u, nowMs)
					continue
				}
			}
			statsByID[uid] = &moderation_models.ModeratorStatsRecord{
				UserID:              uid,
				ModeratorTrustScore: variables.ModTrustInitial,
				Grade:               defGrade,
				UpdatedAt:           nowMs,
			}
		}
	}

	targetStats := statsByID[ticket.TargetOwnerID]
	targetStats.BlameHistory = retainedBlames
	targetStats.BlameCount = len(retainedBlames)
	targetStats.UpdatedAt = nowMs

	var trustPayloadBytes []byte
	if len(revokedSet) > 0 && ticket.TargetOwnerID > 0 {
		var errTrustBuild error
		trustPayloadBytes, errTrustBuild = buildTrustScoreEventBytes(
			ticket.TargetOwnerID,
			variables.TrustTriggerSuccessfulAppeal,
			ticket.TargetID,
			"Contestation gagnée : révocation de blâme injustifié par l'Administration",
		)
		if errTrustBuild != nil {
			numan_log.Warn(ctx).Err(errTrustBuild).Dep(numan_log.DepRedis).TargetUserID(ticket.TargetOwnerID).ReportID(ticket.ReportID).Msg("admin_audit_trust_event_publish_failed")
		}
	}

	out := admin_models.ResolveAdminAuditOutput{
		PenalizedModIDs: make([]int64, 0, len(modIDsToPenalize)),
	}
	var (
		demotedLiteWrites   []redis.AuditObjectWrite
		invalidateUserAuths []int64
		demoteEnqueueItems  []redis.EnqueueItem
	)

	for _, mID := range modIDsToPenalize {
		st := statsByID[mID]
		st.ModeratorTrustScore = clampTrustUnit(st.ModeratorTrustScore - variables.ModTrustFalseBlamePenalty)
		st.UpdatedAt = nowMs
		out.PenalizedModIDs = append(out.PenalizedModIDs, mID)

		if st.ModeratorTrustScore < variables.ModTrustRevocationThreshold {
			st.Grade = variables.UserGradeUser
			out.DemotedModIDs = append(out.DemotedModIDs, mID)
			numan_log.Info(ctx).
				TargetUserID(mID).
				Float64("moderator_trust_score", st.ModeratorTrustScore).
				Msg("moderator_privileges_auto_revoked")

			if uLite, ok := prefetchedModLites[mID]; ok && uLite.ID > 0 {
				uLite.Grade = variables.UserGradeUser
				demotedLiteWrites = append(demotedLiteWrites, redis.AuditObjectWrite{ID: mID, Data: uLite})
			} else if uLite, errU := cache_service.GetUserLite(ctx, mID); errU == nil && uLite.ID > 0 {
				uLite.Grade = variables.UserGradeUser
				demotedLiteWrites = append(demotedLiteWrites, redis.AuditObjectWrite{ID: mID, Data: uLite})
			}

			invalidateUserAuths = append(invalidateUserAuths, mID)
			demoteEnqueueItems = append(demoteEnqueueItems, redis.EnqueueItem{
				ID:           mID,
				PartitionKey: mID,
				Entity:       redis.EntityUser,
				Action:       redis.ActionUpdate,
				Data: auth_models.UserPayload{
					ID:        mID,
					Grade:     variables.UserGradeUser,
					UpdatedAt: nowMs,
				},
				Target: redis.TargetAll,
			})
		}
	}

	modWrites := make([]redis.AuditObjectWrite, 0, len(allStatsIDs))
	for _, uid := range allStatsIDs {
		modWrites = append(modWrites, redis.AuditObjectWrite{ID: uid, Data: statsByID[uid]})
	}

	if len(retainedBlames) == 0 {
		ticket.ResolutionOutcome = "blames_revoked_pardon"
	} else {
		ticket.ResolutionOutcome = fmt.Sprintf("blames_partially_revoked_%d_retained", len(retainedBlames))
	}

	ticket.State = variables.ReportStateClosed
	ticket.ReviewerRationale = pkg.CleanStr(input.Rationale)
	ticket.UpdatedAt = nowMs

	ops := redis.AuditCoreCommitOps{
		RemoveQueueName:     variables.ModerationQueueAdmin,
		RemoveQueueReportID: ticket.ReportID,
		UserLiteWrites:      demotedLiteWrites,
		UserAuthWrites:      userAuthHydrateWrites,
		InvalidateUserAuths: invalidateUserAuths,
		EnqueueItems:        demoteEnqueueItems,
		TrustScoreQueueKey:  variables.WorkerQueueTrustScore,
		TrustScorePayload:   trustPayloadBytes,
		ModStatsWrites:      modWrites,
		TicketReportID:      ticket.ReportID,
		TicketData:          ticket,
	}
	commitRes := redis.CommitAuditCorePipeline(ctx, ops)
	if commitRes.QueueRemoveErr != nil {
		numan_log.Warn(ctx).Err(commitRes.QueueRemoveErr).Dep(numan_log.DepRedis).ReportID(ticket.ReportID).Msg("admin_audit_queue_remove_failed")
	}
	if commitRes.TrustScoreErr != nil {
		numan_log.Warn(ctx).Err(commitRes.TrustScoreErr).Dep(numan_log.DepRedis).TargetUserID(ticket.TargetOwnerID).ReportID(ticket.ReportID).Msg("admin_audit_trust_event_publish_failed")
	}
	if commitRes.UserLiteErr != nil {
		numan_log.Warn(ctx).Err(commitRes.UserLiteErr).Dep(numan_log.DepRedis).Msg("moderator_demotion_speed_cache_update_failed")
	}
	if commitRes.UserAuthInvalErr != nil {
		numan_log.Warn(ctx).Err(commitRes.UserAuthInvalErr).Dep(numan_log.DepRedis).Msg("moderator_demotion_user_auth_cache_invalidate_failed")
	}
	if commitRes.EnqueueErr != nil {
		numan_log.Error(ctx).Err(commitRes.EnqueueErr).Dep(numan_log.DepRedis).Action(numan_log.ActionUpdate).Msg("moderator_demotion_enqueue_failed")
	}

	if errCommit := checkCriticalAuditCommitErrors(commitRes); errCommit != nil {
		return admin_models.ResolveAdminAuditOutput{}, errCommit
	}

	archiveClosedAuditReport(ctx, ticket.ReportID, ticket.ResolutionOutcome)

	out.Ticket = ToPublicTicketView(ticket, true)
	return out, nil
}

func appendUniqueInt64(dst []int64, id int64) []int64 {
	for _, existing := range dst {
		if existing == id {
			return dst
		}
	}
	return append(dst, id)
}

func initModStatsFromLite(userID int64, defaultGrade int, userLite lite_models.UserLiteRequest, nowMs int64) *moderation_models.ModeratorStatsRecord {
	grade := defaultGrade
	modTrust := variables.ModTrustInitial
	blameCount := 0
	if userLite.Grade > 0 {
		grade = userLite.Grade
	}
	if userLite.ModeratorTrustScore > 0 {
		modTrust = userLite.ModeratorTrustScore
	}
	if userLite.BlameCount > 0 {
		blameCount = userLite.BlameCount
	}
	return &moderation_models.ModeratorStatsRecord{
		UserID:              userID,
		ModeratorTrustScore: modTrust,
		Grade:               grade,
		BlameCount:          blameCount,
		UpdatedAt:           nowMs,
	}
}

func initModStatsFromAuth(userID int64, defaultGrade int, u auth_models.UserPayload, nowMs int64) *moderation_models.ModeratorStatsRecord {
	grade := defaultGrade
	modTrust := variables.ModTrustInitial
	blameCount := 0
	if u.Grade > 0 {
		grade = u.Grade
	}
	if u.ModeratorTrustScore > 0 {
		modTrust = u.ModeratorTrustScore
	}
	if u.BlameCount > 0 {
		blameCount = u.BlameCount
	}
	return &moderation_models.ModeratorStatsRecord{
		UserID:              userID,
		ModeratorTrustScore: modTrust,
		Grade:               grade,
		BlameCount:          blameCount,
		UpdatedAt:           nowMs,
	}
}

func applyValidateModRewards(modStats []*moderation_models.ModeratorStatsRecord, nowMs int64) []redis.AuditObjectWrite {
	if len(modStats) == 0 {
		return nil
	}
	writes := make([]redis.AuditObjectWrite, len(modStats))
	for i, st := range modStats {
		st.ModeratorTrustScore = clampTrustUnit(st.ModeratorTrustScore + variables.ModTrustValidationBonus)
		st.UpdatedAt = nowMs
		writes[i] = redis.AuditObjectWrite{ID: st.UserID, Data: st}
	}
	return writes
}

func buildHardBanUserLite(
	userPayload auth_models.UserPayload,
	settingsPayload user_settings_models.UserSettingsPayload,
) (lite_models.UserLiteRequest, string, int, int64) {
	userBadges := userPayload.Badges
	if userBadges == nil {
		userBadges = lite_models.UserBadges{}
	}
	constructed := lite_models.UserLiteRequest{
		ID:                      userPayload.ID,
		Username:                userPayload.Username,
		FirstName:               userPayload.FirstName,
		LastName:                userPayload.LastName,
		ProfilePictureID:        userPayload.ProfilePictureID,
		Bio:                     userPayload.Bio,
		Grade:                   userPayload.Grade,
		TrustScore:              variables.TrustScoreHardBan,
		ModeratorTrustScore:     userPayload.ModeratorTrustScore,
		BlameCount:              userPayload.BlameCount,
		QuarantinePostsApproved: userPayload.QuarantinePostsApproved,
		Badges:                  userBadges,
		ConversationPermission:  settingsPayload.Privacy.ConversationPermission,
		AddGroupPermission:      settingsPayload.Privacy.AddGroupPermission,
		HideConnections:         settingsPayload.Privacy.HideConnections,
		ShowOnlineStatus:        settingsPayload.Privacy.ShowOnlineStatus,
		AllowTagging:            settingsPayload.Privacy.AllowTagging,
		AllowMentions:           settingsPayload.Privacy.AllowMentions,
	}
	lexMember := strings.ToLower(userPayload.Username) + ":" + strconv.FormatInt(userPayload.ID, 10)
	var langKey int
	var langUID int64
	if !userPayload.Banned && !userPayload.Desactivated && settingsPayload.DisplayAndContent.Language >= 0 {
		langKey = settingsPayload.DisplayAndContent.Language
		langUID = userPayload.ID
	}
	return constructed, lexMember, langKey, langUID
}

func buildSessionRevocationOps(
	targetUserID int64,
	targetIDStr string,
	sessions []auth_models.SessionsPayload,
) ([]redis.AuditSessionBlacklistWrite, []redis.EnqueueItem) {
	if len(sessions) == 0 {
		return nil, nil
	}
	blacklists := make([]redis.AuditSessionBlacklistWrite, 0, len(sessions))
	enqueues := make([]redis.EnqueueItem, 0, len(sessions))
	for _, sess := range sessions {
		blacklists = append(blacklists, redis.AuditSessionBlacklistWrite{
			Key: targetIDStr + ":" + sess.FirebaseInstallationID,
			TTL: 24 * time.Hour,
		})
		enqueues = append(enqueues, redis.EnqueueItem{
			ID:           sess.ID,
			PartitionKey: targetUserID,
			Entity:       redis.EntitySession,
			Action:       redis.ActionDelete,
			Data:         sess,
			Target:       redis.TargetAll,
		})
	}
	return blacklists, enqueues
}

func buildTrustScoreEventBytes(userID int64, eventType string, targetID int64, reason string) ([]byte, error) {
	if userID <= 0 {
		return nil, nil
	}
	evt := moderation_models.TrustScoreEventPayload{
		EventID:      pkg.GenerateID(),
		UserID:       userID,
		EventType:    eventType,
		TargetID:     targetID,
		Reason:       reason,
		OccurredAtMs: domain.NowMillis(),
	}
	if errVal := evt.Validate(); errVal != nil {
		return nil, errVal
	}
	payloadBytes, err := json.Marshal(evt)
	if err != nil {
		return nil, numan_error.NewInternal(err)
	}
	return payloadBytes, nil
}

func checkCriticalAuditCommitErrors(res redis.AuditCoreCommitResult) error {
	if res.ModStatsErr != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder les statistiques de gouvernance.",
			res.ModStatsErr,
		)
	}
	if res.TicketErr != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'enregistrer le ticket de modération en cache.",
			res.TicketErr,
		)
	}
	return nil
}

func archiveClosedAuditReport(ctx context.Context, reportID int64, resolutionOutcome string) {
	if errArch := postgres.FuncArchiveClosedReport(ctx, reportID, variables.ReportStateClosed, "Résolution Audit Administrateur : "+resolutionOutcome); errArch != nil {
		numan_log.Warn(ctx).Err(errArch).Dep(numan_log.DepPostgres).ReportID(reportID).Msg("admin_audit_ticket_archive_failed")
	}
}

func archiveClosedAuditReportStrict(ctx context.Context, reportID int64, resolutionOutcome string) error {
	if pgInfra.WriteDB() == nil {
		return nil
	}
	if errArch := postgres.FuncArchiveClosedReport(ctx, reportID, variables.ReportStateClosed, "Résolution Audit Administrateur : "+resolutionOutcome); errArch != nil {
		numan_log.Error(ctx).Err(errArch).Dep(numan_log.DepPostgres).ReportID(reportID).Msg("admin_audit_ticket_archive_failed")
		return errArch
	}
	return nil
}

func logMainCommitWarnings(ctx context.Context, targetUserID, reportID int64, res redis.AuditCoreCommitResult) {
	if res.QueueRemoveErr != nil {
		numan_log.Warn(ctx).Err(res.QueueRemoveErr).Dep(numan_log.DepRedis).ReportID(reportID).Msg("admin_audit_queue_remove_failed")
	}
	if res.SteganoBanErr != nil {
		numan_log.Warn(ctx).Err(res.SteganoBanErr).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("hard_ban_stegano_cache_register_failed")
	}
	if res.TrustScoreErr != nil {
		numan_log.Warn(ctx).Err(res.TrustScoreErr).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("hard_ban_trust_event_publish_failed")
	}
}

func logTargetCommitWarnings(ctx context.Context, targetUserID int64, res redis.AuditCoreCommitResult) {
	if res.UserLiteErr != nil {
		numan_log.Warn(ctx).Err(res.UserLiteErr).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("hard_ban_trust_score_cache_update_failed")
	}
	if res.UserLexErr != nil {
		numan_log.Warn(ctx).Err(res.UserLexErr).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("user_lex_index_update_failed")
	}
	if res.UserLangErr != nil {
		numan_log.Warn(ctx).Err(res.UserLangErr).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("user_lang_index_update_failed")
	}
	if res.UserAuthWriteErr != nil {
		numan_log.Warn(ctx).Err(res.UserAuthWriteErr).Dep(numan_log.DepRedis).Entity("user", targetUserID).Action(numan_log.ActionHydrate).Msg("user_auth_l1_hydrate_failed")
	}
	if res.SessionBlacklistErr != nil {
		numan_log.Warn(ctx).Err(res.SessionBlacklistErr).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("hard_ban_session_blacklist_set_failed")
	}
	if res.EnqueueErr != nil {
		numan_log.Error(ctx).Err(res.EnqueueErr).Dep(numan_log.DepRedis).Action(numan_log.ActionDelete).TargetUserID(targetUserID).Msg("hard_ban_session_revoke_enqueue_failed")
	}
	if res.BanSetErr != nil {
		numan_log.Warn(ctx).Err(res.BanSetErr).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("hard_ban_evasion_set_l1_failed")
	}
	if res.RecentSubnetErr != nil {
		numan_log.Warn(ctx).Err(res.RecentSubnetErr).Dep(numan_log.DepRedis).TargetUserID(targetUserID).Msg("hard_ban_recent_subnet_mark_failed")
	}
}
