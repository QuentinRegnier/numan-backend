package cache_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/realtime_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ResolveInteractionRevFloor récupère le plancher durable de révision si L1 Redis a été évincé.
// Empêche toute réinitialisation de interactions_rev à 0 après perte/redémarrage Redis (NL-7 §4.2).
func ResolveInteractionRevFloor(ctx context.Context, userID int64) int64 {
	if _, found, err := redis.GetInteractionCurrentRevL1(ctx, userID); err == nil && found {
		return 0 // L1 est chaud : le script Lua lit la valeur courante directement.
	}
	if pgInfra.ReadDB() != nil {
		revs, found, errPg := postgres.FuncGetUserDomainRevisions(ctx, userID)
		if errPg == nil && found && revs.InteractionsRev > 0 {
			return revs.InteractionsRev
		}
	}
	return 0
}

// RecordInteractionEventAndBroadcast attribue atomiquement une révision monotone dans Redis Core,
// ajoute l'événement dans la FIFO bornée, garantit l'idempotence client_mutation_id, synchronise
// DomainRevisions (NL-11), enfile la persistance Write-Behind (MongoDB + PostgreSQL) et diffuse
// l'événement live WSEnvelope aux autres appareils connectés (NL-7).
func RecordInteractionEventAndBroadcast(
	ctx context.Context,
	userID int64,
	opCode int16,
	postID int64,
	clientMutationID string,
) (sync_models.InteractionMutationResponse, error) {
	nowMs := domain.NowMillis()
	floor := ResolveInteractionRevFloor(ctx, userID)

	res, errAppend := redis.AppendInteractionEventAtomic(ctx, userID, opCode, postID, nowMs, clientMutationID, floor)
	if errAppend != nil {
		if errAppend == redis.ErrInteractionMutationConflict {
			return sync_models.InteractionMutationResponse{}, numan_error.NewConflict(
				numan_error.CodeConflict,
				"L'identifiant de mutation a déjà été utilisé pour une autre opération ou publication.",
				errAppend,
			)
		}
		return sync_models.InteractionMutationResponse{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'enregistrer la mutation dans le journal d'interactions.",
			errAppend,
		)
	}

	opName := variables.InteractionOpName(opCode)
	if res.Replayed {
		return sync_models.InteractionMutationResponse{
			Success:         true,
			InteractionsRev: res.NewRev,
			Operation:       opName,
			PostID:          postID,
			Replayed:        true,
		}, nil
	}

	// Synchronise le compteur de révision de domaine NL-11 (CAS monotone Tier 1 Core).
	_, _ = redis.CASSetDomainRevisionL1(ctx, "user:"+itoaInt64(userID), DomainRevInteractions, res.NewRev)

	// Write-Behind vers L2 MongoDB + L3 PostgreSQL (erreur JAMAIS avalée silencieusement, sans double-wrap).
	if errQ := redis.EnqueueDB(ctx, res.NewRev, userID, redis.EntityInteractionEvent, redis.ActionCreate, res.Event, redis.TargetAll); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).TargetUserID(userID).PostID(postID).Msg("interaction_event_enqueue_failed")
		return sync_models.InteractionMutationResponse{}, errQ
	}

	// Diffusion live multi-appareils via l'enveloppe universelle WSEnvelope (mode `data`, best-effort).
	env, errEnv := realtime_models.NewDataEnvelope(variables.WSEventInteractionUpdated, map[string]any{
		"op":      opName,
		"post_id": itoaInt64(postID),
	})
	if errEnv == nil {
		env.Domain = realtime_models.WSDomainInteractions
		env.Mode = realtime_models.WSModeData
		env.ResourceID = postID
		env.Revision = res.NewRev
		env.PrevRevision = res.PrevRev
		if errWS := realtime_service.DistributeEnvelopeToUser(ctx, env, userID); errWS != nil {
			numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).TargetUserID(userID).Msg("interaction_event_ws_broadcast_failed")
		}
	}

	return sync_models.InteractionMutationResponse{
		Success:         true,
		InteractionsRev: res.NewRev,
		Operation:       opName,
		PostID:          postID,
	}, nil
}

func itoaInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
