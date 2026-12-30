package cache_service

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

var allModerationQueueNames = []string{
	variables.ModerationQueueActive,
	variables.ModerationQueuePeerReview,
	variables.ModerationQueueFinalVote,
	variables.ModerationQueueAdmin,
}

func ticketLockKey(reportID int64) string {
	return "lock:" + strconv.FormatInt(reportID, 10)
}

// SaveModerationTicket persiste l'état complet du ticket de modération dans redis.ModerationTickets.
func SaveModerationTicket(ctx context.Context, ticket *moderation_models.ModerationTicketRecord) error {
	if ticket == nil || ticket.ReportID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "identifiant de ticket invalide", nil)
	}
	if redis.ModerationTickets == nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Cache de modération non initialisé", numan_error.New("ModerationTickets nil"))
	}
	if err := redis.ModerationTickets.SetObjectInt64(ctx, ticket.ReportID, ticket); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible d'enregistrer le ticket de modération en cache.", err)
	}
	return nil
}

// GetModerationTicket récupère l'enregistrement interne d'un ticket depuis redis.ModerationTickets.
func GetModerationTicket(ctx context.Context, reportID int64) (*moderation_models.ModerationTicketRecord, error) {
	if redis.ModerationTickets == nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Cache de modération non initialisé", numan_error.New("ModerationTickets nil"))
	}
	var rec moderation_models.ModerationTicketRecord
	if err := redis.ModerationTickets.GetObjectInt64(ctx, reportID, &rec); err != nil {
		if numan_error.Is(err, redis.ErrNotFound) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Ticket de modération introuvable", err)
		}
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de lire le ticket de modération depuis le cache.", err)
	}
	return &rec, nil
}

// CleanupClosedTicketState retire en un seul pipeline Redis les files, le verrou et le minuteur WaitingForInfo d'un ticket.
func CleanupClosedTicketState(ctx context.Context, reportID int64) error {
	if reportID <= 0 {
		return nil
	}
	return redis.CleanupModerationTicketPipeline(
		ctx,
		allModerationQueueNames,
		ticketLockKey(reportID),
		variables.ModerationExpirationLocks,
		variables.ModerationExpirationWaitingInfo,
		strconv.FormatInt(reportID, 10),
		0,
	)
}

// DeleteModerationTicket supprime l'objet ticket du cache L1 (utilisé après archivage froid) en un seul pipeline.
func DeleteModerationTicket(ctx context.Context, reportID int64) error {
	if redis.ModerationTickets == nil {
		return nil
	}
	return redis.CleanupModerationTicketPipeline(
		ctx,
		allModerationQueueNames,
		ticketLockKey(reportID),
		variables.ModerationExpirationLocks,
		variables.ModerationExpirationWaitingInfo,
		strconv.FormatInt(reportID, 10),
		reportID,
	)
}

// IndexTicketInModerationQueue insère ou met à jour le score d'un ticket dans l'une des files ZSET ("active", "peer_review", "final_vote", "admin").
// Supporte nativement les scores +Inf (math.Inf(1)) pour les catégories vitales 6 et 9.
func IndexTicketInModerationQueue(ctx context.Context, queueName string, reportID int64, score float64) error {
	if redis.ModerationQueues == nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Files ZSET de modération non initialisées", numan_error.New("ModerationQueues nil"))
	}
	member := strconv.FormatInt(reportID, 10)
	if err := redis.ModerationQueues.ZAdd(ctx, queueName, score, member); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible d'indexer le ticket dans la file de modération.", err)
	}
	return nil
}

// PersistReportAndEnqueue regroupe en un seul pipeline Redis la sauvegarde du ticket de modération,
// son indexation dans la file ZSET et l'enqueue Write-Behind.
// Les erreurs de cache/indexation sont journalisées en warning (non bloquantes) ; seule l'erreur d'enqueue est retournée.
func PersistReportAndEnqueue(
	ctx context.Context,
	reportID int64,
	ticket *moderation_models.ModerationTicketRecord,
	queueName string,
	priorityScore float64,
	entity redis.EntityType,
	action redis.ActionType,
	payload any,
	target redis.DBTarget,
) error {
	ticketErr, queueIndexErr, enqueueErr := redis.PersistReportAndEnqueue(
		ctx,
		reportID,
		ticket,
		queueName,
		priorityScore,
		0,
		entity,
		action,
		payload,
		target,
	)
	if ticketErr != nil {
		numan_log.Warn(ctx).Err(ticketErr).Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_ticket_cache_save_failed")
	}
	if queueIndexErr != nil {
		numan_log.Warn(ctx).Err(queueIndexErr).Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_queue_index_failed")
	}
	return enqueueErr
}

