package worker

import (
	"context"
	json "github.com/goccy/go-json"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
)

// ============================================================================
// CONSTANTES DE CONFIGURATION DU CERVEAU ASYNCHRONE
// ============================================================================
var (
	// Limite dynamique du nombre d'événements traités en un seul cycle
	maxBatchSize int64 = 5000

	// Backoff Minimum (Période d'hyperactivité : vitesse de scrutation max)
	minBackoff = 50 * time.Millisecond

	// Backoff Maximum (Sommeil profond : pour économiser le CPU si la file est vide)
	maxBackoff = 1 * time.Second
)

// init surcharge les variables par défaut si elles sont définies dans le .env
func init() {
	if val, err := pkg.ParseInt64Strict(os.Getenv("WORKER_MAX_BATCH_SIZE")); err == nil && val > 0 {
		maxBatchSize = val
	}
	if val, err := strconv.Atoi(os.Getenv("WORKER_MIN_BACKOFF_MS")); err == nil && val > 0 {
		minBackoff = time.Duration(val) * time.Millisecond
	}
	if val, err := strconv.Atoi(os.Getenv("WORKER_MAX_BACKOFF_MS")); err == nil && val > 0 {
		maxBackoff = time.Duration(val) * time.Millisecond
	}
}

// ############################################################################
// # WORKER PRINCIPAL : MOTEUR DE DÉPILEMENT ET DE DISPATCH
// ############################################################################

// runWorker est la boucle infinie exécutée sur un shard donné (rétrocompatible).
func runWorker(ctx context.Context, shardID int) {
	runWorkerOnShards(ctx, shardID, []int{shardID})
}

// runWorkerOnShards est la boucle infinie exécutée par une goroutine worker sur ses shards assignés.
// Elle consomme les événements Redis et applique un backoff exponentiel en cas d'inactivité.
func runWorkerOnShards(ctx context.Context, workerID int, shards []int) {
	currentBackoff := minBackoff

	for {
		// ── ÉTAPE 1 : ÉCOUTE DU SIGNAL D'ARRÊT GRACIEUX ─────────────────────
		select {
		case <-ctx.Done():
			numan_log.Info(ctx).Worker("write_behind").Int("worker_id", workerID).Msg("write_behind_worker_stopped")
			return
		default:
		}

		// ── ÉTAPE 2 : DÉPILEMENT BLOQUANT (BLPOP MULTI-SHARDS) ──────────────
		// Le worker se met en pause (0 CPU) jusqu'à ce qu'un événement arrive
		// ou que le timeout de Redis soit atteint.
		events, err := redis.PopSmartBatchBlockingMulti(ctx, shards, maxBatchSize)
		if err != nil {
			if ctx.Err() != nil {
				numan_log.Info(ctx).Worker("write_behind").Int("worker_id", workerID).Msg("write_behind_worker_stopped_context_canceled")
				return
			}
			numan_log.Error(ctx).Err(err).Worker("write_behind").Dep(numan_log.DepRedis).Int("worker_id", workerID).Msg("write_behind_blpop_failed")
			select {
			case <-ctx.Done():
				return
			case <-time.After(1 * time.Second): // Temporisation de sécurité en cas de crash réseau
			}
			continue
		}

		// ── ÉTAPE 3 : TRAITEMENT ET GESTION DE L'ÉNERGIE (BACKOFF) ──────────
		if len(events) > 0 {
			// On détache l'annulation parente le temps de finaliser ce lot déjà dépilé de Redis
			// afin de garantir zéro perte de données pendant un SIGTERM Kubernetes.
			metrics.IncWorkerActive()
			batchCtx, cancelBatch := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			processBatch(batchCtx, events)
			cancelBatch()
			metrics.DecWorkerActive()

			// RESET DU SOMMEIL : on a trouvé du travail, on repasse en hyperactivité !
			currentBackoff = minBackoff
		} else {
			// SLEEP : la file était vide (malgré le blocage initial), on s'endort doucement.
			select {
			case <-ctx.Done():
				numan_log.Info(ctx).Worker("write_behind").Int("worker_id", workerID).Msg("write_behind_worker_stopped_backoff")
				return
			case <-time.After(currentBackoff):
			}
			currentBackoff *= 2
			if currentBackoff > maxBackoff {
				currentBackoff = maxBackoff
			}
		}
	}
}

