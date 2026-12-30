package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MongoLoadUsersByIDs charge un lot d'utilisateurs en 1 requête MongoDB ($in) avec décodage BSON direct.
func MongoLoadUsersByIDs(ctx context.Context, userIDs []int64) ([]auth_models.UserPayload, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	if Users == nil || Users.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Users' is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	cur, err := Users.DB.Collection(Users.Name).Find(reqCtx, bson.D{{Key: "id", Value: bson.D{{Key: "$in", Value: userIDs}}}})
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les utilisateurs en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Users.Name).Operation("find_batch_by_ids").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	users := make([]auth_models.UserPayload, 0, len(userIDs))
	for cur.Next(reqCtx) {
		var u auth_models.UserPayload
		if err := decodeUserPayloadFast(cur.Current, &u); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les utilisateurs en lot.",
				err,
			)
		}
		users = append(users, u)
	}
	if err := cur.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder les utilisateurs en lot.",
			err,
		)
	}
	return users, nil
}

// MongoLoadUsernamesByIDs charge uniquement (id, username) en projection minimale ($in).
func MongoLoadUsernamesByIDs(ctx context.Context, userIDs []int64) (map[int64]string, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	if Users == nil || Users.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Users' is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	cur, err := Users.DB.Collection(Users.Name).Find(
		reqCtx,
		bson.M{"id": bson.M{"$in": userIDs}},
		options.Find().SetProjection(bson.D{{Key: "id", Value: 1}, {Key: "username", Value: 1}}),
	)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les noms d'utilisateur en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Users.Name).Operation("find_usernames_by_ids").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	var docs []struct {
		ID       int64  `bson:"id"`
		Username string `bson:"username"`
	}
	if err := cur.All(reqCtx, &docs); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder les noms d'utilisateur en lot.",
			err,
		)
	}

	res := make(map[int64]string, len(docs))
	for _, d := range docs {
		if d.Username != "" {
			res[d.ID] = d.Username
		}
	}
	return res, nil
}

// UserIdentityDoc représente la projection minimale (id, username, profile_picture_id) pour l'hydratation
// des auteurs de posts, commentaires et expéditeurs de messages sans charger UserSettings ni UserPayload complet.
type UserIdentityDoc struct {
	ID               int64  `bson:"id"`
	Username         string `bson:"username"`
	ProfilePictureID int64  `bson:"profile_picture_id"`
}

// MongoLoadUserIdentitiesByIDs charge en 1 requête MongoDB ($in) uniquement {id, username, profile_picture_id}.
func MongoLoadUserIdentitiesByIDs(ctx context.Context, userIDs []int64) (map[int64]UserIdentityDoc, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	if Users == nil || Users.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Users' is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	cur, err := Users.DB.Collection(Users.Name).Find(
		reqCtx,
		bson.D{{Key: "id", Value: bson.D{{Key: "$in", Value: userIDs}}}},
		options.Find().SetProjection(bson.D{
			{Key: "id", Value: 1},
			{Key: "username", Value: 1},
			{Key: "profile_picture_id", Value: 1},
			{Key: "_id", Value: 0},
		}),
	)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les identités utilisateur en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Users.Name).Operation("find_identities_by_ids").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	res := make(map[int64]UserIdentityDoc, len(userIDs))
	for cur.Next(reqCtx) {
		var d UserIdentityDoc
		if err := decodeUserIdentityFast(cur.Current, &d); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les identités utilisateur en lot.",
				err,
			)
		}
		if d.ID > 0 {
			res[d.ID] = d
		}
	}
	if err := cur.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder les identités utilisateur en lot.",
			err,
		)
	}
	return res, nil
}

// UserLiteRawDoc représente la projection minimale de auth.users nécessaire à la construction de UserLiteRequest.
type UserLiteRawDoc struct {
	ID                      int64                  `bson:"id"`
	Username                string                 `bson:"username"`
	FirstName               string                 `bson:"first_name"`
	LastName                string                 `bson:"last_name"`
	ProfilePictureID        int64                  `bson:"profile_picture_id"`
	Bio                     string                 `bson:"bio"`
	Grade                   int                    `bson:"grade"`
	TrustScore              float64                `bson:"trust_score"`
	ModeratorTrustScore     float64                `bson:"moderator_trust_score"`
	BlameCount              int                    `bson:"blame_count"`
	QuarantinePostsApproved int                    `bson:"quarantine_posts_approved"`
	Badges                  lite_models.UserBadges `bson:"badges"`
	Desactivated            bool                   `bson:"desactivated"`
	Banned                  bool                   `bson:"banned"`
}

