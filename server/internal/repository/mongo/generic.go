package mongo

import (
	"context"
	"net/http"
	"reflect"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/schemas"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	mongogo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/mongo"
)

// ---------------- Initialisation ----------------
// declarations globales
var (
	Users               *Collection
	UserSettings        *Collection
	Sessions            *Collection
	Relations           *Collection
	Posts               *Collection
	Comments            *Collection
	Likes               *Collection
	Media               *Collection
	MediaBlobs          *Collection
	Conversations       *Collection
	Members             *Collection
	Messages            *Collection
	MessageReactions    *Collection
	Saved               *Collection
	Reposts             *Collection
	Passkeys            *Collection
	Notifications       *Collection
	UserRecoSkips       *Collection
	Articles            *Collection
	BillingEntitlements *Collection
	InteractionEvents   *Collection
)

// InitCacheDatabase initialise la structure logique de MongoDB pour les caches (Warm Storage L2)
func InitCacheDatabase() {
	// Initialiser les collections

	schemaUsers := schemas.UsersSchema
	schemaUserSettings := schemas.UserSettingsSchema
	schemaSessions := schemas.SessionsSchema
	schemaRelations := schemas.RelationsSchema
	schemaPosts := schemas.PostsSchema
	schemaComments := schemas.CommentsSchema
	schemaLikes := schemas.LikesSchema
	schemaMedia := schemas.MediaSchema
	schemaMediaBlobs := schemas.MediaBlobSchema
	schemaConversations := schemas.ConversationsSchema
	schemaMembers := schemas.MembersSchema
	schemaMessages := schemas.MessagesSchema
	schemaMessageReactions := schemas.MessageReactionsSchema
	schemaSaved := schemas.SavedSchema
	schemaReposts := schemas.RepostsSchema
	schemaPasskeys := schemas.PasskeysSchema
	schemaNotifications := schemas.NotificationsSchema
	schemaUserRecoSkips := schemas.UserRecoSkipsSchema
	schemaArticles := schemas.ArticlesSchema
	schemaBillingEntitlements := schemas.BillingEntitlementsSchema

	// variables globales
	Users = newMongoCollection(variables.MongoDatabaseName, "auth.users", schemaUsers)
	UserSettings = newMongoCollection(variables.MongoDatabaseName, "auth.user_settings", schemaUserSettings)
	Sessions = newMongoCollection(variables.MongoDatabaseName, "auth.sessions", schemaSessions)
	Relations = newMongoCollection(variables.MongoDatabaseName, "auth.relations", schemaRelations)
	Posts = newMongoCollection(variables.MongoDatabaseName, "content.posts", schemaPosts)
	Comments = newMongoCollection(variables.MongoDatabaseName, "content.comments", schemaComments)
	Likes = newMongoCollection(variables.MongoDatabaseName, "content.likes", schemaLikes)
	Media = newMongoCollection(variables.MongoDatabaseName, "content.media", schemaMedia)
	MediaBlobs = newMongoCollection(variables.MongoDatabaseName, "content.media_blobs", schemaMediaBlobs)
	Conversations = newMongoCollection(variables.MongoDatabaseName, "messaging.conversations", schemaConversations)
	Members = newMongoCollection(variables.MongoDatabaseName, "messaging.members", schemaMembers)
	Messages = newMongoCollection(variables.MongoDatabaseName, "messaging.messages", schemaMessages)
	MessageReactions = newMongoCollection(variables.MongoDatabaseName, "messaging.message_reactions", schemaMessageReactions)
	Saved = newMongoCollection(variables.MongoDatabaseName, "content.saved", schemaSaved)
	InteractionEvents = newMongoCollection(variables.MongoDatabaseName, variables.MongoCollInteractionEvents, nil)
	Reposts = newMongoCollection(variables.MongoDatabaseName, "content.reposts", schemaReposts)
	Passkeys = newMongoCollection(variables.MongoDatabaseName, "auth.user_passkeys", schemaPasskeys)
	Notifications = newMongoCollection(variables.MongoDatabaseName, "activity.notifications", schemaNotifications)
	UserRecoSkips = newMongoCollection(variables.MongoDatabaseName, variables.MongoCollUserRecoSkips, schemaUserRecoSkips)
	Articles = newMongoCollection(variables.MongoDatabaseName, variables.MongoCollArticles, schemaArticles)
	BillingEntitlements = newMongoCollection(variables.MongoDatabaseName, "billing.entitlements", schemaBillingEntitlements)
}

// ---------------- Collection et schéma ----------------

type Collection struct {
	Name   string
	Schema map[string]reflect.Kind
	DB     *mongo.Database
}

// newMongoCollection crée une collection Mongo avec un schéma
func newMongoCollection(dbName, name string, schema map[string]reflect.Kind) *Collection {
	var db *mongo.Database
	if mongogo.MongoClient != nil {
		db = mongogo.MongoClient.Database(dbName)
	}
	return &Collection{
		Name:   name,
		Schema: schema,
		DB:     db,
	}
}

// contextWithDefaultTimeout garantit un contexte borné à 5s tout en respectant l'annulation/deadline de l'appelant.
func contextWithDefaultTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, 5*time.Second)
}

