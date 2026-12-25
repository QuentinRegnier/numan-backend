package worker

import (
	"context"
	"fmt"
	json "github.com/goccy/go-json"
	"strconv"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/feed_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/feed_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # WORKER : FEED WARM-UP & SOCIAL FAN-OUT
// ############################################################################

// processScheduledWarmups identifie et régénère les flux des utilisateurs dont le cache L1 a expiré.
func processScheduledWarmups(ctx context.Context) {
	lockToken, acquired, errLock := redis.AcquireCronLock(ctx, "cron:feed_warmup", variables.FeedWarmupCronInterval)
	if errLock != nil {
		numan_log.Warn(ctx).Err(errLock).Worker("feed_warmup").Dep(numan_log.DepRedis).Str("lock", "cron:feed_warmup").Msg("cron_lock_acquire_failed")
		return
	}
	if !acquired {
		return
	}
	defer func() {
		if errRel := redis.ReleaseCronLock(ctx, "cron:feed_warmup", lockToken); errRel != nil {
			numan_log.Warn(ctx).Err(errRel).Worker("feed_warmup").Dep(numan_log.DepRedis).Str("lock", "cron:feed_warmup").Msg("cron_lock_release_failed")
		}
	}()

	now := domain.TimeToMillis(domain.NowTime())

	// ── ÉTAPE 1 : EXTRACTION CHIRURGICALE DES UTILISATEURS (L1) ─────────────
	expiredUserIDs, err := redis.FeedSchedule.ZRangeByScoreWithLimit(ctx, "global", now, variables.FeedWarmupBatchSize)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Worker("feed_warmup").Dep(numan_log.DepRedis).Msg("feed_schedule_read_failed")
		return
	}
	if len(expiredUserIDs) == 0 {
		return // Personne n'est arrivé à échéance
	}

	numan_log.Info(ctx).Worker("feed_warmup").Count(len(expiredUserIDs)).Msg("feed_warmup_batch_started")
	// ── ÉTAPE 2 : ANALYSE DU NIVEAU D'INACTIVITÉ (TÉLÉMÉTRIE L1) ────────────
	for _, idStr := range expiredUserIDs {
		userID := pkg.ParseInt64(idStr)
		if userID == 0 {
			continue
		}

		lastActiveAt, isOnline := getTelemetryData(ctx, userID)

		// Coupe-circuit : Si l'utilisateur est en ligne, le Feed est géré en direct.
		if isOnline {
			if errAdd := redis.FeedSchedule.ZAdd(ctx, "global", float64(domain.TimeToMillis(domain.NowTime().Add(1*time.Hour))), userID); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Worker("feed_warmup").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("feed_warmup_reschedule_online_failed")
			}
			continue
		}

		inactivityDuration := time.Since(lastActiveAt)

		// ── ÉTAPE 3 : LOI DE DÉCROISSANCE EXPONENTIELLE DU CALCUL (§4.4) ─────
		if inactivityDuration < 2*24*time.Hour {
			// NIVEAU 1 : Inactivité récente (< 2 jours) -> Régénération soutenue (12h)
			executeBackgroundGeneration(ctx, userID)
			nextRun := domain.TimeToMillis(domain.NowTime().Add(12 * time.Hour))
			if errAdd := redis.FeedSchedule.ZAdd(ctx, "global", float64(nextRun), userID); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Worker("feed_warmup").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("feed_warmup_reschedule_tier1_failed")
			}

		} else if inactivityDuration >= 2*24*time.Hour && inactivityDuration < 7*24*time.Hour {
			// NIVEAU 2 : Absent temporaire (2-7 jours) -> Régénération dégradée (48h)
			executeBackgroundGeneration(ctx, userID)
			nextRun := domain.TimeToMillis(domain.NowTime().Add(48 * time.Hour))
			if errAdd := redis.FeedSchedule.ZAdd(ctx, "global", float64(nextRun), userID); errAdd != nil {
				numan_log.Warn(ctx).Err(errAdd).Worker("feed_warmup").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("feed_warmup_reschedule_tier2_failed")
			}

		} else {
			// NIVEAU 3 : Mode Dormant (>= 7 jours) -> Éviction absolue
			// Protection RAM : L'utilisateur a abandonné l'app, on libère l'espace.
			numan_log.Debug(ctx).Worker("feed_warmup").Int64(numan_log.LogKeyUserID, userID).Action(numan_log.ActionEvict).Msg("feed_warmup_dormant_user_evicting")

			if errDel := algorithm_service.DeleteUserFeedState(ctx, userID); errDel != nil {
				numan_log.Warn(ctx).Err(errDel).Worker("feed_warmup").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("feed_warmup_dormant_evict_failed")
			}
			if errRem := redis.FeedSchedule.ZRem(ctx, "global", userID); errRem != nil {
				numan_log.Warn(ctx).Err(errRem).Worker("feed_warmup").Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("feed_warmup_schedule_remove_failed")
			}
		}
	}
}

