package worker

import (
	"context"
	"math"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// StartModerationExpirationWorker surveille et applique les expirations des verrous InProgress (48h) et minuteurs WaitingForInfo (7j).
func StartModerationExpirationWorker(ctx context.Context) {
	numan_log.Info(ctx).Worker("moderation_expiration").Msg("moderation_expiration_worker_started")
	go func() {
		interval := variables.ModerationExpirationCronTick
		if interval <= 0 {
			interval = 1 * time.Minute
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				numan_log.Info(ctx).Worker("moderation_expiration").Msg("moderation_expiration_worker_stopped")
				return
			case <-ticker.C:
				runWithDistributedCronLock(ctx, "cron:moderation_expiration", 50*time.Second, func(c context.Context) {
					now := domain.NowTime()
					if _, err := ProcessModerationLockExpirations(c, now); err != nil {
						numan_log.Error(c).Err(err).Worker("moderation_expiration").Dep(numan_log.DepRedis).Msg("moderation_lock_expiration_failed")
					}
					if _, err := ProcessModerationWaitingInfoExpirations(c, now); err != nil {
						numan_log.Error(c).Err(err).Worker("moderation_expiration").Dep(numan_log.DepRedis).Msg("moderation_waiting_info_expiration_failed")
					}
				})
			}
		}
	}()
}

// ProcessModerationAgingBatch recalcule atomiquement le score de vieillissement M_temps sur tous les tickets Pending
// de la file ZSET active sans jamais journaliser par ticket (§B.2). Préserve strictement les scores +Inf.
func ProcessModerationAgingBatch(ctx context.Context, now time.Time) (int, error) {
	records, err := cache_service.ListModerationQueueRecords(ctx, variables.ModerationQueueActive, 0, 500)
	if err != nil {
		// Error already wrapped by cache_service.ListModerationQueueRecords; propagate it without wrapping again.
		return 0, err
	}
	recomputedCount := 0
	for _, rec := range records {
		if rec == nil || rec.ReportID <= 0 {
			continue
		}
		// Les tickets d'urgence vitale (+Inf) conservent leur priorité infinie immuable
		if rec.IsInfiniteUrgent || math.IsInf(rec.StaticBaseScore, 1) || math.IsInf(rec.PriorityScore, 1) {
			continue
		}

		ageHours := 0.0
		if rec.CreatedAt > 0 {
			createdTime := domain.MillisToTime(rec.CreatedAt)
			if now.After(createdTime) {
				ageHours = now.Sub(createdTime).Hours()
			}
		}

		newScore := moderation_service.RecomputeAgedQueueScore(rec.StaticBaseScore, ageHours)
		rec.PriorityScore = newScore
		rec.UpdatedAt = domain.TimeToMillis(now)

		if errIdx := cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueActive, rec.ReportID, newScore); errIdx != nil {
			numan_log.Warn(ctx).Err(errIdx).Worker("moderation_aging").Dep(numan_log.DepRedis).ReportID(rec.ReportID).Msg("moderation_ticket_reindex_failed")
		}
		if errSave := cache_service.SaveModerationTicket(ctx, rec); errSave != nil {
			numan_log.Warn(ctx).Err(errSave).Worker("moderation_aging").Dep(numan_log.DepRedis).ReportID(rec.ReportID).Msg("moderation_ticket_save_failed")
		}
		recomputedCount++
	}

	if recomputedCount > 0 {
		numan_log.Info(ctx).
			Worker("moderation_aging").
			Count(recomputedCount).
			Msg("moderation_aging_batch_completed")
	}
	return recomputedCount, nil
}

