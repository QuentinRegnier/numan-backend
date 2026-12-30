package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// UserTrustAndGradeDoc représente la projection minimale (id, trust_score, grade, banned)
// utilisée par le moteur de signalement/modération sans charger UserSettings ni les champs profil complets.
type UserTrustAndGradeDoc struct {
	ID         int64   `bson:"id"`
	TrustScore float64 `bson:"trust_score"`
	Grade      int     `bson:"grade"`
	Banned     bool    `bson:"banned"`
}

func decodeUserTrustAndGradeFast(raw bson.Raw, out *UserTrustAndGradeDoc) error {
	*out = UserTrustAndGradeDoc{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ID = v
			return ok
		case "trust_score":
			v, ok := decodeBSONFloat64Val(typ, val)
			out.TrustScore = v
			return ok
		case "grade":
			v, ok := decodeBSONIntVal(typ, val)
			out.Grade = v
			return ok
		case "banned":
			v, ok := decodeBSONBoolVal(typ, val)
			out.Banned = v
			return ok
		}
		return true
	})
	if ok {
		return nil
	}
	*out = UserTrustAndGradeDoc{}
	return bson.Unmarshal(raw, out)
}

// MongoLoadUsersTrustAndGradeByIDs charge en 1 seule requête MongoDB ($in + projection 4 champs)
// le TrustScore, le Grade et le statut Banned d'un lot d'utilisateurs (L2 fallback).
func MongoLoadUsersTrustAndGradeByIDs(ctx context.Context, userIDs []int64) (map[int64]UserTrustAndGradeDoc, error) {
	if len(userIDs) == 0 {
		return map[int64]UserTrustAndGradeDoc{}, nil
	}
	if Users == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Users' is not initialized"),
		)
	}

	if Users.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(ctx)
		defer cancel()

		opts := options.Find().SetProjection(bson.D{
			{Key: "id", Value: 1},
			{Key: "trust_score", Value: 1},
			{Key: "grade", Value: 1},
			{Key: "banned", Value: 1},
			{Key: "_id", Value: 0},
		})
		cur, err := Users.DB.Collection(Users.Name).Find(reqCtx, bson.D{{Key: "id", Value: bson.D{{Key: "$in", Value: userIDs}}}}, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les scores de confiance en lot.",
				err,
			)
		}
		defer func() {
			if closeErr := cur.Close(reqCtx); closeErr != nil {
				numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Users.Name).Operation("find_users_trust_by_ids").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		out := make(map[int64]UserTrustAndGradeDoc, len(userIDs))
		for cur.Next(reqCtx) {
			var d UserTrustAndGradeDoc
			if err := decodeUserTrustAndGradeFast(cur.Current, &d); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de décoder les scores de confiance en lot.",
					err,
				)
			}
			if d.ID > 0 {
				out[d.ID] = d
			}
		}
		if err := cur.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les scores de confiance en lot.",
				err,
			)
		}
		return out, nil
	}

	// Fallback compatible avec les fakes unitaires (Users.DB == nil)
	docs, err := Users.GetContext(ctx, bson.M{"id": bson.M{"$in": userIDs}}, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]UserTrustAndGradeDoc, len(docs))
	for _, doc := range docs {
		raw, errMarshal := bson.Marshal(doc)
		if errMarshal != nil {
			continue
		}
		var d UserTrustAndGradeDoc
		if errDec := bson.Unmarshal(raw, &d); errDec == nil && d.ID > 0 {
			out[d.ID] = d
		}
	}
	return out, nil
}

// MongoLoadMediaByIDsAllVis charge en 1 requête MongoDB ($in) un lot de médias quel que soit
// leur état de visibilité (Pending, Public, Quarantaine), aligné avec postgres.FuncLoadMediaBatch.
func MongoLoadMediaByIDsAllVis(ctx context.Context, mediaIDs []int64) (map[int64]media_models.MediaPayload, error) {
	if len(mediaIDs) == 0 {
		return map[int64]media_models.MediaPayload{}, nil
	}
	if Media == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Media' is not initialized"),
		)
	}

	if Media.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(ctx)
		defer cancel()

		cur, err := Media.DB.Collection(Media.Name).Find(reqCtx, bson.D{{Key: "id", Value: bson.D{{Key: "$in", Value: mediaIDs}}}})
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les médias en lot (Storage L2).",
				err,
			)
		}
		defer func() {
			if closeErr := cur.Close(reqCtx); closeErr != nil {
				numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Media.Name).Operation("load_media_all_vis").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		out := make(map[int64]media_models.MediaPayload, len(mediaIDs))
		for cur.Next(reqCtx) {
			var m media_models.MediaPayload
			if err := decodeMediaPayloadFast(cur.Current, &m); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de décoder les médias en lot (Storage L2).",
					err,
				)
			}
			if m.ID > 0 {
				out[m.ID] = m
			}
		}
		if err := cur.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les médias en lot (Storage L2).",
				err,
			)
		}
		return out, nil
	}

	// Fallback compatible avec les fakes unitaires (Media.DB == nil)
	docs, err := Media.GetContext(ctx, bson.M{"id": bson.M{"$in": mediaIDs}}, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]media_models.MediaPayload, len(docs))
	for _, doc := range docs {
		var m media_models.MediaPayload
		if errDec := cursorDocToMedia(doc, &m); errDec == nil && m.ID > 0 {
			out[m.ID] = m
		}
	}
	return out, nil
}
