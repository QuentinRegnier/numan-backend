package mongo

import (
	"bytes"
	"encoding/binary"
	"math"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
)

var (
	emptyBSONStrings = []string{}
	emptyBSONInt64s  = []int64{}
	emptyBSONFloat32 = []float32{}
)

// walkBSONRaw parcourt les éléments de premier niveau d'un document/tableau BSON brut
// sans allouer de chaîne pour les clés ni de décodeur par réflexion.
// Retourne false si le buffer BSON est malformé ou si le callback demande un repli bson.Unmarshal.
func walkBSONRaw(raw []byte, fn func(typ bsontype.Type, key []byte, val []byte) bool) bool {
	n := len(raw)
	if n < 5 {
		return false
	}
	docLen := int(int32(binary.LittleEndian.Uint32(raw[0:4])))
	if docLen != n || raw[n-1] != 0 {
		return false
	}

	pos := 4
	end := n - 1
	for pos < end {
		typ := bsontype.Type(raw[pos])
		pos++
		relNull := bytes.IndexByte(raw[pos:end], 0)
		if relNull < 0 {
			return false
		}
		key := raw[pos : pos+relNull]
		pos += relNull + 1

		var vlen int
		switch typ {
		case bson.TypeDouble, bson.TypeInt64, bson.TypeDateTime, bson.TypeTimestamp:
			vlen = 8
		case bson.TypeInt32:
			vlen = 4
		case bson.TypeBoolean:
			vlen = 1
		case bson.TypeNull, bson.TypeUndefined, bson.TypeMinKey, bson.TypeMaxKey:
			vlen = 0
		case bson.TypeObjectID:
			vlen = 12
		case bson.TypeDecimal128:
			vlen = 16
		case bson.TypeString, bson.TypeJavaScript, bson.TypeSymbol:
			if pos+4 > end {
				return false
			}
			slen := int(int32(binary.LittleEndian.Uint32(raw[pos : pos+4])))
			if slen < 1 {
				return false
			}
			vlen = 4 + slen
		case bson.TypeEmbeddedDocument, bson.TypeArray, bson.TypeCodeWithScope:
			if pos+4 > end {
				return false
			}
			vlen = int(int32(binary.LittleEndian.Uint32(raw[pos : pos+4])))
			if vlen < 5 {
				return false
			}
		case bson.TypeBinary:
			if pos+5 > end {
				return false
			}
			blen := int(int32(binary.LittleEndian.Uint32(raw[pos : pos+4])))
			if blen < 0 {
				return false
			}
			vlen = 5 + blen
		case bson.TypeRegex:
			r1 := bytes.IndexByte(raw[pos:end], 0)
			if r1 < 0 {
				return false
			}
			r2 := bytes.IndexByte(raw[pos+r1+1:end], 0)
			if r2 < 0 {
				return false
			}
			vlen = r1 + 1 + r2 + 1
		case bson.TypeDBPointer:
			if pos+4 > end {
				return false
			}
			slen := int(int32(binary.LittleEndian.Uint32(raw[pos : pos+4])))
			if slen < 1 {
				return false
			}
			vlen = 4 + slen + 12
		default:
			return false
		}

		if pos+vlen > end {
			return false
		}
		if !fn(typ, key, raw[pos:pos+vlen]) {
			return false
		}
		pos += vlen
	}
	return pos == end
}

func decodeBSONInt64Val(typ bsontype.Type, val []byte) (int64, bool) {
	switch typ {
	case bson.TypeInt64:
		return int64(binary.LittleEndian.Uint64(val)), true
	case bson.TypeInt32:
		return int64(int32(binary.LittleEndian.Uint32(val))), true
	case bson.TypeDouble:
		return int64(math.Float64frombits(binary.LittleEndian.Uint64(val))), true
	case bson.TypeNull:
		return 0, true
	default:
		return 0, false
	}
}

func decodeBSONIntVal(typ bsontype.Type, val []byte) (int, bool) {
	v, ok := decodeBSONInt64Val(typ, val)
	return int(v), ok
}

func decodeBSONFloat64Val(typ bsontype.Type, val []byte) (float64, bool) {
	switch typ {
	case bson.TypeDouble:
		return math.Float64frombits(binary.LittleEndian.Uint64(val)), true
	case bson.TypeInt64:
		return float64(int64(binary.LittleEndian.Uint64(val))), true
	case bson.TypeInt32:
		return float64(int32(binary.LittleEndian.Uint32(val))), true
	case bson.TypeNull:
		return 0, true
	default:
		return 0, false
	}
}

