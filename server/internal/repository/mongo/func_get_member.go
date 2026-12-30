package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// MongoGetMemberNoRecount récupère le payload du membre directement depuis messaging.members
// sans aucune agrégation ni COUNT sur messaging.messages.
func MongoGetMemberNoRecount(ctx context.Context, convID int64, userID int64) (member_models.MemberPayload, error) {
	return mongoGetMemberInternal(ctx, convID, userID)
}

// MongoGetMember récupère le payload complet d'un membre directement depuis messaging.members
// (zéro COUNT / agrégation sur messaging.messages — les compteurs sont maintenus en L1/Write-Behind).
func MongoGetMember(ctx context.Context, convID int64, userID int64) (member_models.MemberPayload, error) {
	return mongoGetMemberInternal(ctx, convID, userID)
}

func mongoGetMemberInternal(ctx context.Context, convID int64, userID int64) (member_models.MemberPayload, error) {
	var mem member_models.MemberPayload

	if Members == nil {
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

	return mem, nil
}

// MongoGetMembersBatchForUser récupère en 1 requête MongoDB ($in) tous les membres d'un utilisateur
// pour un lot de conversations (zéro COUNT / agrégation sur messaging.messages).
func MongoGetMembersBatchForUser(ctx context.Context, userID int64, convIDs []int64) (map[int64]member_models.MemberPayload, error) {
	if len(convIDs) == 0 {
		return map[int64]member_models.MemberPayload{}, nil
	}
	if len(convIDs) == 1 {
		m, err := MongoGetMember(ctx, convIDs[0], userID)
		if err != nil {
			if appErr, ok := numan_error.AsAppError(err); ok && appErr.HTTPStatus == http.StatusNotFound {
				return map[int64]member_models.MemberPayload{}, nil
			}
			return nil, err
		}
		return map[int64]member_models.MemberPayload{m.ConversationID: m}, nil
	}

	if Members == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Members' is not initialized"),
		)
	}

	out := make(map[int64]member_models.MemberPayload, len(convIDs))

	if Members.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(ctx)
		defer cancel()

		filter := bson.D{
			{Key: "user_id", Value: userID},
			{Key: "conversation_id", Value: bson.D{{Key: "$in", Value: convIDs}}},
		}
		cur, err := Members.DB.Collection(Members.Name).Find(reqCtx, filter)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les données des membres en lot.",
				err,
			)
		}
		defer func() { _ = cur.Close(reqCtx) }()

		for cur.Next(reqCtx) {
			var mem member_models.MemberPayload
			if errDec := cur.Decode(&mem); errDec != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de décoder les données du membre.",
					errDec,
				)
			}
			out[mem.ConversationID] = mem
		}
		if errCur := cur.Err(); errCur != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible d'itérer sur les membres en lot.",
				errCur,
			)
		}

		return out, nil
	}

	// Repli FakeMongo (tests unitaires sans driver DB réel)
	filter := map[string]any{
		"user_id":         userID,
		"conversation_id": map[string]any{"$in": convIDs},
	}
	docs, err := Members.GetContext(ctx, filter, nil)
	if err != nil {
		return nil, err
	}
	for _, doc := range docs {
		var mem member_models.MemberPayload
		if errConv := pkg.ToStruct(doc, &mem); errConv != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les données du membre.",
				errConv,
			)
		}
		out[mem.ConversationID] = mem
	}
	return out, nil
}
