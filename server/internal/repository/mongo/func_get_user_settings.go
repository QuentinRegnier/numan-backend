package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
	mongodrv "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// UserLiteSettingsDoc contient uniquement les sous-champs de user_settings nécessaires à UserLiteRequest.
type UserLiteSettingsDoc struct {
	UserID            int64                                          `bson:"user_id"`
	Privacy           user_settings_models.PrivacySettings           `bson:"privacy"`
	DisplayAndContent user_settings_models.DisplayAndContentSettings `bson:"display_and_content"`
}

// MongoLoadUserLiteSettingsByUserIDs charge en 1 requête MongoDB ($in) avec projection minimale
// uniquement {user_id, privacy, display_and_content.language} (sans notifications ni vecteurs télémétriques 224D).
func MongoLoadUserLiteSettingsByUserIDs(ctx context.Context, userIDs []int64) ([]UserLiteSettingsDoc, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	if UserSettings == nil || UserSettings.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'UserSettings' is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	opts := options.Find().SetProjection(bson.D{
		{Key: "user_id", Value: 1},
		{Key: "privacy", Value: 1},
		{Key: "display_and_content.language", Value: 1},
		{Key: "_id", Value: 0},
	})
	cur, err := UserSettings.DB.Collection(UserSettings.Name).Find(reqCtx, bson.D{{Key: "user_id", Value: bson.D{{Key: "$in", Value: userIDs}}}}, opts)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les paramètres allégés en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(UserSettings.Name).Operation("find_lite_settings_by_user_ids").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	results := make([]UserLiteSettingsDoc, 0, len(userIDs))
	for cur.Next(reqCtx) {
		var d UserLiteSettingsDoc
		if err := decodeUserLiteSettingsDocFast(cur.Current, &d); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les paramètres allégés en lot.",
				err,
			)
		}
		results = append(results, d)
	}
	if err := cur.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder les paramètres allégés en lot.",
			err,
		)
	}
	return results, nil
}

// MongoGetUserSettings récupère les paramètres d'un utilisateur avec décodage BSON direct.
func MongoGetUserSettings(ctx context.Context, userID int64) (user_settings_models.UserSettingsPayload, bool, error) {
	if UserSettings == nil || UserSettings.DB == nil {
		return user_settings_models.UserSettingsPayload{}, false, nil
	}
	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	var payload user_settings_models.UserSettingsPayload
	raw, err := UserSettings.DB.Collection(UserSettings.Name).FindOne(reqCtx, bson.D{{Key: "user_id", Value: userID}}).Raw()
	if err != nil {
		if numan_error.Is(err, mongodrv.ErrNoDocuments) {
			return user_settings_models.UserSettingsPayload{}, false, nil
		}
		return user_settings_models.UserSettingsPayload{}, false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les paramètres utilisateur (Storage L2).",
			err,
		)
	}
	if err := decodeUserSettingsPayloadFast(raw, &payload); err != nil {
		return user_settings_models.UserSettingsPayload{}, false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder les paramètres utilisateur (Storage L2).",
			err,
		)
	}
	return payload, true, nil
}

// MongoLoadUserSettingsByUserIDs charge un lot de paramètres utilisateur en 1 requête MongoDB ($in) avec décodage BSON direct.
func MongoLoadUserSettingsByUserIDs(ctx context.Context, userIDs []int64) ([]user_settings_models.UserSettingsPayload, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	if UserSettings == nil || UserSettings.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'UserSettings' is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	cur, err := UserSettings.DB.Collection(UserSettings.Name).Find(reqCtx, bson.D{{Key: "user_id", Value: bson.D{{Key: "$in", Value: userIDs}}}})
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les paramètres utilisateur en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(UserSettings.Name).Operation("find_batch_by_user_ids").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	results := make([]user_settings_models.UserSettingsPayload, 0, len(userIDs))
	for cur.Next(reqCtx) {
		var p user_settings_models.UserSettingsPayload
		if err := decodeUserSettingsPayloadFast(cur.Current, &p); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les paramètres utilisateur en lot.",
				err,
			)
		}
		results = append(results, p)
	}
	if err := cur.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder les paramètres utilisateur en lot.",
			err,
		)
	}
	return results, nil
}