// MongoLoadUsersLiteByIDs charge en 1 requête MongoDB ($in) uniquement les champs nécessaires à UserLiteRequest
// (sans password_hash, totp_secret, email, phone, location, school, work, ban_reason, etc.).
func MongoLoadUsersLiteByIDs(ctx context.Context, userIDs []int64) ([]UserLiteRawDoc, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	if Users == nil || Users.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Users' is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	opts := options.Find().SetProjection(bson.D{
		{Key: "id", Value: 1},
		{Key: "username", Value: 1},
		{Key: "first_name", Value: 1},
		{Key: "last_name", Value: 1},
		{Key: "profile_picture_id", Value: 1},
		{Key: "bio", Value: 1},
		{Key: "grade", Value: 1},
		{Key: "trust_score", Value: 1},
		{Key: "moderator_trust_score", Value: 1},
		{Key: "blame_count", Value: 1},
		{Key: "quarantine_posts_approved", Value: 1},
		{Key: "badges", Value: 1},
		{Key: "desactivated", Value: 1},
		{Key: "banned", Value: 1},
		{Key: "_id", Value: 0},
	})
	cur, err := Users.DB.Collection(Users.Name).Find(reqCtx, bson.D{{Key: "id", Value: bson.D{{Key: "$in", Value: userIDs}}}}, opts)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les profils allégés en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Users.Name).Operation("find_users_lite_by_ids").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	docs := make([]UserLiteRawDoc, 0, len(userIDs))
	for cur.Next(reqCtx) {
		var d UserLiteRawDoc
		if err := decodeUserLiteRawFast(cur.Current, &d); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les profils allégés en lot.",
				err,
			)
		}
		docs = append(docs, d)
	}
	if err := cur.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder les profils allégés en lot.",
			err,
		)
	}
	return docs, nil
}

func MongoLoadUser(ctx context.Context, ID int64, Username string, Email string, Phone string) (auth_models.UserPayload, error) {
	var u auth_models.UserPayload

	if Users == nil {
		return u, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Users' is not initialized"),
		)
	}

	// Construction du filtre de recherche (bson.D sans allocation de map sur le fast-path)
	var filterKey string
	var filterVal any
	if ID != -1 && ID != 0 {
		filterKey = "id"
		filterVal = ID // ID Snowflake
	} else if Email != "" {
		filterKey = "email"
		filterVal = Email
	} else if Username != "" {
		filterKey = "username"
		filterVal = Username
	} else if Phone != "" {
		filterKey = "phone"
		filterVal = Phone
	} else {
		return auth_models.UserPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Critères de recherche invalides.",
			numan_error.New("no valid search criteria provided to load user"),
		)
	}

	// Fast-path : décodage BSON brut direct sans réflexion StructCodec ni map[string]any.
	if Users.DB != nil {
		raw, err := Users.DB.Collection(Users.Name).FindOne(ctx, bson.D{{Key: filterKey, Value: filterVal}}).Raw()
		if err != nil {
			if numan_error.Is(err, mongo.ErrNoDocuments) {
				return u, numan_error.NewNotFound(
					numan_error.CodeNotFound,
					"Utilisateur introuvable (Storage L2).",
					numan_error.New("user was not found in Warm Storage (L2)"),
				)
			}
			return u, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger l'utilisateur.",
				err,
			)
		}
		if err := decodeUserPayloadFast(raw, &u); err != nil {
			return u, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger l'utilisateur.",
				err,
			)
		}
		return u, nil
	}

	filter := map[string]any{filterKey: filterVal}

	docs, err := Users.GetContext(ctx, filter, nil)
	if err != nil {
		// Error already wrapped by Collection.Get; propagate it without wrapping again.
		return u, err
	}

	if len(docs) == 0 {
		return u, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Utilisateur introuvable (Storage L2).",
			numan_error.New("user was not found in Warm Storage (L2)"),
		)
	}

	// Conversion Map -> Struct
	if err := pkg.ToStruct(docs[0], &u); err != nil {
		return u, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger l'utilisateur.",
			err,
		)
	}

	return u, nil
}
