package mongo

import (
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

// redis2Mongo fait le pont entre le domaine (Redis EntityType) et les collections MongoDB.
func redis2Mongo(entity redis.EntityType) (*Collection, error) {
	var coll *Collection

	switch entity {
	case redis.EntityUser:
		coll = Users
	case redis.EntityUserSettings:
		coll = UserSettings
	case redis.EntitySession:
		coll = Sessions
	case redis.EntityRelation:
		coll = Relations
	case redis.EntityPost:
		coll = Posts
	case redis.EntityComment:
		coll = Comments
	case redis.EntityLike:
		coll = Likes
	case redis.EntityMedia:
		coll = Media
	case redis.EntityMediaBlob:
		coll = MediaBlobs
	case redis.EntityConversation:
		coll = Conversations
	case redis.EntityMembers:
		coll = Members
	case redis.EntityMessage:
		coll = Messages
	case redis.EntityMessageReaction:
		coll = MessageReactions
	case redis.EntitySaved:
		coll = Saved
	case redis.EntityPasskey:
		coll = Passkeys
	case redis.EntityNotification:
		coll = Notifications
	case redis.EntityUserRecoSkip:
		coll = UserRecoSkips
	case redis.EntityArticle:
		coll = Articles
	case redis.EntityBillingEntitlement:
		coll = BillingEntitlements
	case redis.EntityInteractionEvent:
		coll = InteractionEvents
	default:
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Entité non supportée.",
			numan_error.Errorf("unsupported entity type for MongoDB resolution: %s", entity),
		)
	}

	if coll == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection is not initialized"),
		)
	}

	return coll, nil
}