// ProcessModerationLockExpirations libère les tickets restés InProgress plus de 48h sans résolution et les replace en Pending.
func ProcessModerationLockExpirations(ctx context.Context, now time.Time) (int, error) {
	nowMs := domain.TimeToMillis(now)
	expiredIDs, err := cache_service.GetExpiredTicketIDs(ctx, variables.ModerationExpirationLocks, nowMs, 100)
	if err != nil {
		// Error already wrapped by cache_service.GetExpiredTicketIDs; propagate it without wrapping again.
		return 0, err
	}
	releasedCount := 0
	for _, reportID := range expiredIDs {
		ticket, errGet := cache_service.GetModerationTicket(ctx, reportID)
		if errGet != nil || ticket == nil {
			if errGet != nil {
				numan_log.Warn(ctx).Err(errGet).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_ticket_read_failed")
			}
			if errRel := cache_service.ReleaseTicketLock(ctx, reportID); errRel != nil {
				numan_log.Warn(ctx).Err(errRel).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_orphan_lock_release_failed")
			}
			continue
		}
		if ticket.State == variables.ReportStateInProgress {
			if errRel := cache_service.ReleaseTicketLock(ctx, reportID); errRel != nil {
				numan_log.Warn(ctx).Err(errRel).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_expired_lock_release_failed")
			}
			ticket.State = variables.ReportStatePending
			ticket.ClaimedByModID = 0
			ticket.LockExpiresAtMs = 0
			ticket.UpdatedAt = nowMs
			if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
				numan_log.Warn(ctx).Err(errSave).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(ticket.ReportID).Msg("moderation_ticket_save_failed")
			}
			if errIdx := cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueActive, ticket.ReportID, ticket.PriorityScore); errIdx != nil {
				numan_log.Warn(ctx).Err(errIdx).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(ticket.ReportID).Msg("moderation_ticket_reindex_failed")
			}
			releasedCount++
		} else {
			// Le ticket n'est plus InProgress : nettoyer le verrou orphelin
			if errRel := cache_service.ReleaseTicketLock(ctx, reportID); errRel != nil {
				numan_log.Warn(ctx).Err(errRel).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_orphan_lock_cleanup_failed")
			}
		}
	}

	if releasedCount > 0 {
		numan_log.Warn(ctx).
			Worker("moderation_expiration").
			Count(releasedCount).
			Msg("moderation_locks_expired_requeued")
	}
	return releasedCount, nil
}

// ProcessModerationWaitingInfoExpirations débloque les tickets WaitingForInfo dont le délai de 7 jours est expiré
// et les restitue en InProgress au même modérateur pour décision finale.
func ProcessModerationWaitingInfoExpirations(ctx context.Context, now time.Time) (int, error) {
	nowMs := domain.TimeToMillis(now)
	expiredIDs, err := cache_service.GetExpiredTicketIDs(ctx, variables.ModerationExpirationWaitingInfo, nowMs, 100)
	if err != nil {
		// Error already wrapped by cache_service.GetExpiredTicketIDs; propagate it without wrapping again.
		return 0, err
	}
	resumedCount := 0
	for _, reportID := range expiredIDs {
		ticket, errGet := cache_service.GetModerationTicket(ctx, reportID)
		if errGet != nil || ticket == nil {
			if errGet != nil {
				numan_log.Warn(ctx).Err(errGet).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_waiting_info_ticket_read_failed")
			}
			if errClr := cache_service.ClearTicketWaitingInfoExpiration(ctx, reportID); errClr != nil {
				numan_log.Warn(ctx).Err(errClr).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_waiting_info_orphan_clear_failed")
			}
			continue
		}
		if ticket.State == variables.ReportStateWaitingForInfo {
			if errClr := cache_service.ClearTicketWaitingInfoExpiration(ctx, reportID); errClr != nil {
				numan_log.Warn(ctx).Err(errClr).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_waiting_info_clear_failed")
			}
			ticket.State = variables.ReportStateInProgress
			ticket.WaitingUntilMs = 0
			ticket.LockExpiresAtMs = nowMs + int64(variables.ModerationLockTTL.Milliseconds())
			ticket.UpdatedAt = nowMs

			// Réactivation du verrou exclusif pour le même modérateur
			if ticket.ClaimedByModID > 0 {
				if _, errAcq := cache_service.AcquireTicketLock(ctx, ticket.ReportID, ticket.ClaimedByModID, ticket.LockExpiresAtMs, variables.ModerationLockTTL); errAcq != nil {
					numan_log.Warn(ctx).Err(errAcq).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(ticket.ReportID).Int64("mod_id", ticket.ClaimedByModID).Msg("moderation_lock_reacquire_failed")
				}
			}
			if errSave := cache_service.SaveModerationTicket(ctx, ticket); errSave != nil {
				numan_log.Warn(ctx).Err(errSave).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(ticket.ReportID).Msg("moderation_waiting_info_ticket_save_failed")
			}
			resumedCount++
		} else {
			if errClr := cache_service.ClearTicketWaitingInfoExpiration(ctx, reportID); errClr != nil {
				numan_log.Warn(ctx).Err(errClr).Worker("moderation_expiration").Dep(numan_log.DepRedis).ReportID(reportID).Msg("moderation_waiting_info_stale_clear_failed")
			}
		}
	}

	if resumedCount > 0 {
		numan_log.Info(ctx).
			Worker("moderation_expiration").
			Count(resumedCount).
			Msg("moderation_waiting_info_expired_resumed")
	}
	return resumedCount, nil
}