// executeBackgroundGeneration simule une requête API interne pour forcer la régénération algorithmique.
func executeBackgroundGeneration(ctx context.Context, userID int64) {
	numan_log.Debug(ctx).Worker("feed_warmup").Int64(numan_log.LogKeyUserID, userID).Msg("feed_warmup_background_generation_started")

	input := feed_models.GetFeedInput{
		Force:         true, // Purge le Cuckoo Filter pour brasser de nouveaux contenus
		LastSeenIndex: 0,
	}

	// Appel transparent au Service Unifié
	if _, _, _, errFeed := feed_service.GetFeed(ctx, userID, input); errFeed != nil {
		numan_log.Warn(ctx).Err(errFeed).Worker("feed_warmup").Int64(numan_log.LogKeyUserID, userID).Msg("feed_warmup_background_generation_failed")
	}
}

// getTelemetryData interroge les caches L1 pour déterminer le statut d'activité d'un profil.
func getTelemetryData(ctx context.Context, userID int64) (time.Time, bool) {
	isOnline := cache_service.IsUserOnline(ctx, userID)
	var lastActiveAt time.Time

	profile, err := cache_service.GetTelemetryProfile(ctx, userID)
	if err == nil && profile.TimestampMs > 0 {
		tsMs := profile.TimestampMs
		lastActiveAt = domain.MillisToTime(tsMs)
	} else {
		// En l'absence totale de télémétrie, on simule une inactivité lointaine pour déclencher le Mode Dormant.
		lastActiveAt = domain.NowTime().Add(-30 * 24 * time.Hour)
	}

	return lastActiveAt, isOnline
}

// formatMailboxMember encode le membre stocké dans FeedsMailbox sous la forme "{postID}:{authorID}"
// afin de permettre le filtrage par auteur en O(1) à la lecture du panier sans requête réseau supplémentaire.
func formatMailboxMember(postID, authorID int64) string {
	if authorID > 0 {
		return fmt.Sprintf("%d:%d", postID, authorID)
	}
	return strconv.FormatInt(postID, 10)
}

// formatMailboxRepostMember encode une entrée légère de republication dans FeedsMailbox :
// "{originalPostID}:r:{repostID}:{actorID}".
func formatMailboxRepostMember(postID, repostID, actorID int64) string {
	return fmt.Sprintf("%d:r:%d:%d", postID, repostID, actorID)
}