// processBatch orchestre le traitement d'un lot d'événements. Il filtre, route vers les BDD,
// attend leur validation, puis met à jour les algorithmes en RAM.
func processBatch(ctx context.Context, events []redis.AsyncEvent) {

	// ── ÉTAPE 1 : BOUCLIER DE SÉCURITÉ (PURIFICATION ASYNCHRONE) ────────────
	// On purge les événements illégaux ou corrompus AVANT de les distribuer.
	validEvents := purifyBatch(ctx, events)
	if len(validEvents) == 0 {
		return // Tout a été rejeté par le pare-feu
	}

	// ── ÉTAPE 2 : ROUTAGE VERS LES BASES DE DONNÉES ─────────────────────────
	var mongoEvents []redis.AsyncEvent
	var pgEvents []redis.AsyncEvent
	var algoEvents []redis.AsyncEvent

	for _, evt := range validEvents {
		isPostgresOnly := evt.Type == redis.EntityLCENLog ||
			evt.Type == redis.EntityLegalHold ||
			evt.Type == redis.EntityErasureRequest ||
			evt.Type == redis.EntityWatermarkDelivery
		if !isPostgresOnly && evt.Targets&redis.TargetMongo != 0 {
			mongoEvents = append(mongoEvents, evt)
		}
		if evt.Targets&redis.TargetPostgres != 0 {
			pgEvents = append(pgEvents, evt)
		}
		if !isPostgresOnly {
			algoEvents = append(algoEvents, evt)
		}
	}

	// ── ÉTAPE 3 : PERSISTANCE CONCOURANTE (L2 & L3) ─────────────────────────
	var wg sync.WaitGroup

	if len(mongoEvents) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			flushMongo(ctx, mongoEvents)
		}()
	}

	if len(pgEvents) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			flushPostgres(ctx, pgEvents)
		}()
	}

	// ── ÉTAPE 4 : BARRIÈRE DE SYNCHRONISATION ───────────────────────────────
	// On DOIT attendre que la BDD (L2/L3) ait validé les transactions sur le disque.
	// Si on mettait à jour le cache algorithmique avant, une erreur BDD créerait
	// une désynchronisation permanente entre la RAM et le disque.
	wg.Wait()
	metrics.IncWorkerBatch(len(validEvents))

	// ── ÉTAPE 5 : HYDRATATION DES CACHES ALGORITHMIQUES (L1) ────────────────
	// À cet instant, on est certain que le disque est à jour.
	// Les événements de conformité (LCEN, LegalHold, ErasureRequest) ne touchent JAMAIS L1.
	if len(algoEvents) == 0 {
		return
	}

	// 1. Le Cerveau (ZSETs et Vecteurs de Recommandations ML)
	go updateMostCache(ctx, algoEvents)

	// 2. Fan-Out Social de masse (Distribution dans les boîtes aux lettres L1)
	handleSocialFanOut(ctx, algoEvents)

	// 3. Mise à jour du Graphe Sémantique (Émergence Collective de Markov)
	handleGraphUpdate(ctx, algoEvents)

	// 4. Moteur de Recommandation d'Utilisateurs (Strictement isolé du contenu)
	handleUserRecommendationEvents(ctx, algoEvents)
}

// ============================================================================
// PARE-FEU ASYNCHRONE (BOUCLIER DE SÉCURITÉ)
// ============================================================================

