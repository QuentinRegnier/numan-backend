package worker

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// interaction représente un micro-événement (Réaction, Non-lu ou Avis/Note POI).
type interaction struct {
	ActorID         int64
	TargetID        int64
	Type            string
	Timestamp       int64
	Emoji           string // Spécifique pour les réactions ("❤️", "😂")
	Delta           int    // Direction du compteur (+1, -1, ou delta net d'avis)
	RatingDelta     int64  // Delta cumulé de note (spécifique pour poi_review)
	ViaRepostID     int64  // Attribution analytique (via_repost_id > 0)
	InteractionKind string // "like", "comment", "view"
}

// Canal asynchrone bufferisé global pour absorber les pics de charge (Backpressure)
var interactionChan = make(chan interaction, variables.InteractionBufferSize)

// init lance automatiquement la goroutine de vidage (Flusher) au démarrage du package.
func init() {
	go flushInteractionsPeriodically()
}

// ############################################################################
// # WORKER : INTERACTION BATCHER (TAMPON MÉMOIRE ANTI-DDOS POUR LA BDD)
// ############################################################################

// RegisterUnread place dans la file d'attente une demande d'incrémentation
// de message non lu pour un utilisateur spécifique dans une conversation.
func RegisterUnread(convID int64, userID int64) {
	select {
	case interactionChan <- interaction{
		ActorID:   userID, // Le destinataire qui reçoit l'Unread
		TargetID:  convID, // La conversation concernée
		Type:      "unread",
		Timestamp: domain.NowMillis(),
	}:
	default:
		// SÉCURITÉ (Backpressure) : Si le tampon est plein, on perd le compteur
		// silencieusement plutôt que de crasher le thread HTTP. Le Fast Path L1
		// et la fonction de guèrison automatique de func_get_member compenseront.
		numan_log.Warn(context.Background()).Worker("interaction").Int64(numan_log.LogKeyUserID, userID).ConversationID(convID).Msg("interaction_buffer_full_unread_dropped")
	}
}

// RegisterUnreadBatch place en lot des demandes d'incrémentation de messages non lus
// pour une conversation en calculant l'horodatage une seule fois.
func RegisterUnreadBatch(convID int64, userIDs []int64) {
	if len(userIDs) == 0 {
		return
	}
	nowMs := domain.NowMillis()
	for _, userID := range userIDs {
		select {
		case interactionChan <- interaction{
			ActorID:   userID,
			TargetID:  convID,
			Type:      "unread",
			Timestamp: nowMs,
		}:
		default:
			numan_log.Warn(context.Background()).Worker("interaction").Int64(numan_log.LogKeyUserID, userID).ConversationID(convID).Msg("interaction_buffer_full_unread_dropped")
		}
	}
}

// RegisterMessageReaction place dans la file d'attente une demande de modification
// de compteur de réaction sur un message.
func RegisterMessageReaction(msgID int64, emoji string, delta int) {
	select {
	case interactionChan <- interaction{
		TargetID:  msgID,
		Type:      "msg_reaction",
		Emoji:     emoji,
		Delta:     delta,
		Timestamp: domain.TimeToMillis(domain.NowTime()),
	}:
	default:
		numan_log.Warn(context.Background()).Worker("interaction").MessageID(msgID).Msg("interaction_buffer_full_reaction_dropped")
	}
}

// RegisterPOIReview place dans le tampon RAM une mise à jour de compteurs d'avis/notes POI
// afin de les regrouper en un seul appel batch PostgreSQL par POI et par fenêtre de flush.
func RegisterPOIReview(poiID int64, ratingDelta int64, reviewCountDelta int) {
	if poiID <= 0 || (ratingDelta == 0 && reviewCountDelta == 0) {
		return
	}
	select {
	case interactionChan <- interaction{
		TargetID:    poiID,
		Type:        "poi_review",
		RatingDelta: ratingDelta,
		Delta:       reviewCountDelta,
		Timestamp:   domain.TimeToMillis(domain.NowTime()),
	}:
	default:
		numan_log.Warn(context.Background()).Worker("interaction").Int64("poi_id", poiID).Msg("interaction_buffer_full_poi_review_dropped")
	}
}

// RegisterRepostAttribution enregistre une attribution analytique (like, commentaire, vue)
// effectuée via une republication (via_repost_id) dans le tampon asynchrone d'interactions.
func RegisterRepostAttribution(repostID, postID, actorID int64, interactionKind string) {
	if repostID <= 0 || postID <= 0 || interactionKind == "" {
		return
	}
	select {
	case interactionChan <- interaction{
		ActorID:         actorID,
		TargetID:        postID,
		Type:            "repost_attribution",
		ViaRepostID:     repostID,
		InteractionKind: interactionKind,
		Delta:           1,
		Timestamp:       domain.TimeToMillis(domain.NowTime()),
	}:
	default:
		numan_log.Warn(context.Background()).Worker("interaction").PostID(postID).Int64("repost_id", repostID).Str("kind", interactionKind).Msg("interaction_buffer_full_repost_attribution_dropped")
	}
}