// validate vérifie les types.
// partial = true : permet de ne vérifier QUE les champs présents (pour update)
func (c *Collection) validate(obj map[string]any, partial bool) error {
	if c == nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection is not initialized"),
		)
	}

	if !partial {
		for field := range c.Schema {
			if _, ok := obj[field]; !ok {
				return numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Échec de la validation de la structure de données.",
					numan_error.Errorf("champ requis manquant dans le document MongoDB (collection %s) : %s", c.Name, field),
				)
			}
		}
	}

	for field, val := range obj {
		expectedKind, known := c.Schema[field]
		if !known {
			continue
		}
		if reflect.TypeOf(val).Kind() != expectedKind {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Incohérence de typage détectée.",
				numan_error.Errorf("champ %s attendu comme %s, reçu %s (collection %s)", field, expectedKind.String(), reflect.TypeOf(val).Kind().String(), c.Name),
			)
		}
	}
	return nil
}

// Set insère ou met à jour un objet dans la collection
func (c *Collection) Set(obj map[string]any) error {
	if c == nil || c.DB == nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection or database is not initialized"),
		)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// false = on veut valider que TOUS les champs sont là
	if err := c.validate(obj, false); err != nil {
		// Error already wrapped by Collection.validate; propagate it without wrapping again.
		return err
	}

	// AUTOMATISATION DU SLIDING TTL
	obj["last_use"] = domain.NowTime()

	collection := c.DB.Collection(c.Name)

	// upsert (si id existe déjà, on remplace)
	filter := bson.M{"id": obj["id"]}
	update := bson.M{"$set": obj}
	opts := options.Update().SetUpsert(true)

	_, err := collection.UpdateOne(ctx, filter, update, opts)
	if err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de sauvegarder l'entité (Storage L2).",
			numan_error.Errorf("échec UpdateOne sur MongoDB (collection %s) : %w", c.Name, err),
		)
	}

	return nil
}

// Get récupère les objets correspondant au filtre avec une projection optionnelle
func (c *Collection) Get(filter map[string]any, projection map[string]any) ([]map[string]any, error) {
	return c.GetContext(context.Background(), filter, projection)
}

// GetContext récupère les objets correspondant au filtre avec une projection optionnelle en propageant le contexte appelant.
func (c *Collection) GetContext(ctx context.Context, filter map[string]any, projection map[string]any) ([]map[string]any, error) {
	if c == nil || c.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection or database is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	collection := c.DB.Collection(c.Name)

	opts := options.Find()
	if projection != nil {
		opts.SetProjection(projection)
	}

	cur, err := collection.Find(reqCtx, filter, opts)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de lire les données (Storage L2).",
			numan_error.Errorf("échec Find sur MongoDB (collection %s) : %w", c.Name, err),
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(c.Name).Operation("find").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	var results []map[string]any
	if err := cur.All(reqCtx, &results); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'extraire les résultats de la requête (Storage L2).",
			numan_error.Errorf("échec cur.All sur MongoDB (collection %s) : %w", c.Name, err),
		)
	}

	if results == nil {
		results = []map[string]any{}
	}

	return results, nil
}

// Delete supprime les objets correspondant au filtre
func (c *Collection) Delete(filter map[string]any) error {
	if c == nil || c.DB == nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection or database is not initialized"),
		)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	collection := c.DB.Collection(c.Name)
	_, err := collection.DeleteMany(ctx, filter)
	if err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de purger les données (Storage L2).",
			numan_error.Errorf("échec DeleteMany sur MongoDB (collection %s) : %w", c.Name, err),
		)
	}

	return nil
}

// update met à jour les éléments correspondant au filtre avec les nouvelles valeurs fournies dans update
func (c *Collection) update(filter map[string]any, update map[string]any) error {
	if c == nil || c.DB == nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection or database is not initialized"),
		)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// true = on valide seulement les champs qu'on veut mettre à jour
	if err := c.validate(update, true); err != nil {
		// Error already wrapped by Collection.validate; propagate it without wrapping again.
		return err
	}

	// AUTOMATISATION DU SLIDING TTL (Y compris pour les Soft Deletes)
	update["last_use"] = domain.NowTime()

	collection := c.DB.Collection(c.Name)
	_, err := collection.UpdateMany(ctx, filter, bson.M{"$set": update})
	if err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de mettre à jour les données (Storage L2).",
			numan_error.Errorf("échec UpdateMany sur MongoDB (collection %s) : %w", c.Name, err),
		)
	}

	return nil
}

// GetPaginated récupère les objets avec pagination (Skip/Limit) et tri (Sort)
func (c *Collection) GetPaginated(filter map[string]any, sort any, skip int64, limit int64) ([]map[string]any, error) {
	return c.GetPaginatedContext(context.Background(), filter, sort, skip, limit)
}

// GetPaginatedContext récupère les objets avec pagination (Skip/Limit) et tri (Sort) en propageant le contexte appelant.
func (c *Collection) GetPaginatedContext(ctx context.Context, filter map[string]any, sort any, skip int64, limit int64) ([]map[string]any, error) {
	if c == nil || c.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection or database is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	collection := c.DB.Collection(c.Name)

	opts := options.Find()
	if sort != nil {
		opts.SetSort(sort)
	}
	opts.SetSkip(skip)
	opts.SetLimit(limit)

	cur, err := collection.Find(reqCtx, filter, opts)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de lire les données paginées (Storage L2).",
			numan_error.Errorf("échec Find paginé sur MongoDB (collection %s) : %w", c.Name, err),
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(c.Name).Operation("find_paginated").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	var results []map[string]any
	if err := cur.All(reqCtx, &results); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'extraire les résultats paginés de la requête (Storage L2).",
			numan_error.Errorf("échec cur.All paginé sur MongoDB (collection %s) : %w", c.Name, err),
		)
	}

	if results == nil {
		results = []map[string]any{}
	}

	return results, nil
}
