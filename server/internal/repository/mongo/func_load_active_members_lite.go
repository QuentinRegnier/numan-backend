package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func decodeMemberSettingsBSONFast(raw []byte, out *member_models.MemberSettings) bool {
	return walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "is_muted":
			v, ok := decodeBSONIntVal(typ, val)
			if !ok {
				return false
			}
			out.IsMuted = v
		case "mute_expire_at":
			v, ok := decodeBSONInt64Val(typ, val)
			if !ok {
				return false
			}
			out.MuteExpireAt = v
		case "pinned":
			v, ok := decodeBSONIntVal(typ, val)
			if !ok {
				return false
			}
			out.Pinned = v
		case "media_auto_download":
			v, ok := decodeBSONBoolVal(typ, val)
			if !ok {
				return false
			}
			out.MediaAutoDownload = v
		case "restricted_until":
			v, ok := decodeBSONInt64Val(typ, val)
			if !ok {
				return false
			}
			out.RestrictedUntil = v
		}
		return true
	})
}

func decodeMemberSettingsLiteBSONFast(raw []byte, out *lite_models.MemberSettingsLite) bool {
	return walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "is_muted":
			v, ok := decodeBSONIntVal(typ, val)
			if !ok {
				return false
			}
			out.IsMuted = v
		case "mute_expire_at":
			v, ok := decodeBSONInt64Val(typ, val)
			if !ok {
				return false
			}
			out.MuteExpireAt = v
		case "pinned":
			v, ok := decodeBSONIntVal(typ, val)
			if !ok {
				return false
			}
			out.Pinned = v
		case "media_auto_download":
			v, ok := decodeBSONBoolVal(typ, val)
			if !ok {
				return false
			}
			out.MediaAutoDownload = v
		case "restricted_until":
			v, ok := decodeBSONInt64Val(typ, val)
			if !ok {
				return false
			}
			out.RestrictedUntil = v
		}
		return true
	})
}

func decodeMemberPayloadFast(raw bson.Raw, out *member_models.MemberPayload) error {
	*out = member_models.MemberPayload{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "id":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.ID = v
		case "conversation_id":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.ConversationID = v
		case "user_id":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.UserID = v
		case "role":
			v, valid := decodeBSONIntVal(typ, val)
			if !valid {
				return false
			}
			out.Role = v
		case "settings":
			if typ == bson.TypeNull {
				return true
			}
			if typ != bson.TypeEmbeddedDocument {
				return false
			}
			return decodeMemberSettingsBSONFast(val, &out.Settings)
		case "joined_at":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.JoinedAt = v
		case "unread_count":
			v, valid := decodeBSONIntVal(typ, val)
			if !valid {
				return false
			}
			out.UnreadCount = v
		case "frozen_message_id":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.FrozenMessageID = v
		case "last_read_message_id":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.LastReadMessageID = v
		case "created_at":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.CreatedAt = v
		case "updated_at":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.UpdatedAt = v
		}
		return true
	})
	if ok {
		return nil
	}
	*out = member_models.MemberPayload{}
	return bson.Unmarshal(raw, out)
}

func decodeMemberLiteFast(raw bson.Raw, convID int64, out *lite_models.MemberLiteRequest, updatedAt *int64) error {
	*out = lite_models.MemberLiteRequest{ConversationID: convID}
	*updatedAt = 0
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "conversation_id":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.ConversationID = v
		case "user_id":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.UserID = v
		case "role":
			v, valid := decodeBSONIntVal(typ, val)
			if !valid {
				return false
			}
			out.Role = v
		case "settings":
			if typ == bson.TypeNull {
				return true
			}
			if typ != bson.TypeEmbeddedDocument {
				return false
			}
			return decodeMemberSettingsLiteBSONFast(val, &out.Settings)
		case "unread_count":
			v, valid := decodeBSONIntVal(typ, val)
			if !valid {
				return false
			}
			out.UnreadCount = v
		case "frozen_message_id":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.FrozenMessageID = v
		case "last_read_message_id":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.LastReadMessageID = v
		case "joined_at":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			out.JoinedAt = v
		case "updated_at":
			v, valid := decodeBSONInt64Val(typ, val)
			if !valid {
				return false
			}
			*updatedAt = v
		}
		return true
	})
	if ok {
		return nil
	}
	var full member_models.MemberPayload
	if err := bson.Unmarshal(raw, &full); err != nil {
		return err
	}
	*out = lite_models.MemberLiteRequest{
		ConversationID: full.ConversationID,
		UserID:         full.UserID,
		Role:           full.Role,
		Settings: lite_models.MemberSettingsLite{
			IsMuted:           full.Settings.IsMuted,
			MuteExpireAt:      full.Settings.MuteExpireAt,
			Pinned:            full.Settings.Pinned,
			MediaAutoDownload: full.Settings.MediaAutoDownload,
			RestrictedUntil:   full.Settings.RestrictedUntil,
		},
		UnreadCount:       full.UnreadCount,
		FrozenMessageID:   full.FrozenMessageID,
		LastReadMessageID: full.LastReadMessageID,
		JoinedAt:          full.JoinedAt,
	}
	*updatedAt = full.UpdatedAt
	return nil
}

