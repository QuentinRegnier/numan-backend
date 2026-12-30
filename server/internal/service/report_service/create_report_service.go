package report_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/report_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : CRÉATION DE SIGNALEMENT & PONDÉRATION TRUST SCORE
// ############################################################################

// SubmitReport gère le signalement, calcule le Poids d'Impact (Score_signaleur - Score_cible),
// applique le Shadowban préventif si requis (Impact > 0.40 ou 3 signalements standards),
// et envoie le ticket aux workers pour persistance dans PostgreSQL.
func SubmitReport(ctx context.Context, callerID int64, input report_models.CreateReportInput) error {
	if callerID <= 0 {
		return numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification requise.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by report_models.CreateReportInput.Validate; propagate it without wrapping again.
		return err
	}
	currentTime := domain.NowTime()
	nTargets := len(input.TargetIDs)

	// ── VAGUE 1 (PARALLÈLE) : LECTURES INDÉPENDANTES CORE + OBJECT ──────────
	// Core   : 1 seul MGET pour UsersLite(callerID) + [UsersLite(targets) si ReportTargetUser] + ReportAggregators(targets)
	//          (+ fallback L1 UsersAuth -> L2 Mongo -> L3 PG pour callerID si miss L1)
	// Object : Posts L1 (GET ou MGET sans slab Vector 224D) OU FollowerCount (ReportTargetUser) OU Comment/Message
	var (
		reporterScore      = variables.TrustScoreInitial
		wave1Core          redis.ReportWave1CoreResult
		wave1CoreOK        bool
		metas              []targetMetadata
		economicValueScore float64
		pendingMediaIDs    []int64
		followerCounts     []int64
		wgWave1            sync.WaitGroup
	)

	isUserTarget := input.TargetType == variables.ReportTargetUser
	wgWave1.Add(2)

	// Goroutine Core : caller trust + aggregators (+ target users L1 si targetType == User)
	go func() {
		defer wgWave1.Done()
		wave1Core, wave1CoreOK = redis.ReadReportWave1Core(ctx, callerID, int64(input.TargetType), input.TargetIDs, isUserTarget)
		if wave1CoreOK && wave1Core.CallerFound {
			if u, ok := cache_service.DecodeUserTrustAndGradeRaw(wave1Core.CallerRaw, callerID); ok && u.TrustScore > 0 {
				reporterScore = u.TrustScore
			}
			return
		}
		var users []cache_service.UserTrustAndGrade
		var okFlags []bool
		if wave1CoreOK {
			users, okFlags = cache_service.GetUsersTrustAndGradeSkipL1Lite(ctx, []int64{callerID})
		} else {
			users, okFlags = cache_service.GetUsersTrustAndGradeSlice(ctx, []int64{callerID})
		}
		if len(okFlags) > 0 && okFlags[0] && users[0].TrustScore > 0 {
			reporterScore = users[0].TrustScore
		}
	}()

	// Goroutine Object : chargement des cibles (Posts / Users follower counts / Comments / Messages)
	go func() {
		defer wgWave1.Done()
		switch input.TargetType {
		case variables.ReportTargetPost:
			metas, economicValueScore, pendingMediaIDs = resolvePostMetadataWave1(ctx, input.TargetIDs)
		case variables.ReportTargetUser:
			followerCounts = make([]int64, nTargets)
			for i, id := range input.TargetIDs {
				followerCounts[i] = cache_service.GetFollowerCount(ctx, id)
			}
		default:
			metas, economicValueScore = resolveTargetMetadataBatch(ctx, input.TargetType, input.TargetIDs)
		}
	}()

	wgWave1.Wait()

	// Finalisation des métadonnées User à partir du MGET Core Wave 1 + FollowerCount
	if isUserTarget {
		metas = make([]targetMetadata, nTargets)
		var missedUserTargetIDs []int64
		var missedUserTargetIdx []int
		for i, id := range input.TargetIDs {
			m := targetMetadata{
				targetID:      id,
				ownerID:       id,
				economicValue: float64(followerCounts[i]) * variables.ReportScoreFollowerMultiplier,
			}
			if wave1CoreOK && i < len(wave1Core.TargetUsersFound) && wave1Core.TargetUsersFound[i] {
				if u, ok := cache_service.DecodeUserTrustAndGradeRaw(wave1Core.TargetUsersRaw[i], id); ok {
					applyUserGradeAndTrust(&m, u.Grade, u.TrustScore)
				} else {
					missedUserTargetIDs = append(missedUserTargetIDs, id)
					missedUserTargetIdx = append(missedUserTargetIdx, i)
				}
			} else {
				missedUserTargetIDs = append(missedUserTargetIDs, id)
				missedUserTargetIdx = append(missedUserTargetIdx, i)
			}
			metas[i] = m
		}
		if len(missedUserTargetIDs) > 0 {
			var users []cache_service.UserTrustAndGrade
			var okFlags []bool
			if wave1CoreOK {
				users, okFlags = cache_service.GetUsersTrustAndGradeSkipL1Lite(ctx, missedUserTargetIDs)
			} else {
				users, okFlags = cache_service.GetUsersTrustAndGradeSlice(ctx, missedUserTargetIDs)
			}
			for j, idx := range missedUserTargetIdx {
				if j < len(okFlags) && okFlags[j] {
					applyUserGradeAndTrust(&metas[idx], users[j].Grade, users[j].TrustScore)
				}
			}
		}
		for i := range metas {
			economicValueScore += metas[i].economicValue
		}
	}

	// ── VAGUE 2 (PARALLÈLE SI NÉCESSAIRE) : MEDIA IA SCORES + AUTEURS TRUST ─
	var (
		uniqueAuthorIDs []int64
		seenAuthors     map[int64]struct{}
	)
	for i := range metas {
		ownerID := metas[i].ownerID
		if ownerID <= 0 || ownerID == callerID || metas[i].hasTrust {
			continue
		}
		if len(metas) == 1 {
			uniqueAuthorIDs = []int64{ownerID}
			break
		}
		if seenAuthors == nil {
			seenAuthors = make(map[int64]struct{}, len(metas))
			uniqueAuthorIDs = make([]int64, 0, len(metas))
		}
		if _, dup := seenAuthors[ownerID]; !dup {
			seenAuthors[ownerID] = struct{}{}
			uniqueAuthorIDs = append(uniqueAuthorIDs, ownerID)
		}
	}

	var (
		mediaIAScores  map[int64]float64
		authorTrustMap map[int64]float64
	)

	fetchMedia := func() {
		mediaIAScores = object_cache_service.GetMediaIAScoresFromObjectCacheBatch(ctx, pendingMediaIDs)
	}
	fetchAuthors := func() {
		users, okFlags := cache_service.GetUsersTrustAndGradeSlice(ctx, uniqueAuthorIDs)
		authorTrustMap = make(map[int64]float64, len(uniqueAuthorIDs))
		for i, uid := range uniqueAuthorIDs {
			trust := variables.TrustScoreInitial
			if i < len(okFlags) && okFlags[i] && users[i].TrustScore > 0 {
				trust = users[i].TrustScore
			}
			authorTrustMap[uid] = trust
		}
	}

	if len(pendingMediaIDs) > 0 && len(uniqueAuthorIDs) > 0 {
		var wgWave2 sync.WaitGroup
		wgWave2.Add(2)
		go func() {
			defer wgWave2.Done()
			fetchMedia()
		}()
		go func() {
			defer wgWave2.Done()
			fetchAuthors()
		}()
		wgWave2.Wait()
	} else if len(pendingMediaIDs) > 0 {
		fetchMedia()
	} else if len(uniqueAuthorIDs) > 0 {
		fetchAuthors()
	}

	if len(mediaIAScores) > 0 {
		for i := range metas {
			if !metas[i].hasPost || metas[i].post.IAScoreMax > 0 {
				continue
			}
			for _, mID := range metas[i].post.MediaIDs {
				if s := mediaIAScores[mID]; s > metas[i].iaScore {
					metas[i].iaScore = s
				}
			}
		}
	}

	// ── ÉTAPE 1B : AGRÉGATION EN RAM SANS I/O ───────────────────────────────
	var (
		primaryTargetOwnerID   int64
		primaryAuthorTrust     = variables.TrustScoreInitial
		maxTargetIAScore       float64
		accumulatedReportScore float64
		maxAggOmega            float64
		sumAggOmega            float64
		aggregatedReportCount  = 1
		reportOrigin           = variables.ReportOriginUser
	)

	var stackTargets [1]moderation_service.ReporterBatchTarget
	var batchTargets []moderation_service.ReporterBatchTarget
	if len(metas) == 1 {
		batchTargets = stackTargets[:0]
	} else {
		batchTargets = make([]moderation_service.ReporterBatchTarget, 0, len(metas))
	}

	for i := range metas {
		meta := &metas[i]
		targetOwnerID := meta.ownerID
		if targetOwnerID == callerID {
			continue // Auto-signalement ignoré
		}
		if primaryTargetOwnerID == 0 {
			primaryTargetOwnerID = targetOwnerID
		}

		authorTrust := variables.TrustScoreInitial
		if meta.hasTrust {
			authorTrust = meta.authorTrust
		} else if targetOwnerID > 0 {
			if t, ok := authorTrustMap[targetOwnerID]; ok {
				authorTrust = t
			}
		}
		primaryAuthorTrust = authorTrust

		targetIAScore := meta.iaScore
		if targetIAScore > maxTargetIAScore {
			maxTargetIAScore = targetIAScore
		}

		batchTargets = append(batchTargets, moderation_service.ReporterBatchTarget{
			TargetID:         meta.targetID,
			TargetOwnerID:    targetOwnerID,
			AuthorTrustScore: authorTrust,
			IAScoreMax:       targetIAScore,
		})
	}

	var aggItemsToSave []redis.CompositeInt64Item
	if len(batchTargets) > 0 {
		var preloadedRaw map[int64]string
		if wave1CoreOK {
			for i, id := range input.TargetIDs {
				if i < len(wave1Core.AggsFound) && wave1Core.AggsFound[i] {
					if preloadedRaw == nil {
						preloadedRaw = make(map[int64]string, len(input.TargetIDs))
					}
					preloadedRaw[id] = wave1Core.AggsRaw[i]
				}
			}
		}

		aggs, toSave := moderation_service.ComputeReporterAggregationsPreloaded(
			input.TargetType,
			batchTargets,
			preloadedRaw,
			callerID,
			reporterScore,
		)
		aggItemsToSave = toSave

		for i := range aggs {
			agg := &aggs[i]
			accScore := moderation_service.ComputeAccumulatedReporterScore(input.TargetType, agg.MaxOmega, agg.SumOmega)
			if accScore > accumulatedReportScore {
				accumulatedReportScore = accScore
			}
			if agg.ReportCount > aggregatedReportCount {
				aggregatedReportCount = agg.ReportCount
			}
			if agg.MaxOmega > maxAggOmega {
				maxAggOmega = agg.MaxOmega
			}
			if agg.SumOmega > sumAggOmega {
				sumAggOmega = agg.SumOmega
			}
			if agg.ReportOrigin == variables.ReportOriginHybrid {
				reportOrigin = variables.ReportOriginHybrid
			}
		}
	}

	// Équation Maîtresse Unifiée (§C.2–C.8)
	masterInput := moderation_service.MasterScoringInput{
		TargetType:       input.TargetType,
		Origin:           reportOrigin,
		Category:         input.Category,
		MaxIAScore:       maxTargetIAScore,
		HasImageOrPost:   input.TargetType == variables.ReportTargetPost || maxTargetIAScore > 0,
		IsPureText:       input.TargetType != variables.ReportTargetPost && maxTargetIAScore == 0,
		AuthorTrustScore: primaryAuthorTrust,
		MaxReporterOmega: maxAggOmega,
		SumReporterOmega: sumAggOmega,
		EconomicValue:    economicValueScore,
		AgeHours:         0.0,
	}
	if maxAggOmega == 0 && sumAggOmega == 0 {
		masterInput.ReporterTrusts = []float64{reporterScore}
	}
	masterResult := moderation_service.ComputeMasterModerationPriority(masterInput)
	finalPriority := masterResult.FinalQueueScore

	// ── ÉTAPE 2 : CONSTRUCTION DU PAYLOAD DE SIGNALEMENT ENRICHI ─────────────
	reportID := pkg.GenerateID()
	nowMs := domain.TimeToMillis(currentTime)
	cleanedReason := pkg.CleanStr(input.Reason)

	reportPayload := report_models.ReportPayload{
		ID:                     reportID,
		ReporterID:             callerID,
		ReportOrigin:           reportOrigin,
		ReportOriginLabel:      report_models.ResolveOriginLabel(reportOrigin),
		TargetType:             input.TargetType,
		TargetIDs:              input.TargetIDs,
		TargetOwnerID:          primaryTargetOwnerID,
		AuthorTrustScore:       primaryAuthorTrust,
		IAScoreMax:             maxTargetIAScore,
		AccumulatedReportScore: accumulatedReportScore,
		ReportCount:            aggregatedReportCount,
		Category:               input.Category,
		Reason:                 cleanedReason,
		Rationale:              "", // Champ réservé pour les notes et décisions des modérateurs
		State:                  variables.ReportStatePending,
		Importance:             finalPriority,
		CreatedAt:              nowMs,
		UpdatedAt:              nowMs,
	}

	// Indexation en cache de cycle de vie et dans la file ZSET active (§C.9)
	ticketRecord := &moderation_models.ModerationTicketRecord{
		ReportID:         reportID,
		TargetType:       input.TargetType,
		TargetID:         targetIDFirst(input.TargetIDs),
		TargetOwnerID:    primaryTargetOwnerID,
		Category:         input.Category,
		ReportOrigin:     reportOrigin,
		State:            variables.ReportStatePending,
		Reason:           cleanedReason,
		StaticBaseScore:  masterResult.StaticBaseScore,
		PriorityScore:    finalPriority,
		IsInfiniteUrgent: masterResult.IsInfiniteUrgent,
		ReporterIDs:      []int64{callerID},
		CreatedAt:        nowMs,
		UpdatedAt:        nowMs,
	}
	if errVal := reportPayload.Validate(); errVal != nil {
		// Error already wrapped by report_models.ReportPayload.Validate; propagate it without wrapping again.
		return errVal
	}
	if errVal := ticketRecord.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.ModerationTicketRecord.Validate; propagate it without wrapping again.
		return errVal
	}

	// ── VAGUE 3 : SHADOWBAN PRÉVENTIF BATCHÉ || PERSISTANCE CORE (1 PIPELINE) ─
	shouldShadowban := false
	if input.TargetType == variables.ReportTargetPost {
		isHighImpact := (reporterScore - primaryAuthorTrust) > 0.40
		isThreeStandardReports := aggregatedReportCount >= 3 && reporterScore >= variables.TrustThresholdStandard
		shouldShadowban = masterResult.IsInfiniteUrgent || isHighImpact || isThreeStandardReports || finalPriority >= 10.0
	}

	persistReport := func() error {
		return cache_service.PersistReportWithAggregatorsAndEnqueue(
			ctx,
			input.TargetType,
			aggItemsToSave,
			reportID,
			ticketRecord,
			variables.ModerationQueueActive,
			finalPriority,
			redis.EntityReport,
			redis.ActionCreate,
			reportPayload,
			redis.TargetPostgres,
		)
	}

	// NL-10 : Persistance synchrone du signalement AVANT l'application du shadowban préventif
	// (zéro split-brain ; HTTP 200 uniquement si les deux opérations obligatoires réussissent).
	if errPersist := persistReport(); errPersist != nil {
		return errPersist
	}

	if !shouldShadowban {
		return nil
	}

	var preloadedPosts []post_models.PostPayload
	var missingPostIDs []int64
	for i := range metas {
		if metas[i].hasPost {
			if preloadedPosts == nil {
				preloadedPosts = make([]post_models.PostPayload, 0, len(metas))
			}
			preloadedPosts = append(preloadedPosts, metas[i].post)
		} else {
			if missingPostIDs == nil {
				missingPostIDs = make([]int64, 0, len(metas))
			}
			missingPostIDs = append(missingPostIDs, metas[i].targetID)
		}
	}

	return moderation_service.ApplyPreventiveShadowbanBatch(ctx, preloadedPosts, missingPostIDs, true)
}

func targetIDFirst(ids []int64) int64 {
	if len(ids) > 0 {
		return ids[0]
	}
	return 0
}