func decodeBSONBoolVal(typ bsontype.Type, val []byte) (bool, bool) {
	switch typ {
	case bson.TypeBoolean:
		return val[0] != 0, true
	case bson.TypeNull:
		return false, true
	default:
		return false, false
	}
}

func decodeBSONStringVal(typ bsontype.Type, val []byte) (string, bool) {
	switch typ {
	case bson.TypeString:
		if len(val) <= 5 {
			return "", true
		}
		return string(val[4 : len(val)-1]), true
	case bson.TypeNull:
		return "", true
	default:
		return "", false
	}
}

func decodeBSONStringArray(typ bsontype.Type, val []byte) ([]string, bool) {
	if typ == bson.TypeNull {
		return nil, true
	}
	if typ != bson.TypeArray {
		return nil, false
	}
	if len(val) == 5 {
		return emptyBSONStrings, true
	}
	out := make([]string, 0, 4)
	ok := walkBSONRaw(val, func(et bsontype.Type, _ []byte, ev []byte) bool {
		s, ok := decodeBSONStringVal(et, ev)
		if !ok {
			return false
		}
		out = append(out, s)
		return true
	})
	if !ok {
		return nil, false
	}
	return out, true
}

func decodeBSONInt64Array(typ bsontype.Type, val []byte) ([]int64, bool) {
	if typ == bson.TypeNull {
		return nil, true
	}
	if typ != bson.TypeArray {
		return nil, false
	}
	if len(val) == 5 {
		return emptyBSONInt64s, true
	}
	out := make([]int64, 0, 4)
	ok := walkBSONRaw(val, func(et bsontype.Type, _ []byte, ev []byte) bool {
		v, ok := decodeBSONInt64Val(et, ev)
		if !ok {
			return false
		}
		out = append(out, v)
		return true
	})
	if !ok {
		return nil, false
	}
	return out, true
}

func decodeBSONFloat32Array(typ bsontype.Type, val []byte) ([]float32, bool) {
	if typ == bson.TypeNull {
		return nil, true
	}
	if typ != bson.TypeArray {
		return nil, false
	}
	if len(val) == 5 {
		return emptyBSONFloat32, true
	}
	out := make([]float32, 0, 16)
	ok := walkBSONRaw(val, func(et bsontype.Type, _ []byte, ev []byte) bool {
		v, ok := decodeBSONFloat64Val(et, ev)
		if !ok {
			return false
		}
		out = append(out, float32(v))
		return true
	})
	if !ok {
		return nil, false
	}
	return out, true
}

func decodeUserIdentityFast(raw bson.Raw, out *UserIdentityDoc) error {
	*out = UserIdentityDoc{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ID = v
			return ok
		case "username":
			s, ok := decodeBSONStringVal(typ, val)
			out.Username = s
			return ok
		case "profile_picture_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ProfilePictureID = v
			return ok
		}
		return true
	})
	if ok {
		return nil
	}
	*out = UserIdentityDoc{}
	return bson.Unmarshal(raw, out)
}