// PersistReportWithAggregatorsAndEnqueue regroupe en 1 seul pipeline Redis Core les écritures
// des agrégateurs ReportAggregators, du ticket de modération, de l'index ZSET et de l'enqueue Write-Behind.
// Les erreurs cache/indexation sont journalisées en warning (non bloquantes) ; seule l'erreur d'enqueue est retournée.
func PersistReportWithAggregatorsAndEnqueue(
	ctx context.Context,
	aggTargetType int,
	aggItems []redis.CompositeInt64Item,
	reportID int64,
	ticket *moderation_models.ModerationTicketRecord,
	queueName string,
	priorityScore float64,
	entity redis.EntityType,
	action redis.ActionType,
	payload any,
	target redis.DBTarget,
) error {
	aggErr, ticketErr, queueIndexErr, enqueueErr := redis.PersistReportWithAggregatorsAndEnqueue(
		ctx,
		int64(aggTargetType),
		aggItems,
		reportID,
		ticket,
		queueName,
		priorityScore,
		0,
		entity,
		action,
		payload,
		target,
	)
	if aggErr != nil {
		numan_log.Warn(ctx).Err(aggErr).Dep(numan_log.DepRedis).ReportID(reportID).Msg("report_aggregator_batch_save_failed")
	}
	if ticketErr != nil {
		numan_log.Warn(ctx).Err(ticketErr).Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_ticket_cache_save_failed")
	}
	if queueIndexErr != nil {
		numan_log.Warn(ctx).Err(queueIndexErr).Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_queue_index_failed")
	}
	return enqueueErr
}

// RemoveTicketFromModerationQueue retire un ticket d'une sous-file ZSET spécifique.
func RemoveTicketFromModerationQueue(ctx context.Context, queueName string, reportID int64) error {
	if redis.ModerationQueues == nil {
		return nil
	}
	member := strconv.FormatInt(reportID, 10)
	return redis.ModerationQueues.ZRem(ctx, queueName, member)
}

// RemoveTicketFromAllModerationQueues retire un ticket de toutes les sous-files ZSET de modération en un seul pipeline.
func RemoveTicketFromAllModerationQueues(ctx context.Context, reportID int64) error {
	if !redis.ModerationQueues.IsReady() {
		return nil
	}
	member := strconv.FormatInt(reportID, 10)
	if err := redis.ModerationQueues.ZRemBatch(ctx, allModerationQueueNames, member); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_ticket_queues_remove_batch_failed")
	}
	return nil
}

// ListModerationQueueTicketIDs retourne les identifiants de tickets et leurs scores par ordre décroissant (ZREVRANGE WITHSCORES).
func ListModerationQueueTicketIDs(ctx context.Context, queueName string, offset, limit int64) ([]int64, []float64, error) {
	if redis.ModerationQueues == nil {
		return nil, nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Files ZSET de modération non initialisées", numan_error.New("ModerationQueues nil"))
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	stop := offset + limit - 1
	items, err := redis.ModerationQueues.ZRevRangeWithScores(ctx, queueName, offset, stop)
	if err != nil {
		if numan_error.Is(err, redis.ErrNotFound) {
			return nil, nil, nil
		}
		return nil, nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de lister la file de modération.", err)
	}
	ids := make([]int64, 0, len(items))
	scores := make([]float64, 0, len(items))
	for _, z := range items {
		memberStr := fmt.Sprintf("%v", z.Member)
		id, errParse := strconv.ParseInt(memberStr, 10, 64)
		if errParse != nil || id <= 0 {
			continue
		}
		ids = append(ids, id)
		scores = append(scores, z.Score)
	}
	return ids, scores, nil
}

// ListModerationQueueRecords hydrate les enregistrements complets d'une sous-file ZSET par priorité décroissante.
func ListModerationQueueRecords(ctx context.Context, queueName string, offset, limit int64) ([]*moderation_models.ModerationTicketRecord, error) {
	ids, scores, err := ListModerationQueueTicketIDs(ctx, queueName, offset, limit)
	if err != nil {
		// Error already wrapped by ListModerationQueueTicketIDs; propagate it without wrapping again.
		return nil, err
	}
	records := make([]*moderation_models.ModerationTicketRecord, 0, len(ids))
	for i, id := range ids {
		rec, errGet := GetModerationTicket(ctx, id)
		if errGet != nil || rec == nil {
			continue
		}
		rec.PriorityScore = scores[i]
		records = append(records, rec)
	}
	return records, nil
}

// AcquireTicketLock pose un verrou atomique (SetNX + TTL 48h) et enregistre l'échéance dans le ZSET d'expiration.
func AcquireTicketLock(ctx context.Context, reportID int64, modID int64, expiresAtMs int64, ttl time.Duration) (bool, error) {
	if redis.ModerationTickets == nil || redis.ModerationExpirations == nil {
		return false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Cache de modération non initialisé", numan_error.New("ModerationTickets nil"))
	}
	ok, err := redis.ModerationTickets.SetNX(ctx, ticketLockKey(reportID), strconv.FormatInt(modID, 10), ttl)
	if err != nil {
		return false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible d'acquérir le verrou du ticket.", err)
	}
	if !ok {
		return false, nil
	}
	member := strconv.FormatInt(reportID, 10)
	if errZAdd := redis.ModerationExpirations.ZAdd(ctx, variables.ModerationExpirationLocks, float64(expiresAtMs), member); errZAdd != nil {
		numan_log.Warn(ctx).Err(errZAdd).Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_ticket_lock_expiration_index_failed")
	}
	return true, nil
}

// ReleaseTicketLock libère le verrou exclusif d'un ticket et retire son échéance du ZSET d'expiration.
func ReleaseTicketLock(ctx context.Context, reportID int64) error {
	if redis.ModerationTickets != nil {
		if errDel := redis.ModerationTickets.DeletePrimitive(ctx, ticketLockKey(reportID)); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_ticket_lock_delete_failed")
		}
	}
	if redis.ModerationExpirations != nil {
		if errRem := redis.ModerationExpirations.ZRem(ctx, variables.ModerationExpirationLocks, strconv.FormatInt(reportID, 10)); errRem != nil {
			numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_ticket_lock_expiration_remove_failed")
		}
	}
	return nil
}