// isAuthorFanOutThrottled vérifie si un auteur a déjà atteint son quota quotidien de Fan-Out
// sur une fenêtre glissante de 24h (variables.FanOutMaxPostsPerAuthorPerDay).
func isAuthorFanOutThrottled(ctx context.Context, authorID, postID int64) bool {
	maxPerDay := variables.FanOutMaxPostsPerAuthorPerDay
	if maxPerDay <= 0 || authorID <= 0 || redis.FanOutAuthorWindows == nil || !redis.FanOutAuthorWindows.IsReady() {
		return false
	}

	cutoffMs := domain.TimeToMillis(domain.NowTime().Add(-variables.ShortTTL))
	if errTrim := redis.FanOutAuthorWindows.ZRemRangeByScore(ctx, authorID, "-inf", strconv.FormatInt(cutoffMs, 10)); errTrim != nil {
		numan_log.Warn(ctx).Err(errTrim).Worker("feed_fanout").Dep(numan_log.DepRedis).Int64("author_id", authorID).PostID(postID).Msg("fanout_throttle_window_trim_failed")
	}

	count, err := redis.FanOutAuthorWindows.ZCard(ctx, authorID)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Worker("feed_fanout").Dep(numan_log.DepRedis).Int64("author_id", authorID).PostID(postID).Msg("fanout_throttle_window_read_failed")
		return false
	}
	if count < int64(maxPerDay) {
		return false
	}

	// Idempotence : autoriser un éventuel rejeu pour un post déjà comptabilisé dans la fenêtre
	if _, errScore := redis.FanOutAuthorWindows.ZScore(ctx, authorID, strconv.FormatInt(postID, 10)); errScore == nil {
		return false
	}
	return true
}

// recordAuthorFanOut comptabilise le post dans la fenêtre glissante 24h de Fan-Out de l'auteur.
func recordAuthorFanOut(ctx context.Context, authorID, postID int64) {
	if authorID <= 0 || redis.FanOutAuthorWindows == nil || !redis.FanOutAuthorWindows.IsReady() {
		return
	}
	nowMs := float64(domain.NowMillis())
	if errAdd := redis.FanOutAuthorWindows.ZAdd(ctx, authorID, nowMs, strconv.FormatInt(postID, 10)); errAdd != nil {
		numan_log.Warn(ctx).Err(errAdd).Worker("feed_fanout").Dep(numan_log.DepRedis).Int64("author_id", authorID).PostID(postID).Msg("fanout_throttle_window_record_failed")
	}
	if errExp := redis.FanOutAuthorWindows.Expire(ctx, authorID, variables.ShortTTL); errExp != nil {
		numan_log.Warn(ctx).Err(errExp).Worker("feed_fanout").Dep(numan_log.DepRedis).Int64("author_id", authorID).PostID(postID).Msg("fanout_throttle_window_ttl_failed")
	}
}