// purifyBatch élimine les événements illégaux. Il garantit qu'un utilisateur banni
// ou n'ayant pas les droits ne puisse pas forcer des incrémentations de compteurs en BDD.
func purifyBatch(ctx context.Context, events []redis.AsyncEvent) []redis.AsyncEvent {
	validEvents := make([]redis.AsyncEvent, 0, len(events))

	for _, e := range events {
		// Les suppressions (ActionDelete et ActionHardDelete : utilisateur, RGPD, modération)
		// et les entités de conformité / signalement traversent toujours le pare-feu afin de ne jamais
		// perdre une décrémentation de compteur ou une obligation légale.
		if e.Action == redis.ActionHardDelete || e.Action == redis.ActionDelete ||
			e.Type == redis.EntityLCENLog || e.Type == redis.EntityLegalHold ||
			e.Type == redis.EntityErasureRequest || e.Type == redis.EntityReport {
			validEvents = append(validEvents, e)
			continue
		}

		// NL-10 : Pare-feu utilisateurs bloqués sur les mutations asynchrones initiées par l'utilisateur
		// (empêche un compte bloqué de continuer à muter du contenu ou ressusciter une session via Write-Behind).
		if isUserInitiatedEntity(e.Type) {
			actorID := extractEventActorUserID(e)
			if actorID > 0 {
				if blocked, errBlk := cache_service.IsUserBlockedForWorker(ctx, actorID); errBlk == nil && blocked {
					numan_log.Info(ctx).Worker("write_behind").Entity(string(e.Type), e.ID).TargetUserID(actorID).Msg("write_behind_event_dropped_user_blocked")
					continue
				}
			}
		}

		// On inspecte exclusivement les événements d'interactions (vulnérables au brigading)
		if e.Type == redis.EntityLike || e.Type == redis.EntityView || e.Type == redis.EntityComment {
			jsonBytes, errMarshal := json.Marshal(e.Payload)
			if errMarshal != nil {
				continue // Payload corrompu, événement détruit
			}

			// Extraction générique des IDs cibles
			var payload struct {
				PostID   int64 `json:"post_id"`
				TargetID int64 `json:"target_id"` // Historique
				UserID   int64 `json:"user_id"`
			}

			if errUnmarshal := json.Unmarshal(jsonBytes, &payload); errUnmarshal == nil {
				targetID := payload.TargetID
				if payload.PostID != 0 {
					targetID = payload.PostID
				}

				if targetID != 0 && payload.UserID != 0 {
					// ── CONTRÔLE DE SÉCURITÉ (CASCADE L1 -> L2 -> L3) ───────────────
					// On doit s'assurer que le Post existe toujours et récupérer ses règles.
					// (getPostWithFallback est défini dans most_cache_worker.go)
					p, errFallback := getPostWithFallback(ctx, targetID)

					// Règle 1 : Post supprimé (Soft Delete ou inexistant)
					if errFallback != nil || p.Visibility == -1 {
						continue // L'interaction cible un fantôme -> Événement détruit
					}

					// Règle 2 : Application de la Matrice de Confidentialité
					isAuthor := p.UserID == payload.UserID
					if !isAuthor {
						relationState := cache_service.RelationValue(ctx, p.UserID, payload.UserID)

						// A. L'utilisateur est bloqué par l'auteur
						if relationState == -1 {
							continue
						}
						// B. Le post est réservé aux Abonnés et l'utilisateur ne l'est pas
						if p.Visibility == 1 && relationState < 1 {
							continue
						}
						// C. Le post est réservé aux Amis et l'utilisateur ne l'est pas
						if p.Visibility == 2 && relationState != 2 {
							continue
						}
						// D. Visibilité non supportée (ancien mode privé ou hors limites)
						if p.Visibility < 0 || p.Visibility > 2 {
							continue
						}
					}
				}
			} else {
				continue // Structure du payload invalide
			}
		}

		// L'événement a survécu au pare-feu (ou ne nécessitait pas d'inspection), on l'accepte
		validEvents = append(validEvents, e)
	}

	return validEvents
}

func isUserInitiatedEntity(t redis.EntityType) bool {
	switch t {
	case redis.EntityPost, redis.EntityComment, redis.EntityLike, redis.EntityView,
		redis.EntityMessage, redis.EntityMessageReaction, redis.EntityRelation,
		redis.EntityRepost, redis.EntitySaved, redis.EntityPOIReview, redis.EntitySession:
		return true
	default:
		return false
	}
}

func extractEventActorUserID(e redis.AsyncEvent) int64 {
	if m, ok := e.Payload.(map[string]any); ok {
		for _, k := range []string{"user_id", "sender_id", "primary_id", "author_id"} {
			if raw, exists := m[k]; exists {
				switch v := raw.(type) {
				case float64:
					if v > 0 {
						return int64(v)
					}
				case int64:
					if v > 0 {
						return v
					}
				case int:
					if v > 0 {
						return int64(v)
					}
				}
			}
		}
		return 0
	}
	rawBytes, err := json.Marshal(e.Payload)
	if err != nil {
		return 0
	}
	var ids struct {
		UserID    int64 `json:"user_id"`
		SenderID  int64 `json:"sender_id"`
		PrimaryID int64 `json:"primary_id"`
		AuthorID  int64 `json:"author_id"`
	}
	if err := json.Unmarshal(rawBytes, &ids); err != nil {
		return 0
	}
	switch {
	case ids.UserID > 0:
		return ids.UserID
	case ids.SenderID > 0:
		return ids.SenderID
	case ids.PrimaryID > 0:
		return ids.PrimaryID
	case ids.AuthorID > 0:
		return ids.AuthorID
	default:
		return 0
	}
}
