package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	mongodrv "go.mongodb.org/mongo-driver/mongo"
)

func MongoLoadSession(ctx context.Context, ID int64, FirebaseInstallationID string, MasterToken string, CurrentSecret string) (auth_models.SessionsPayload, error) {
	var s auth_models.SessionsPayload

	if Sessions == nil {
		return s, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Sessions' is not initialized"),
		)
	}

	// Construction du filtre de recherche (uniquement les valeurs valides) sans map sur le fast-path.
	var filterBuf [4]bson.E
	filterDoc := filterBuf[:0]

	if ID != -1 && ID != 0 {
		filterDoc = append(filterDoc, bson.E{Key: "user_id", Value: ID})
	}
	if FirebaseInstallationID != "" {
		filterDoc = append(filterDoc, bson.E{Key: "firebase_installation_id", Value: FirebaseInstallationID})
	}
	if MasterToken != "" {
		filterDoc = append(filterDoc, bson.E{Key: "master_token", Value: MasterToken})
	}
	if CurrentSecret != "" {
		filterDoc = append(filterDoc, bson.E{Key: "current_secret", Value: CurrentSecret})
	}

	if len(filterDoc) == 0 {
		return s, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Critères de recherche invalides.",
			numan_error.New("no valid search criteria provided to load session"),
		)
	}

	// Fast-path : FindOne + décodage BSON direct sans cursor cur.All, []map[string]any ni pkg.ToStruct.
	if Sessions.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(ctx)
		defer cancel()

		if err := Sessions.DB.Collection(Sessions.Name).FindOne(reqCtx, filterDoc).Decode(&s); err != nil {
			if err == mongodrv.ErrNoDocuments {
				return s, numan_error.NewNotFound(
					numan_error.CodeNotFound,
					"Session introuvable (Storage L2).",
					numan_error.New("session was not found in Warm Storage (L2)"),
				)
			}
			return s, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les données de session.",
				err,
			)
		}
		return s, nil
	}

	filter := make(map[string]any, len(filterDoc))
	for _, e := range filterDoc {
		filter[e.Key] = e.Value
	}

	docs, err := Sessions.GetContext(ctx, filter, nil)
	if err != nil {
		// Error already wrapped by Collection.Get; propagate it without wrapping again.
		return s, err
	}

	if len(docs) == 0 {
		return s, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Session introuvable (Storage L2).",
			numan_error.New("session was not found in Warm Storage (L2)"),
		)
	}

	if err := pkg.ToStruct(docs[0], &s); err != nil {
		return s, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les données de session.",
			err,
		)
	}

	return s, nil
}
