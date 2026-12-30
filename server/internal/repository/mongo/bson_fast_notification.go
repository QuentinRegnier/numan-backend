package mongo

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
)

// decodeNotificationPayloadFast decodes a raw BSON document into NotificationPayload
// without reflection, falling back to bson.Unmarshal on any malformed or unexpected field type.
func decodeNotificationPayloadFast(raw bson.Raw, out *notification_models.NotificationPayload) error {
	*out = notification_models.NotificationPayload{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ID = v
			return ok
		case "user_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.UserID = v
			return ok
		case "actor_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ActorID = v
			return ok
		case "type":
			s, ok := decodeBSONStringVal(typ, val)
			out.Type = s
			return ok
		case "target_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.TargetID = v
			return ok
		case "is_read":
			v, ok := decodeBSONBoolVal(typ, val)
			out.IsRead = v
			return ok
		case "created_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.CreatedAt = v
			return ok
		}
		return true
	})
	if ok {
		return nil
	}
	*out = notification_models.NotificationPayload{}
	return bson.Unmarshal(raw, out)
}