// flushInteractionsPeriodically est la boucle infinie qui consomme le tampon RAM
// et envoie des paquets agrégés vers la file Redis.
func flushInteractionsPeriodically() {
	ticker := time.NewTicker(variables.InteractionFlushInterval)
	defer ticker.Stop()

	ctx := context.Background()
	batch := make([]interaction, 0, variables.InteractionBatchThreshold)

	for {
		select {
		case inter := <-interactionChan:
			batch = append(batch, inter)

			// Vidage immédiat en cas de viralité extrême (atteinte du threshold)
			if len(batch) >= variables.InteractionBatchThreshold {
				processCacheUpdates(ctx, batch)
				batch = make([]interaction, 0, variables.InteractionBatchThreshold)
			}

		case <-ticker.C:
			if len(batch) > 0 {
				processCacheUpdates(ctx, batch)
				batch = make([]interaction, 0, variables.InteractionBatchThreshold)
			}
		}
	}
}

type poiCounterDelta struct {
	ratingSum   int64
	reviewCount int
}

// processCacheUpdates agrège mathématiquement les paquets de compteurs en RAM
// avant de les formater et de les expédier vers les bases de données via le Write-Behind.
func processCacheUpdates(ctx context.Context, batch []interaction) {

	// ── ÉTAPE 1 : AGRÉGATION MATHÉMATIQUE EN RAM (RÉDUCTION DES I/O) ────────
	reactionsToAdd := make(map[int64]map[string]int) // Map tridimensionnelle: msgID -> emoji -> delta
	poiCounterDeltas := make(map[int64]poiCounterDelta)
	repostAttrCounts := make(map[int64]map[string]int) // repostID -> kind -> count

	for _, item := range batch {
		switch item.Type {
		case "msg_reaction":
			if reactionsToAdd[item.TargetID] == nil {
				reactionsToAdd[item.TargetID] = make(map[string]int)
			}
			reactionsToAdd[item.TargetID][item.Emoji] += item.Delta
		case "poi_review":
			if item.TargetID > 0 {
				d := poiCounterDeltas[item.TargetID]
				d.ratingSum += item.RatingDelta
				d.reviewCount += item.Delta
				poiCounterDeltas[item.TargetID] = d
			}
		case "repost_attribution":
			if item.ViaRepostID > 0 && item.InteractionKind != "" {
				if repostAttrCounts[item.ViaRepostID] == nil {
					repostAttrCounts[item.ViaRepostID] = make(map[string]int)
				}
				repostAttrCounts[item.ViaRepostID][item.InteractionKind] += item.Delta
			}
		}
	}

	for repostID, kinds := range repostAttrCounts {
		numan_log.Info(ctx).
			Worker("interaction").
			Int64("repost_id", repostID).
			Interface("attributed_interactions", kinds).
			Msg("repost_analytical_attribution_flushed")
	}

	var eventsToQueue []redis.AsyncEvent

	// ── ÉTAPE 2 : FORMATAGE DES ÉVÉNEMENTS (PURIFICATION) ───────────────────
	for msgID, emojiDeltas := range reactionsToAdd {

		// Nettoyage: On isole les Deltas réels (Si un utilisateur a cliqué puis décliqué dans
		// la même fenêtre de temps de 5 secondes, le delta global est de 0, on l'annule en RAM).
		validDeltas := make(map[string]int)
		for emoji, delta := range emojiDeltas {
			if delta != 0 {
				validDeltas[emoji] = delta
			}
		}

		if len(validDeltas) > 0 {
			eventsToQueue = append(eventsToQueue, redis.AsyncEvent{
				Type:   redis.EntityMessage, // Cible = Mise à jour du JSONB du Message parent
				Action: redis.ActionBuild,   // Code action spécifique pour une modification partielle
				Payload: map[string]interface{}{
					"message_id": msgID,
					"deltas":     validDeltas,
				},
				Targets: redis.TargetPostgres | redis.TargetMongo, // Dispatch L2 et L3
			})
		}
	}

	for poiID, d := range poiCounterDeltas {
		if d.ratingSum == 0 && d.reviewCount == 0 {
			continue
		}
		eventsToQueue = append(eventsToQueue, redis.AsyncEvent{
			ID:     poiID,
			Type:   redis.EntityPOICounter,
			Action: redis.ActionUpdate,
			Payload: map[string]interface{}{
				"poi_id":       poiID,
				"rating_sum":   d.ratingSum,
				"review_count": d.reviewCount,
			},
			Targets: redis.TargetPostgres,
		})
	}

	// ── ÉTAPE 3 : ENVOI SUR LA FILE REDIS (WRITE-BEHIND) ────────────────────
	for _, event := range eventsToQueue {
		payloadMap, ok := event.Payload.(map[string]interface{})
		if !ok {
			continue
		}

		// Définition de la Clé de Partitionnement (Sharding Redis) pour assurer l'ordre.
		var partitionKey int64
		if event.Type == redis.EntityMembers {
			partitionKey, _ = payloadMap["conversation_id"].(int64)
		} else if event.Type == redis.EntityMessage {
			partitionKey, _ = payloadMap["message_id"].(int64)
		} else if event.Type == redis.EntityPOICounter {
			partitionKey, _ = payloadMap["poi_id"].(int64)
		} else {
			partitionKey, _ = payloadMap["target_id"].(int64)
		}

		// Transfert de la charge au Worker Principal (worker.go)
		errEnqueue := redis.EnqueueDB(
			ctx,
			event.ID,
			partitionKey,
			event.Type,
			event.Action,
			event.Payload,
			event.Targets,
		)

		if errEnqueue != nil {
			numan_log.Error(ctx).
				Err(errEnqueue).
				Worker("interaction").
				Dep(numan_log.DepRedis).
				Interface("event_type", event.Type).
				Msg("interaction_enqueue_db_failed")
		}
	}
}