func decodeUserLiteRawFast(raw bson.Raw, out *UserLiteRawDoc) error {
	*out = UserLiteRawDoc{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ID = v
			return ok
		case "username":
			s, ok := decodeBSONStringVal(typ, val)
			out.Username = s
			return ok
		case "first_name":
			s, ok := decodeBSONStringVal(typ, val)
			out.FirstName = s
			return ok
		case "last_name":
			s, ok := decodeBSONStringVal(typ, val)
			out.LastName = s
			return ok
		case "profile_picture_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ProfilePictureID = v
			return ok
		case "bio":
			s, ok := decodeBSONStringVal(typ, val)
			out.Bio = s
			return ok
		case "grade":
			v, ok := decodeBSONIntVal(typ, val)
			out.Grade = v
			return ok
		case "trust_score":
			v, ok := decodeBSONFloat64Val(typ, val)
			out.TrustScore = v
			return ok
		case "moderator_trust_score":
			v, ok := decodeBSONFloat64Val(typ, val)
			out.ModeratorTrustScore = v
			return ok
		case "blame_count":
			v, ok := decodeBSONIntVal(typ, val)
			out.BlameCount = v
			return ok
		case "quarantine_posts_approved":
			v, ok := decodeBSONIntVal(typ, val)
			out.QuarantinePostsApproved = v
			return ok
		case "badges":
			if typ == bson.TypeNull || (typ == bson.TypeEmbeddedDocument && len(val) == 5) {
				return true
			}
			if typ == bson.TypeEmbeddedDocument {
				return bson.Unmarshal(val, &out.Badges) == nil
			}
			return false
		case "desactivated":
			v, ok := decodeBSONBoolVal(typ, val)
			out.Desactivated = v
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
	*out = UserLiteRawDoc{}
	return bson.Unmarshal(raw, out)
}

func decodeMessageReactionFast(raw bson.Raw, out *message_models.MessageReactionPayload) error {
	*out = message_models.MessageReactionPayload{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ID = v
			return ok
		case "message_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.MessageID = v
			return ok
		case "user_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.UserID = v
			return ok
		case "reaction":
			s, ok := decodeBSONStringVal(typ, val)
			out.Reaction = s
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
	*out = message_models.MessageReactionPayload{}
	return bson.Unmarshal(raw, out)
}

func decodePostPayloadFast(raw bson.Raw, out *post_models.PostPayload) error {
	*out = post_models.PostPayload{}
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
		case "content":
			s, ok := decodeBSONStringVal(typ, val)
			out.Content = s
			return ok
		case "hashtags":
			arr, ok := decodeBSONStringArray(typ, val)
			out.Hashtags = arr
			return ok
		case "indirect_hashtags":
			arr, ok := decodeBSONStringArray(typ, val)
			out.IndirectHashtags = arr
			return ok
		case "identifiers":
			arr, ok := decodeBSONInt64Array(typ, val)
			out.Identifiers = arr
			return ok
		case "media_ids":
			arr, ok := decodeBSONInt64Array(typ, val)
			out.MediaIDs = arr
			return ok
		case "visibility":
			v, ok := decodeBSONIntVal(typ, val)
			out.Visibility = v
			return ok
		case "priority_level":
			v, ok := decodeBSONIntVal(typ, val)
			out.PriorityLevel = v
			return ok
		case "location":
			s, ok := decodeBSONStringVal(typ, val)
			out.Location = s
			return ok
		case "like_count":
			v, ok := decodeBSONIntVal(typ, val)
			out.LikeCount = v
			return ok
		case "comment_count":
			v, ok := decodeBSONIntVal(typ, val)
			out.CommentCount = v
			return ok
		case "view_count":
			v, ok := decodeBSONIntVal(typ, val)
			out.ViewCount = v
			return ok
		case "repost_count":
			v, ok := decodeBSONIntVal(typ, val)
			out.RepostCount = v
			return ok
		case "report_count":
			v, ok := decodeBSONIntVal(typ, val)
			out.ReportCount = v
			return ok
		case "has_media":
			v, ok := decodeBSONBoolVal(typ, val)
			out.HasMedia = v
			return ok
		case "ia_score_max":
			v, ok := decodeBSONFloat64Val(typ, val)
			out.IAScoreMax = v
			return ok
		case "vector":
			arr, ok := decodeBSONFloat32Array(typ, val)
			out.Vector = arr
			return ok
		case "vector_version":
			v, ok := decodeBSONIntVal(typ, val)
			out.VectorVersion = v
			return ok
		case "lang":
			v, ok := decodeBSONIntVal(typ, val)
			out.Lang = v
			return ok
		case "telemetry_dwell_sum":
			v, ok := decodeBSONFloat64Val(typ, val)
			out.TelemetryDwellSum = v
			return ok
		case "telemetry_dwell_sq":
			v, ok := decodeBSONFloat64Val(typ, val)
			out.TelemetryDwellSq = v
			return ok
		case "telemetry_clicks":
			v, ok := decodeBSONIntVal(typ, val)
			out.TelemetryClicks = v
			return ok
		case "created_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.CreatedAt = v
			return ok
		case "updated_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.UpdatedAt = v
			return ok
		}
		return true
	})
	if ok {
		return nil
	}
	*out = post_models.PostPayload{}
	return bson.Unmarshal(raw, out)
}

