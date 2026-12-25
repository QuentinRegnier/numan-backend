package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func MongoLoadMembersByRolePaginated(convID int64, role int, limit int64, offset int64) ([]member_models.MemberPayload, error) {
	return MongoLoadMembersByRolePaginatedContext(context.Background(), convID, role, limit, offset)
}

func MongoLoadMembersByRolePaginatedContext(ctx context.Context, convID int64, role int, limit int64, offset int64) ([]member_models.MemberPayload, error) {
	if Members == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Members' is not initialized"),
		)
	}

	filter := bson.M{"conversation_id": convID, "role": role}

	// Fast-path : décodage BSON direct sans map[string]any ni pkg.ToStruct.
	if Members.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(ctx)
		defer cancel()

		opts := options.Find().
			SetSort(bson.D{{Key: "joined_at", Value: -1}}).
			SetSkip(offset).
			SetLimit(limit)
		cur, err := Members.DB.Collection(Members.Name).Find(reqCtx, filter, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les données paginées (Storage L2).",
				numan_error.Errorf("échec Find paginé sur MongoDB (collection %s) : %w", Members.Name, err),
			)
		}
		defer func() {
			if closeErr := cur.Close(reqCtx); closeErr != nil {
				numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Members.Name).Operation("find_paginated").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		members := make([]member_models.MemberPayload, 0, min(limit, 128))
		if err := cur.All(reqCtx, &members); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les membres.",
				err,
			)
		}
		return members, nil
	}

	sort := bson.M{"joined_at": -1} // Du plus récent au plus ancien

	docs, err := Members.GetPaginatedContext(ctx, filter, sort, offset, limit)
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
		return nil, err
	}

	members := make([]member_models.MemberPayload, 0, len(docs))
	for _, doc := range docs {
		var m member_models.MemberPayload
		if err := pkg.ToStruct(doc, &m); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les membres.",
				err,
			)
		}
		members = append(members, m)
	}
	return members, nil
}
