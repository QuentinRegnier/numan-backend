package mongo

import (
	"context"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// MongoGetMemberNoRecount récupère le payload du membre sans déclencher le CountDocuments de recalcul d'unread_count.
// À réserver strictement aux contrôles de rôle/d'accès qui ne réhydratent pas le membre en L1.
func MongoGetMemberNoRecount(ctx context.Context, convID int64, userID int64) (member_models.MemberPayload, error) {
	return mongoGetMemberInternal(ctx, convID, userID, false)
}

// MongoGetMember récupère le payload complet d'un membre avec le Smart Fallback (Retard BDD)
func MongoGetMember(ctx context.Context, convID int64, userID int64) (member_models.MemberPayload, error) {
	return mongoGetMemberInternal(ctx, convID, userID, true)
}

func mongoGetMemberInternal(ctx context.Context, convID int64, userID int64, recountUnread bool) (member_models.MemberPayload, error) {
	var mem member_models.MemberPayload

	if Members == nil || (recountUnread && Messages == nil) {
		return mem, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collections 'Members' or 'Messages' are not initialized"),
		)
	}

	filter := bson.M{"conversation_id": convID, "user_id": userID}
	if Members.DB != nil {
		if err := Members.DB.Collection(Members.Name).FindOne(ctx, filter).Decode(&mem); err != nil {
			if numan_error.Is(err, mongo.ErrNoDocuments) {
				return mem, numan_error.NewNotFound(
					numan_error.CodeNotFound,
					"Membre introuvable (Storage L2).",
					numan_error.Errorf("member with user ID %d in conversation %d was not found in Warm Storage (L2)", userID, convID),
				)
			}
			return mem, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les données du membre.",
				err,
			)
		}
	} else {
		docs, err := Members.GetContext(ctx, filter, nil)
		if err != nil {
			// Error already wrapped by Collection.Get; propagate it without wrapping again.
			return mem, err
		}

		if len(docs) == 0 {
			return mem, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Membre introuvable (Storage L2).",
				numan_error.Errorf("member with user ID %d in conversation %d was not found in Warm Storage (L2)", userID, convID),
			)
		}

		if err := pkg.ToStruct(docs[0], &mem); err != nil {
			return mem, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les données du membre.",
				err,
			)
		}
	}

	if !recountUnread {
		return mem, nil
	}

	// SMART RE-COUNT : Si le compteur est à 0 ou qu'on a plus de 5s de retard
	if mem.UnreadCount == 0 || time.Since(domain.MillisToTime(mem.UpdatedAt)) > 5*time.Second {
		countFilter := map[string]any{
			"conversation_id": convID,
			"sender_id":       map[string]any{"$ne": userID},
			"created_at":      map[string]any{"$gt": mem.UpdatedAt}, // Strictement après la dernière sauvegarde
		}

		if Messages.DB != nil {
			realUnread, errCount := Messages.DB.Collection(Messages.Name).CountDocuments(ctx, countFilter)
			if errCount != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Messages.Name).Operation("count_unread_messages").ConversationID(convID).TargetUserID(userID).Err(errCount).Msg("mongo_unread_recount_failed")
			} else {
				mem.UnreadCount += int(realUnread)
			}
		}
	}

	return mem, nil
}
