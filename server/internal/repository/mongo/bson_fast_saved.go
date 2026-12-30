package mongo

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
)

// decodeSavedPayloadFast décode un document BSON brut en saved_models.SavedPayload
// sans réflexion StructCodec ni allocation de map intermédiaire.
// En cas de type inattendu ou de BSON malformé, replie proprement sur bson.Unmarshal.
func decodeSavedPayloadFast(raw bson.Raw, out *saved_models.SavedPayload) error {
	*out = saved_models.SavedPayload{}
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
		case "post_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.PostID = v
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
	*out = saved_models.SavedPayload{}
	return bson.Unmarshal(raw, out)
}
