package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// MongoLoadTopCommentsByPosts récupère en une seule agrégation MongoDB ($topN) les meilleurs
// commentaires de plusieurs publications, triés par (score DESC, created_at ASC) exactement
// comme MongoLoadCommentsPaginated — décodage BSON direct sans map intermédiaire ni pkg.ToStruct.
func MongoLoadTopCommentsByPosts(ctx context.Context, postIDs []int64, limitPerPost int64) (map[int64][]comment_models.CommentPayload, error) {
	if Comments == nil || Comments.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Comments' is not initialized"),
		)
	}
	if len(postIDs) == 0 || limitPerPost <= 0 {
		return map[int64][]comment_models.CommentPayload{}, nil
	}

	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{
			"post_id":    bson.M{"$in": postIDs},
			"visibility": bson.M{"$ne": -1},
		}}},
		bson.D{{Key: "$group", Value: bson.M{
			"_id": "$post_id",
			"comments": bson.M{
				"$topN": bson.M{
					"n": limitPerPost,
					"sortBy": bson.D{
						{Key: "score", Value: -1},
						{Key: "created_at", Value: 1},
					},
					"output": "$$ROOT",
				},
			},
		}}},
	}

	cursor, err := Comments.DB.Collection(Comments.Name).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les commentaires en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := cursor.Close(ctx); closeErr != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Comments.Name).Operation("load_top_comments_by_posts").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	out := make(map[int64][]comment_models.CommentPayload, len(postIDs))
	for cursor.Next(ctx) {
		pid, list, err := decodeGroupedCommentsFast(cursor.Current)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les commentaires groupés.",
				err,
			)
		}
		out[pid] = list
	}
	if err := cursor.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur de lecture du curseur de commentaires.",
			err,
		)
	}
	return out, nil
}