// MongoLoadMembersByIDsForMutation charge en 1 requête MongoDB ($in) le profil membre complet
// de callerID (sans recount unread_count, car seul le contrôle de rôle/accès est utilisé) et
// de targetID (avec Smart Recount exact sur Messages si unread_count == 0 ou updated_at > 5s).
func MongoLoadMembersByIDsForMutation(
	ctx context.Context,
	convID int64,
	callerID int64,
	targetID int64,
) (caller member_models.MemberPayload, callerFound bool, target member_models.MemberPayload, targetFound bool, err error) {
	if Members == nil || Members.DB == nil {
		return caller, false, target, false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Members' is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	var ids [2]int64
	ids[0] = callerID
	ids[1] = targetID
	filter := bson.D{
		{Key: "conversation_id", Value: convID},
		{Key: "user_id", Value: bson.D{{Key: "$in", Value: ids[:]}}},
	}

	cur, errFind := Members.DB.Collection(Members.Name).Find(reqCtx, filter)
	if errFind != nil {
		return caller, false, target, false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les membres depuis L2.",
			errFind,
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Members.Name).Operation("find_members_for_mutation").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	for cur.Next(reqCtx) {
		var m member_models.MemberPayload
		if errDec := decodeMemberPayloadFast(cur.Current, &m); errDec != nil {
			return caller, false, target, false, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les données du membre.",
				errDec,
			)
		}
		if m.UserID == callerID {
			caller = m
			callerFound = true
		}
		if m.UserID == targetID {
			target = m
			targetFound = true
		}
	}
	if errCur := cur.Err(); errCur != nil {
		return caller, false, target, false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les membres.",
			errCur,
		)
	}

	return caller, callerFound, target, targetFound, nil
}

var memberLiteProjection = bson.D{
	{Key: "conversation_id", Value: 1},
	{Key: "user_id", Value: 1},
	{Key: "role", Value: 1},
	{Key: "settings", Value: 1},
	{Key: "unread_count", Value: 1},
	{Key: "frozen_message_id", Value: 1},
	{Key: "last_read_message_id", Value: 1},
	{Key: "joined_at", Value: 1},
	{Key: "updated_at", Value: 1},
	{Key: "_id", Value: 0},
}

// MongoLoadActiveMembersLiteByConvID charge en L2 MongoDB (1 seule requête sur messaging.members,
// zéro COUNT/scan sur messaging.messages) tous les participants actifs (role >= 0) d'une conversation.
func MongoLoadActiveMembersLiteByConvID(
	ctx context.Context,
	convID int64,
	senderID int64,
) (participantIDs []int64, recipients []lite_models.MemberLiteRequest, err error) {
	if Members == nil || Members.DB == nil {
		return nil, nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Members' is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	cur, errFind := Members.DB.Collection(Members.Name).Find(
		reqCtx,
		bson.D{
			{Key: "conversation_id", Value: convID},
			{Key: "role", Value: bson.D{{Key: "$gte", Value: 0}}},
		},
		options.Find().SetProjection(memberLiteProjection),
	)
	if errFind != nil {
		return nil, nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les membres actifs depuis L2.",
			errFind,
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Members.Name).Operation("find_active_members_lite").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	participantIDs = make([]int64, 0, 64)
	recipients = make([]lite_models.MemberLiteRequest, 0, 64)

	for cur.Next(reqCtx) {
		var m lite_models.MemberLiteRequest
		var updatedAt int64
		if errDec := decodeMemberLiteFast(cur.Current, convID, &m, &updatedAt); errDec != nil {
			return nil, nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les membres actifs.",
				errDec,
			)
		}
		if m.UserID <= 0 {
			continue
		}
		participantIDs = append(participantIDs, m.UserID)
		if m.UserID != senderID {
			recipients = append(recipients, m)
		}
	}
	if errCur := cur.Err(); errCur != nil {
		return nil, nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les membres actifs.",
			errCur,
		)
	}

	return participantIDs, recipients, nil
}

// MongoLoadMembersLiteByIDsBatch charge en L2 MongoDB (1 seule requête $in sur messaging.members,
// zéro COUNT/scan sur messaging.messages) un sous-ensemble précis de membres sous forme de MemberLiteRequest.
func MongoLoadMembersLiteByIDsBatch(
	ctx context.Context,
	convID int64,
	userIDs []int64,
) ([]lite_models.MemberLiteRequest, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	if Members == nil || Members.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Members' is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	cur, errFind := Members.DB.Collection(Members.Name).Find(
		reqCtx,
		bson.D{
			{Key: "conversation_id", Value: convID},
			{Key: "user_id", Value: bson.D{{Key: "$in", Value: userIDs}}},
		},
		options.Find().SetProjection(memberLiteProjection),
	)
	if errFind != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger le lot de membres depuis L2.",
			errFind,
		)
	}
	defer func() {
		if closeErr := cur.Close(reqCtx); closeErr != nil {
			numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Members.Name).Operation("find_members_lite_batch").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	members := make([]lite_models.MemberLiteRequest, 0, len(userIDs))
	for cur.Next(reqCtx) {
		var m lite_models.MemberLiteRequest
		var updatedAt int64
		if errDec := decodeMemberLiteFast(cur.Current, convID, &m, &updatedAt); errDec != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder le lot de membres.",
				errDec,
			)
		}
		if m.UserID <= 0 {
			continue
		}
		members = append(members, m)
	}
	if errCur := cur.Err(); errCur != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur le lot de membres.",
			errCur,
		)
	}

	return members, nil
}