// handleSocialFanOut intercepte les créations de posts pour distribuer l'ID
// dans les boîtes aux lettres Redis (Mailboxes) du graphe social de l'auteur.
func handleSocialFanOut(ctx context.Context, events []redis.AsyncEvent) {
	for _, evt := range events {
		if evt.Type == redis.EntityPost && evt.Action == redis.ActionCreate {
			postID := evt.ID

			// ── ÉTAPE 1 : VÉRIFICATION ABSOLUE VIA FALLBACK (SÉCURITÉ) ──────
			p, errFallback := getPostWithFallback(ctx, postID)
			if errFallback != nil || p.Visibility == -1 {
				continue // Post introuvable ou supprimé dans l'intervalle
			}

			authorID := p.UserID

			// ── ÉTAPE 1.5 : COUPE-CIRCUIT ANTI-FLOOD PAR AUTEUR (24H GLISSANTES) ─
			if isAuthorFanOutThrottled(ctx, authorID, postID) {
				numan_log.Info(ctx).
					Worker("feed_fanout").
					Int64("author_id", authorID).
					PostID(postID).
					Int("max_per_day", variables.FanOutMaxPostsPerAuthorPerDay).
					Msg("fanout_skipped_author_throttled")
				continue
			}

			var targetIDs []int64
			var errGraph error

			// ── ÉTAPE 2 : FILTRE DE VISIBILITÉ ET ROUTAGE HYBRIDE ───────────
			if p.Visibility == variables.PostVisibilityFriend {
				// POST AMIS : Graphe Bidirectionnel Strict (Amis Uniquement)
				targetIDs, errGraph = cache_service.GetSpeedFriends(ctx, authorID)
			} else if p.Visibility == variables.PostVisibilityAll || p.Visibility == variables.PostVisibilitySubcriber {
				// POST PUBLIC/ABONNÉS : Graphe Unidirectionnel
				// Coupe-Circuit : Empêcher le blocage RAM pour les comptes hyper-suivis
				followerCount := cache_service.GetFollowerCount(ctx, authorID)
				if followerCount > variables.FanOutVIPThreshold {
					numan_log.Debug(ctx).
						Worker("feed_fanout").
						Int64("author_id", authorID).
						PostID(postID).
						Int64("follower_count", followerCount).
						Msg("fanout_skipped_vip_author")
					continue
				}

				targetIDs, errGraph = cache_service.GetSpeedRelationsIndex(ctx, authorID)
			} else {
				continue // Visibilité non supportée
			}

			if errGraph != nil {
				numan_log.Warn(ctx).Err(errGraph).Worker("feed_fanout").Dep(numan_log.DepRedis).Int64("author_id", authorID).PostID(postID).Msg("fanout_social_graph_read_failed")
				continue
			}

			if len(targetIDs) == 0 {
				continue // Aucune audience, annulation du FanOut
			}

			// ── ÉTAPE 3 : DISTRIBUTION DE MASSE VIA BATCH REDIS (CLUSTER-SAFE) ─
			score := float64(domain.NowMillis())
			member := formatMailboxMember(postID, authorID)
			if errPipe := redis.FeedsMailbox.ZAddAndTrimBatch(ctx, targetIDs, score, member, int64(variables.FanOutRetentionLimit)); errPipe != nil {
				numan_log.Error(ctx).Err(errPipe).Worker("feed_fanout").Dep(numan_log.DepRedis).PostID(postID).Count(len(targetIDs)).Msg("fanout_mailbox_pipeline_failed")
				continue
			}
			recordAuthorFanOut(ctx, authorID, postID)
		} else if evt.Type == redis.EntityRepost && evt.Action == redis.ActionCreate {
			handleRepostFanOutCreate(ctx, evt)
		} else if evt.Type == redis.EntityRepost && evt.Action == redis.ActionDelete {
			handleRepostFanOutDelete(ctx, evt)
		}
	}
}