// ScheduleTicketWaitingInfoExpiration planifie le minuteur de 7 jours pour un ticket en état WaitingForInfo.
func ScheduleTicketWaitingInfoExpiration(ctx context.Context, reportID int64, expiresAtMs int64) error {
	if redis.ModerationExpirations == nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "ZSET d'expiration non initialisé", numan_error.New("ModerationExpirations nil"))
	}
	member := strconv.FormatInt(reportID, 10)
	if err := redis.ModerationExpirations.ZAdd(ctx, variables.ModerationExpirationWaitingInfo, float64(expiresAtMs), member); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de planifier l'expiration WaitingForInfo.", err)
	}
	return nil
}

// ClearTicketWaitingInfoExpiration supprime le minuteur WaitingForInfo d'un ticket.
func ClearTicketWaitingInfoExpiration(ctx context.Context, reportID int64) error {
	if redis.ModerationExpirations == nil {
		return nil
	}
	return redis.ModerationExpirations.ZRem(ctx, variables.ModerationExpirationWaitingInfo, strconv.FormatInt(reportID, 10))
}

// GetExpiredTicketIDs retourne la liste des tickets dont l'échéance (lock 48h ou waiting_info 7j) est dépassée à l'instant nowMs.
func GetExpiredTicketIDs(ctx context.Context, expirationSet string, nowMs int64, limit int64) ([]int64, error) {
	if redis.ModerationExpirations == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 100
	}
	members, err := redis.ModerationExpirations.ZRangeByScoreWithLimit(ctx, expirationSet, nowMs, limit)
	if err != nil {
		if numan_error.Is(err, redis.ErrNotFound) {
			return nil, nil
		}
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de lire les échéances expirées.", err)
	}
	ids := make([]int64, 0, len(members))
	for _, m := range members {
		if id, errParse := strconv.ParseInt(m, 10, 64); errParse == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// GetOrInitModeratorStats récupère ou initialise le profil de gouvernance (T_mod, BlameCount, BlameHistory) d'un utilisateur/modérateur.
func GetOrInitModeratorStats(ctx context.Context, userID int64, defaultGrade int) (*moderation_models.ModeratorStatsRecord, error) {
	if redis.ModeratorStats == nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Cache ModeratorStats non initialisé", numan_error.New("ModeratorStats nil"))
	}
	var stats moderation_models.ModeratorStatsRecord
	err := redis.ModeratorStats.GetObjectInt64(ctx, userID, &stats)
	if err == nil && stats.UserID == userID {
		return &stats, nil
	}
	if err != nil && !numan_error.Is(err, redis.ErrNotFound) {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de lire les statistiques de gouvernance.", err)
	}

	grade := defaultGrade
	modTrust := variables.ModTrustInitial
	blameCount := 0
	if userLite, errLite := GetUserLite(ctx, userID); errLite == nil && userLite.ID > 0 {
		if userLite.Grade > 0 {
			grade = userLite.Grade
		}
		if userLite.ModeratorTrustScore > 0 {
			modTrust = userLite.ModeratorTrustScore
		}
		if userLite.BlameCount > 0 {
			blameCount = userLite.BlameCount
		}
	}

	stats = moderation_models.ModeratorStatsRecord{
		UserID:              userID,
		ModeratorTrustScore: modTrust,
		Grade:               grade,
		BlameCount:          blameCount,
		UpdatedAt:           domain.NowMillis(),
	}
	if errSave := SaveModeratorStats(ctx, &stats); errSave != nil {
		numan_log.Warn(ctx).Err(errSave).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("moderator_stats_cache_init_failed")
	}
	return &stats, nil
}

// SaveModeratorStats persiste le profil de gouvernance (T_mod, BlameCount, BlameHistory) dans redis.ModeratorStats.
func SaveModeratorStats(ctx context.Context, stats *moderation_models.ModeratorStatsRecord) error {
	if stats == nil || stats.UserID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "statistiques modérateur invalides", nil)
	}
	if redis.ModeratorStats == nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Cache ModeratorStats non initialisé", numan_error.New("ModeratorStats nil"))
	}
	stats.UpdatedAt = domain.NowMillis()
	if err := redis.ModeratorStats.SetObjectInt64(ctx, stats.UserID, stats); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de sauvegarder les statistiques de gouvernance.", err)
	}
	return nil
}
