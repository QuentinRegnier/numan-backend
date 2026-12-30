package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var (
	passkeysSortCreatedAtDesc = bson.D{{Key: "created_at", Value: -1}}
	emptyPasskeyPayloads      = []two_factor_models.PasskeyPayload{}
)

// MongoLoadUserPasskeys charge toutes les Passkeys d'un utilisateur depuis MongoDB (Warm Storage L2).
func MongoLoadUserPasskeys(ctx context.Context, userID int64) ([]two_factor_models.PasskeyPayload, error) {
	if Passkeys == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Passkeys' is not initialized"),
		)
	}

	// Fast-path : décodage BSON brut direct sans map[string]any, pkg.ToStruct ni réflexion StructCodec.
	if Passkeys.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(ctx)
		defer cancel()

		opts := options.Find().SetSort(passkeysSortCreatedAtDesc).SetLimit(20)
		cursor, err := Passkeys.DB.Collection(Passkeys.Name).Find(reqCtx, bson.D{{Key: "user_id", Value: userID}}, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les données paginées (Storage L2).",
				numan_error.Errorf("échec Find paginé sur MongoDB (collection %s) : %w", Passkeys.Name, err),
			)
		}
		defer func() {
			if closeErr := cursor.Close(reqCtx); closeErr != nil {
				numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Passkeys.Name).Operation("load_user_passkeys").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		var res []two_factor_models.PasskeyPayload
		var byteArena []byte
		var strArena []string
		for cursor.Next(reqCtx) {
			if res == nil {
				res = make([]two_factor_models.PasskeyPayload, 0, 20)
				byteArena = make([]byte, 0, 1024)
				strArena = make([]string, 0, 32)
			}
			var p two_factor_models.PasskeyPayload
			if err := decodePasskeyPayloadFast(cursor.Current, &p, &byteArena, &strArena); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de traiter les passkeys.",
					err,
				)
			}
			res = append(res, p)
		}
		if err := cursor.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les passkeys.",
				err,
			)
		}
		if res == nil {
			return emptyPasskeyPayloads, nil
		}
		return res, nil
	}

	filter := map[string]any{"user_id": userID}
	sort := map[string]any{"created_at": -1}

	docs, err := Passkeys.GetPaginatedContext(ctx, filter, sort, 0, 20)
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
		return nil, err
	}

	res := make([]two_factor_models.PasskeyPayload, 0, len(docs))
	for _, doc := range docs {
		var p two_factor_models.PasskeyPayload
		if err := pkg.ToStruct(doc, &p); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les passkeys.",
				err,
			)
		}
		res = append(res, p)
	}
	return res, nil
}
