package relation_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/relation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/notification_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : ABONNEMENT (FOLLOW)
// ############################################################################

// ToggleFollow gère l'abonnement et le désabonnement avec idempotence en RAM.
func ToggleFollow(ctx context.Context, callerID int64, input relation_models.RelationActionInput) error {
	if callerID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by relation_models.RelationActionInput.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 1 : RÈGLE MÉTIER (AUTO-FOLLOW INTERDIT) ───────────────────────
	if callerID == input.TargetID {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Vous ne pouvez pas vous abonner à vous-même.", nil)
	}

	// ── ÉTAPE 2 : LECTURE DE L'ÉTAT ACTUEL (O(1) RAM L1) ────────────────────
	currentRelationState := cache_service.RelationValue(ctx, input.TargetID, callerID)

	// Sécurité absolue : Bloqué
	if currentRelationState == variables.RelationStateBlocked {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Action impossible : Utilisateur bloqué.", nil)
	}

	newRelationState := currentRelationState
	redisActionType := redis.ActionCreate

	// ── ÉTAPE 3 : LOGIQUE DE TRANSITION ET IDEMPOTENCE (SPAM CLIC) ──────────
	if input.Action == variables.ActionSubcribeUser {
		if currentRelationState == variables.RelationStateFollow || currentRelationState == variables.RelationStateFriend {
			return nil // Déjà suivi ou ami, coupe-circuit instantané (Zéro I/O BDD).
		}
		newRelationState = variables.RelationStateFollow
		redisActionType = redis.ActionCreate

	} else if input.Action == variables.ActionUnSubcribeUser {
		if currentRelationState == variables.RelationStateNone {
			return nil // Déjà aucun lien, coupe-circuit.
		}
		newRelationState = variables.RelationStateNone
		redisActionType = redis.ActionDelete

	} else {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Action de relation non reconnue.", nil)
	}

	// ── ÉTAPE 4 : MISE À JOUR IMMÉDIATE DU CACHE L1 ─────────────────────────
	// Impacte instantanément le rendu UI et les futurs Fan-Outs de posts.
	nowMs := domain.NowMillis()
	errCache := cache_service.UpdateRelationState(ctx, input.TargetID, callerID, newRelationState, nowMs)
	if errCache != nil {
		// Error already wrapped by cache_service.UpdateRelationState; propagate it without wrapping again.
		return errCache
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────
	relationPayload := relation_models.RelationPayload{
		ID:          pkg.GenerateID(),
		PrimaryID:   callerID,
		SecondaryID: input.TargetID,
		State:       newRelationState,
		CreatedAt:   nowMs,
		UpdatedAt:   nowMs,
	}

	if err := relationPayload.Validate(); err != nil {
		// Error already wrapped by relation_models.RelationPayload.Validate; propagate it without wrapping again.
		return err
	}

	// PartitionKey = targetID pour centraliser les requêtes sur le shard de la cible.
	errQueue := redis.EnqueueDB(ctx, relationPayload.ID, input.TargetID, redis.EntityRelation, redisActionType, relationPayload, redis.TargetAll)
	if errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).TargetUserID(input.TargetID).Msg("follow_toggle_enqueue_failed")
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return errQueue
	}

	// ── ÉTAPE 6 : SYNCHRONISATION LIVE MULTI-APPAREILS & NOTIFICATIONS ──────
	wsPayload := map[string]any{
		"primary_id":   callerID,
		"secondary_id": input.TargetID,
		"state":        newRelationState,
		"action":       input.Action,
		"updated_at":   nowMs,
	}
	if errWS := realtime_service.DistributeToUsers(ctx, variables.NotificationRelationUpdated, wsPayload, []int64{callerID, input.TargetID}); errWS != nil {
		numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).TargetUserID(input.TargetID).Msg("follow_ws_distribute_failed")
	}

	if newRelationState == variables.RelationStateFollow && currentRelationState == variables.RelationStateNone {
		go func() {
			backgroundCtx := numan_log.DetachContext(ctx)
			errNotif := notification_service.DispatchNotification(backgroundCtx, input.TargetID, callerID, variables.EventRelationFollowed, callerID)
			if errNotif != nil {
				numan_log.Warn(backgroundCtx).Err(errNotif).TargetUserID(input.TargetID).Msg("follow_notification_dispatch_failed")
			}
		}()
	}

	return nil
}