func decodeMediaPayloadFast(raw bson.Raw, out *media_models.MediaPayload) error {
	*out = media_models.MediaPayload{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ID = v
			return ok
		case "owner_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.OwnerID = v
			return ok
		case "blob_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.BlobID = v
			return ok
		case "storage_path":
			s, ok := decodeBSONStringVal(typ, val)
			out.StoragePath = s
			return ok
		case "visibility":
			if typ == bson.TypeBoolean {
				if val[0] != 0 {
					out.Visibility = 1
				} else {
					out.Visibility = 0
				}
				return true
			}
			v, ok := decodeBSONIntVal(typ, val)
			out.Visibility = v
			return ok
		case "ia_score":
			v, ok := decodeBSONFloat64Val(typ, val)
			out.IAScore = v
			return ok
		case "created_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.CreatedAt = v
			return ok
		case "updated_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.UpdatedAt = v
			return ok
		}
		return true
	})
	if ok {
		return nil
	}
	*out = media_models.MediaPayload{}
	return bson.Unmarshal(raw, out)
}

func decodeCommentPayloadFast(raw bson.Raw, out *comment_models.CommentPayload) error {
	*out = comment_models.CommentPayload{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ID = v
			return ok
		case "post_id", "postid":
			v, ok := decodeBSONInt64Val(typ, val)
			out.PostID = v
			return ok
		case "user_id", "userid":
			v, ok := decodeBSONInt64Val(typ, val)
			out.UserID = v
			return ok
		case "content":
			s, ok := decodeBSONStringVal(typ, val)
			out.Content = s
			return ok
		case "visibility":
			v, ok := decodeBSONIntVal(typ, val)
			out.Visibility = v
			return ok
		case "like_count", "likecount":
			v, ok := decodeBSONIntVal(typ, val)
			out.LikeCount = v
			return ok
		case "score":
			v, ok := decodeBSONIntVal(typ, val)
			out.Score = v
			return ok
		case "via_repost_id", "viarepostid":
			if typ == bson.TypeNull {
				return true
			}
			v, ok := decodeBSONInt64Val(typ, val)
			if !ok {
				return false
			}
			out.ViaRepostID = &v
			return true
		case "created_at", "createdat":
			s, ok := decodeBSONStringVal(typ, val)
			out.CreatedAt = s
			return ok
		case "updated_at", "updatedat":
			s, ok := decodeBSONStringVal(typ, val)
			out.UpdatedAt = s
			return ok
		}
		return true
	})
	if ok {
		return nil
	}
	*out = comment_models.CommentPayload{}
	return bson.Unmarshal(raw, out)
}

func decodeGroupedCommentsFast(raw bson.Raw) (int64, []comment_models.CommentPayload, error) {
	var postID int64
	var comments []comment_models.CommentPayload
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "_id":
			v, ok := decodeBSONInt64Val(typ, val)
			postID = v
			return ok
		case "comments":
			if typ == bson.TypeNull {
				return true
			}
			if typ != bson.TypeArray {
				return false
			}
			comments = make([]comment_models.CommentPayload, 0, 10)
			return walkBSONRaw(val, func(et bsontype.Type, _ []byte, ev []byte) bool {
				if et != bson.TypeEmbeddedDocument {
					return false
				}
				var c comment_models.CommentPayload
				if err := decodeCommentPayloadFast(ev, &c); err != nil {
					return false
				}
				comments = append(comments, c)
				return true
			})
		}
		return true
	})
	if ok {
		return postID, comments, nil
	}
	var grp struct {
		PostID   int64                           `bson:"_id"`
		Comments []comment_models.CommentPayload `bson:"comments"`
	}
	if err := bson.Unmarshal(raw, &grp); err != nil {
		return 0, nil, err
	}
	return grp.PostID, grp.Comments, nil
}

