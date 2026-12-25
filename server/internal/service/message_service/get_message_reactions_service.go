package message_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION DÉTAILLÉE DES RÉACTIONS D'UN MESSAGE
// ############################################################################

// GetMessageReactions exécute le Slow Path pour récupérer la liste paginée et détaillée
// des utilisateurs ayant réagi à un message spécifique (UI Bottom Sheet).
func GetMessageReactions(ctx context.Context, callerID int64, input message_models.GetMessageReactionsInput) (message_models.GetMessageReactionsOutput, error) {
	if callerID <= 0 {
		return message_models.GetMessageReactionsOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return message_models.GetMessageReactionsOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS AU MESSAGE (ZERO-TRUST) ──────────────────

	// Le service de sécurité s'occupe de renvoyer CodeNotFound ou CodeForbidden si nécessaire
	_, errSecurity := security_service.LeftMessage(ctx, input.MessageID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMessage; propagate it without wrapping again.
		return message_models.GetMessageReactionsOutput{}, errSecurity
	}

	var messageReactions []message_models.MessageReactionPayload

	// ── ÉTAPE 2 : RÉCUPÉRATION DES RÉACTIONS (L2 -> L3) ─────────────────────

	// TENTATIVE L2 (MongoDB - Warm Storage)
	reactionsFromMongo, errMongo := mongo.MongoGetMessageReactionsPaginated(ctx, input.MessageID, int64(input.Limit), int64(input.Offset))
	if errMongo == nil && len(reactionsFromMongo) > 0 {
		messageReactions = reactionsFromMongo
	} else {
		// FALLBACK ABSOLU L3 (PostgreSQL - Cold Storage)
		reactionsFromPostgres, errPg := postgres.FuncGetMessageReactionsPaginated(ctx, input.MessageID, input.BeforeCreatedAt, input.BeforeID, input.Limit)
		if errPg != nil {
			// Error already wrapped by postgres.FuncGetMessageReactionsPaginated; propagate it without wrapping again.
			return message_models.GetMessageReactionsOutput{}, errPg
		}

		messageReactions = reactionsFromPostgres

		// AUTO-GUÉRISON L3 -> L2 groupée (1 goroutine + 1 pipeline EnqueueDBBatch)
		if len(messageReactions) > 0 {
			l2Items := make([]redis.EnqueueItem, len(messageReactions))
			for i, react := range messageReactions {
				l2Items[i] = redis.EnqueueItem{
					ID:           react.ID,
					PartitionKey: react.MessageID,
					Entity:       redis.EntityMessageReaction,
					Action:       redis.ActionUpdate,
					Data:         react,
					Target:       redis.TargetMongo,
				}
			}
			go func(items []redis.EnqueueItem) {
				bgCtx := numan_log.DetachContext(ctx)
				if errSync := redis.EnqueueDBBatch(bgCtx, items); errSync != nil {
					numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).MessageID(input.MessageID).Count(len(items)).Action(numan_log.ActionSync).Msg("message_reactions_mongo_rehydrate_batch_enqueue_failed")
				}
			}(l2Items)
		}
	}

	// ── ÉTAPE 3 : HYDRATATION EN CASCADE (SPEED CACHE & DOMAINE MÉDIA) ──────

	userReactionViews := make([]message_models.UserReactionView, 0, len(messageReactions))
	if len(messageReactions) > 0 {
		userIDs := make([]int64, len(messageReactions))
		for i, reactionPayload := range messageReactions {
			userIDs[i] = reactionPayload.UserID
		}

		// Batch parallèle : profils utilisateurs (L1 -> L2 -> L3) + présence en ligne (L1)
		var (
			usersLite   []lite_models.UserLiteRequest
			usersOK     []bool
			onlineFlags []bool
			wgHydrate   sync.WaitGroup
		)
		wgHydrate.Add(2)
		go func() {
			defer wgHydrate.Done()
			usersLite, usersOK = cache_service.GetUsersLiteSlice(ctx, userIDs)
		}()
		go func() {
			defer wgHydrate.Done()
			onlineFlags = cache_service.AreUsersOnlineSlice(ctx, userIDs)
		}()
		wgHydrate.Wait()

		// Batch avatars (1 MGET L1 -> 1 Mongo $in -> 1 PG ANY)
		avatarReqs := make([]media_service.AvatarMediaRequest, 0, len(messageReactions))
		avatarSlotByIdx := make([]int, len(messageReactions))
		for i, reactionPayload := range messageReactions {
			avatarSlotByIdx[i] = -1
			if usersOK[i] && usersLite[i].ProfilePictureID > 0 {
				avatarSlotByIdx[i] = len(avatarReqs)
				avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
					MediaID:  usersLite[i].ProfilePictureID,
					AuthorID: reactionPayload.UserID,
				})
			}
		}

		var avatarViews []media_models.MediaView
		var avatarErrs []error
		if len(avatarReqs) > 0 {
			avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		}

		for i, reactionPayload := range messageReactions {
			if !usersOK[i] {
				continue
			}

			var userAvatarView media_models.MediaView
			if slot := avatarSlotByIdx[i]; slot >= 0 && slot < len(avatarErrs) && avatarErrs[slot] == nil {
				userAvatarView = avatarViews[slot]
			}

			userReactionViews = append(userReactionViews, message_models.UserReactionView{
				User: auth_models.UserLiteView{
					User:     usersLite[i],
					Avatar:   userAvatarView,
					IsOnline: onlineFlags[i],
				},
				Reaction: reactionPayload.Reaction,
			})
		}
	}

	return message_models.GetMessageReactionsOutput{
		MessageID: input.MessageID,
		Reactions: userReactionViews,
	}, nil
}