// handleRepostFanOutCreate applique le routage hybride des republications :
// - Comptes classiques (< FanOutVIPThreshold) : Fan-out-on-Write dans FeedsMailbox.
// - Comptes célébrités (>= FanOutVIPThreshold) : Fan-out-on-Read via injection du tag `user:<B_id>`.
func handleRepostFanOutCreate(ctx context.Context, evt redis.AsyncEvent) {
	jsonBytes, errMarshal := json.Marshal(evt.Payload)
	if errMarshal != nil {
		numan_log.Warn(ctx).Err(errMarshal).Worker("feed_fanout").Msg("repost_fanout_marshal_failed")
		return
	}
	var rp repost_models.RepostPayload
	if errUnmarshal := json.Unmarshal(jsonBytes, &rp); errUnmarshal != nil {
		numan_log.Warn(ctx).Err(errUnmarshal).Worker("feed_fanout").Msg("repost_fanout_unmarshal_failed")
		return
	}
	if rp.OriginalPostID <= 0 || rp.UserID <= 0 {
		return
	}

	p, errFallback := getPostWithFallback(ctx, rp.OriginalPostID)
	if errFallback != nil || p.Visibility != variables.PostVisibilityAll {
		return
	}

	actorID := rp.UserID
	followerCount := cache_service.GetFollowerCount(ctx, actorID)

	// Bascule célébrité (Fan-out-on-Read >= FanOutVIPThreshold)
	if followerCount >= variables.FanOutVIPThreshold {
		if errTag := cache_service.InjectVIPRepostTag(ctx, p, actorID, rp.CreatedAt); errTag != nil {
			numan_log.Warn(ctx).Err(errTag).Worker("feed_fanout").PostID(rp.OriginalPostID).Int64("repost_id", rp.ID).Int64("actor_id", actorID).Bool("is_vip", true).Msg("repost_vip_tag_inject_failed")
			return
		}
		numan_log.Info(ctx).
			Worker("feed_fanout").
			Action(numan_log.ActionFanOut).
			PostID(rp.OriginalPostID).
			Int64("repost_id", rp.ID).
			Int64("actor_id", actorID).
			Bool("is_vip", true).
			Int64("follower_count", followerCount).
			Msg("repost_vip_tag_injected")
		return
	}

	// Compte classique (< FanOutVIPThreshold) : Fan-out-on-Write dans FeedsMailbox
	if isAuthorFanOutThrottled(ctx, actorID, rp.OriginalPostID) {
		numan_log.Info(ctx).
			Worker("feed_fanout").
			PostID(rp.OriginalPostID).
			Int64("repost_id", rp.ID).
			Int64("actor_id", actorID).
			Bool("is_vip", false).
			Int("max_per_day", variables.FanOutMaxPostsPerAuthorPerDay).
			Msg("repost_fanout_skipped_actor_throttled")
		return
	}

	targetIDs, errGraph := cache_service.GetSpeedRelationsIndex(ctx, actorID)
	if errGraph != nil {
		numan_log.Warn(ctx).Err(errGraph).Worker("feed_fanout").Dep(numan_log.DepRedis).PostID(rp.OriginalPostID).Int64("actor_id", actorID).Msg("repost_fanout_social_graph_read_failed")
		return
	}
	if len(targetIDs) == 0 {
		return
	}

	ts := rp.CreatedAt
	if ts <= 0 {
		ts = domain.NowMillis()
	}
	member := formatMailboxRepostMember(rp.OriginalPostID, rp.ID, actorID)
	if errPipe := redis.FeedsMailbox.ZAddAndTrimBatch(ctx, targetIDs, float64(ts), member, int64(variables.FanOutRetentionLimit)); errPipe != nil {
		numan_log.Error(ctx).Err(errPipe).Worker("feed_fanout").Dep(numan_log.DepRedis).PostID(rp.OriginalPostID).Int64("repost_id", rp.ID).Count(len(targetIDs)).Msg("repost_fanout_mailbox_pipeline_failed")
		return
	}
	recordAuthorFanOut(ctx, actorID, rp.OriginalPostID)
	numan_log.Info(ctx).
		Worker("feed_fanout").
		Action(numan_log.ActionFanOut).
		PostID(rp.OriginalPostID).
		Int64("repost_id", rp.ID).
		Int64("actor_id", actorID).
		Bool("is_vip", false).
		Count(len(targetIDs)).
		Msg("repost_mailbox_fanout_dispatched")
}

// handleRepostFanOutDelete retire proprement le tag VIP `user:<B_id>` lors de l'annulation d'un repost.
func handleRepostFanOutDelete(ctx context.Context, evt redis.AsyncEvent) {
	jsonBytes, errMarshal := json.Marshal(evt.Payload)
	if errMarshal != nil {
		return
	}
	var rp repost_models.RepostPayload
	if errUnmarshal := json.Unmarshal(jsonBytes, &rp); errUnmarshal != nil {
		return
	}
	if rp.OriginalPostID <= 0 || rp.UserID <= 0 {
		return
	}
	if p, err := getPostWithFallback(ctx, rp.OriginalPostID); err == nil && p.ID > 0 {
		_ = cache_service.RemoveVIPRepostTag(ctx, p, rp.UserID)
		return
	}
	_ = cache_service.RemoveVIPRepostTag(ctx, post_models.PostPayload{ID: rp.OriginalPostID}, rp.UserID)
}