func decodeUserPayloadFast(raw bson.Raw, out *auth_models.UserPayload) error {
	*out = auth_models.UserPayload{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ID = v
			return ok
		case "username":
			s, ok := decodeBSONStringVal(typ, val)
			out.Username = s
			return ok
		case "email":
			s, ok := decodeBSONStringVal(typ, val)
			out.Email = s
			return ok
		case "phone":
			s, ok := decodeBSONStringVal(typ, val)
			out.Phone = s
			return ok
		case "password_hash":
			s, ok := decodeBSONStringVal(typ, val)
			out.PasswordHash = s
			return ok
		case "totp_secret":
			s, ok := decodeBSONStringVal(typ, val)
			out.TOTPSecret = s
			return ok
		case "first_name":
			s, ok := decodeBSONStringVal(typ, val)
			out.FirstName = s
			return ok
		case "last_name":
			s, ok := decodeBSONStringVal(typ, val)
			out.LastName = s
			return ok
		case "bio":
			s, ok := decodeBSONStringVal(typ, val)
			out.Bio = s
			return ok
		case "location":
			s, ok := decodeBSONStringVal(typ, val)
			out.Location = s
			return ok
		case "school":
			s, ok := decodeBSONStringVal(typ, val)
			out.School = s
			return ok
		case "work":
			s, ok := decodeBSONStringVal(typ, val)
			out.Work = s
			return ok
		case "ban_reason":
			s, ok := decodeBSONStringVal(typ, val)
			out.BanReason = s
			return ok
		case "birthdate":
			v, ok := decodeBSONInt64Val(typ, val)
			out.Birthdate = v
			return ok
		case "profile_picture_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ProfilePictureID = v
			return ok
		case "ban_expires_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.BanExpiresAt = v
			return ok
		case "last_infraction_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.LastInfractionAt = v
			return ok
		case "created_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.CreatedAt = v
			return ok
		case "updated_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.UpdatedAt = v
			return ok
		case "trust_score":
			v, ok := decodeBSONFloat64Val(typ, val)
			out.TrustScore = v
			return ok
		case "moderator_trust_score":
			v, ok := decodeBSONFloat64Val(typ, val)
			out.ModeratorTrustScore = v
			return ok
		case "blame_count":
			v, ok := decodeBSONIntVal(typ, val)
			out.BlameCount = v
			return ok
		case "quarantine_posts_approved":
			v, ok := decodeBSONIntVal(typ, val)
			out.QuarantinePostsApproved = v
			return ok
		case "two_factor_method":
			v, ok := decodeBSONIntVal(typ, val)
			out.TwoFactorMethod = v
			return ok
		case "sex":
			v, ok := decodeBSONIntVal(typ, val)
			out.Sex = v
			return ok
		case "grade":
			v, ok := decodeBSONIntVal(typ, val)
			out.Grade = v
			return ok
		case "two_factor_enabled":
			v, ok := decodeBSONBoolVal(typ, val)
			out.TwoFactorEnabled = v
			return ok
		case "email_verified":
			v, ok := decodeBSONBoolVal(typ, val)
			out.EmailVerified = v
			return ok
		case "phone_verified":
			v, ok := decodeBSONBoolVal(typ, val)
			out.PhoneVerified = v
			return ok
		case "desactivated":
			v, ok := decodeBSONBoolVal(typ, val)
			out.Desactivated = v
			return ok
		case "banned":
			v, ok := decodeBSONBoolVal(typ, val)
			out.Banned = v
			return ok
		case "badges":
			if typ == bson.TypeNull {
				return true
			}
			if typ == bson.TypeEmbeddedDocument {
				if len(val) == 5 {
					out.Badges = auth_models.UserBadges{}
					return true
				}
				return bson.Unmarshal(val, &out.Badges) == nil
			}
			return false
		}
		return true
	})
	if ok {
		return nil
	}
	*out = auth_models.UserPayload{}
	return bson.Unmarshal(raw, out)
}

func decodePrivacySettingsFast(typ bsontype.Type, val []byte, out *user_settings_models.PrivacySettings) bool {
	if typ == bson.TypeNull {
		return true
	}
	if typ != bson.TypeEmbeddedDocument {
		return false
	}
	if len(val) == 5 {
		return true
	}
	return walkBSONRaw(val, func(ft bsontype.Type, fk []byte, fv []byte) bool {
		switch string(fk) {
		case "profile_visibility":
			v, ok := decodeBSONIntVal(ft, fv)
			out.ProfileVisibility = v
			return ok
		case "post_visibility_default":
			v, ok := decodeBSONIntVal(ft, fv)
			out.PostVisibilityDefault = v
			return ok
		case "conversation_permission":
			v, ok := decodeBSONIntVal(ft, fv)
			out.ConversationPermission = v
			return ok
		case "add_group_permission":
			v, ok := decodeBSONIntVal(ft, fv)
			out.AddGroupPermission = v
			return ok
		case "allow_tagging":
			v, ok := decodeBSONIntVal(ft, fv)
			out.AllowTagging = v
			return ok
		case "allow_mentions":
			v, ok := decodeBSONIntVal(ft, fv)
			out.AllowMentions = v
			return ok
		case "show_online_status":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.ShowOnlineStatus = v
			return ok
		case "send_read_receipts":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.SendReadReceipts = v
			return ok
		case "search_by_email_phone":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.SearchByEmailPhone = v
			return ok
		case "show_location":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.ShowLocation = v
			return ok
		case "hide_connections":
			v, ok := decodeBSONIntVal(ft, fv)
			out.HideConnections = v
			return ok
		}
		return true
	})
}

