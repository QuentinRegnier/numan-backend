package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
)

// MongoLoadMembersByIDsBatch récupère en une seule requête MongoDB ($in) un lot de membres
// d'une conversation directement depuis messaging.members (zéro COUNT / agrégation sur messaging.messages).
func MongoLoadMembersByIDsBatch(ctx context.Context, convID int64, userIDs []int64) (map[int64]member_models.MemberPayload, error) {
	if len(userIDs) == 0 {
		return map[int64]member_models.MemberPayload{}, nil
	}
	if Members == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Members' is not initialized"),
		)
	}

	if len(userIDs) == 1 {
		m, err := MongoGetMember(ctx, convID, userIDs[0])
		if err != nil {
			if appErr, ok := numan_error.AsAppError(err); ok && appErr.HTTPStatus == http.StatusNotFound {
				return map[int64]member_models.MemberPayload{}, nil
			}
			return nil, err
		}
		return map[int64]member_models.MemberPayload{m.UserID: m}, nil
	}

	filter := bson.M{
		"conversation_id": convID,
		"user_id":         bson.M{"$in": userIDs},
	}

	var loaded []member_models.MemberPayload
	if Members.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(ctx)
		defer cancel()

		cur, err := Members.DB.Collection(Members.Name).Find(reqCtx, filter)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les données des membres.",
				err,
			)
		}
		defer func() {
			if closeErr := cur.Close(reqCtx); closeErr != nil {
				numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Members.Name).Operation("find_members_batch").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		loaded = make([]member_models.MemberPayload, 0, len(userIDs))
		if err := cur.All(reqCtx, &loaded); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les données des membres.",
				err,
			)
		}

		if len(loaded) == 0 {
			return map[int64]member_models.MemberPayload{}, nil
		}
	} else {
		docs, err := Members.GetContext(ctx, filter, nil)
		if err != nil {
			// Error already wrapped by Collection.GetContext; propagate it without wrapping again.
			return nil, err
		}
		if len(docs) == 0 {
			return map[int64]member_models.MemberPayload{}, nil
		}
		loaded = make([]member_models.MemberPayload, 0, len(docs))
		for _, doc := range docs {
			var m member_models.MemberPayload
			if err := pkg.ToStruct(doc, &m); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de charger les données des membres.",
					err,
				)
			}
			loaded = append(loaded, m)
		}
	}

	out := make(map[int64]member_models.MemberPayload, len(loaded))
	for _, m := range loaded {
		if m.ID != 0 {
			out[m.UserID] = m
		}
	}
	return out, nil
}