func decodeNotificationSettingsFast(typ bsontype.Type, val []byte, out *user_settings_models.NotificationSettings) bool {
	if typ == bson.TypeNull {
		return true
	}
	if typ != bson.TypeEmbeddedDocument {
		return false
	}
	if len(val) == 5 {
		return true
	}
	return walkBSONRaw(val, func(ft bsontype.Type, fk []byte, fv []byte) bool {
		switch string(fk) {
		case "master_push_enabled":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.MasterPushEnabled = v
			return ok
		case "master_email_enabled":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.MasterEmailEnabled = v
			return ok
		case "notify_likes":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.NotifyLikes = v
			return ok
		case "notify_comments":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.NotifyComments = v
			return ok
		case "notify_mentions":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.NotifyMentions = v
			return ok
		case "notify_new_follower":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.NotifyNewFollower = v
			return ok
		case "notify_friend_request":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.NotifyFriendRequest = v
			return ok
		case "notify_messages":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.NotifyMessages = v
			return ok
		case "notify_group_invites":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.NotifyGroupInvites = v
			return ok
		}
		return true
	})
}

func decodeDisplaySettingsFast(typ bsontype.Type, val []byte, out *user_settings_models.DisplayAndContentSettings) bool {
	if typ == bson.TypeNull {
		return true
	}
	if typ != bson.TypeEmbeddedDocument {
		return false
	}
	if len(val) == 5 {
		return true
	}
	return walkBSONRaw(val, func(ft bsontype.Type, fk []byte, fv []byte) bool {
		switch string(fk) {
		case "theme":
			v, ok := decodeBSONIntVal(ft, fv)
			out.Theme = v
			return ok
		case "language":
			v, ok := decodeBSONIntVal(ft, fv)
			out.Language = v
			return ok
		case "safe_for_commute":
			v, ok := decodeBSONBoolVal(ft, fv)
			out.SafeForCommute = v
			return ok
		}
		return true
	})
}

func decodeUserSettingsPayloadFast(raw bson.Raw, out *user_settings_models.UserSettingsPayload) error {
	*out = user_settings_models.UserSettingsPayload{}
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
		case "privacy":
			return decodePrivacySettingsFast(typ, val, &out.Privacy)
		case "notifications":
			return decodeNotificationSettingsFast(typ, val, &out.Notifications)
		case "display_and_content":
			return decodeDisplaySettingsFast(typ, val, &out.DisplayAndContent)
		case "telemetry_vector":
			arr, ok := decodeBSONFloat32Array(typ, val)
			out.TelemetryVector = arr
			return ok
		case "telemetry_tags":
			arr, ok := decodeBSONStringArray(typ, val)
			out.TelemetryTags = arr
			return ok
		case "telemetry_timestamp":
			v, ok := decodeBSONInt64Val(typ, val)
			out.TelemetryTimestamp = v
			return ok
		case "telemetry_lang_weights":
			if typ == bson.TypeNull {
				return true
			}
			if typ != bson.TypeEmbeddedDocument {
				return false
			}
			m := make(map[int]float64, 4)
			if len(val) > 5 {
				okMap := walkBSONRaw(val, func(ft bsontype.Type, fk []byte, fv []byte) bool {
					k, err := strconv.Atoi(string(fk))
					if err != nil {
						return false
					}
					w, ok := decodeBSONFloat64Val(ft, fv)
					if !ok {
						return false
					}
					m[k] = w
					return true
				})
				if !okMap {
					return false
				}
			}
			out.TelemetryLangWeights = m
			return true
		case "created_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.CreatedAt = v
			return ok
		case "updated_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.UpdatedAt = v
			return ok
		}
		return true
	})
	if ok {
		return nil
	}
	*out = user_settings_models.UserSettingsPayload{}
	return bson.Unmarshal(raw, out)
}

func decodeUserLiteSettingsDocFast(raw bson.Raw, out *UserLiteSettingsDoc) error {
	*out = UserLiteSettingsDoc{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "user_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.UserID = v
			return ok
		case "privacy":
			return decodePrivacySettingsFast(typ, val, &out.Privacy)
		case "display_and_content":
			return decodeDisplaySettingsFast(typ, val, &out.DisplayAndContent)
		}
		return true
	})
	if ok {
		return nil
	}
	*out = UserLiteSettingsDoc{}
	return bson.Unmarshal(raw, out)
}
