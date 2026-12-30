package mongo

import (
	"context"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// fullInboxResult est le type consolidé retournant les payloads complets depuis Mongo
type fullInboxResult struct {
	Conversation conversation_models.ConversationPayload
	Member       member_models.MemberPayload
}

type memberConvIDProjection struct {
	ConversationID int64 `bson:"conversation_id"`
}

// MongoLoadConversationPaginated charge l'inbox paginée d'un utilisateur depuis L2 (MongoDB)
// en 3 requêtes Find indexées (sans $lookup) :
//  1. Scan couvert sur messaging.members ({user_id: 1, conversation_id: 1}) pour extraire les convIDs.
//  2. Find paginé & trié côté MongoDB sur messaging.conversations ({id: {$in}, state: 0},
//     tri déterministe {last_message_id: -1, id: -1}, skip/limit) — ne transfère que la page demandée.
//  3. Find ciblé sur messaging.members ({user_id, conversation_id: {$in: pageConvIDs}}) — ne charge
//     aucun membre hors de la page demandée.
func MongoLoadConversationPaginated(ctx context.Context, userID int64, limit int64, offset int64) ([]fullInboxResult, error) {
	if Members == nil || Conversations == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collections 'Members' or 'Conversations' are not initialized"),
		)
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		return []fullInboxResult{}, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	// ── ÉTAPE 1 : SCAN COUVERT SUR L'INDEX {user_id: 1, conversation_id: 1} ──
	memProjOpts := options.Find().SetProjection(bson.D{
		{Key: "conversation_id", Value: 1},
		{Key: "_id", Value: 0},
	})
	memIDCursor, err := Members.DB.Collection(Members.Name).Find(
		queryCtx,
		bson.D{{Key: "user_id", Value: userID}},
		memProjOpts,
	)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les conversations.",
			err,
		)
	}
	var rawConvIDs []memberConvIDProjection
	errDecodeIDs := memIDCursor.All(queryCtx, &rawConvIDs)
	if closeErr := memIDCursor.Close(queryCtx); closeErr != nil {
		numan_log.Warn(queryCtx).Dep(numan_log.DepMongo).Collection(Members.Name).Operation("load_conversation_paginated_ids").Err(closeErr).Msg("mongo_cursor_close_failed")
	}
	if errDecodeIDs != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder les identifiants de conversation.",
			errDecodeIDs,
		)
	}
	if len(rawConvIDs) == 0 {
		return []fullInboxResult{}, nil
	}

	seenConv := make(map[int64]struct{}, len(rawConvIDs))
	convIDs := make([]int64, 0, len(rawConvIDs))
	for i := range rawConvIDs {
		cid := rawConvIDs[i].ConversationID
		if cid == 0 {
			continue
		}
		if _, dup := seenConv[cid]; !dup {
			seenConv[cid] = struct{}{}
			convIDs = append(convIDs, cid)
		}
	}
	if len(convIDs) == 0 {
		return []fullInboxResult{}, nil
	}

	// ── ÉTAPE 2 : FIND PAGINÉ & TRI DÉTERMINISTE SUR messaging.conversations ─
	convFindOpts := options.Find().
		SetSort(bson.D{
			{Key: "last_message_id", Value: -1},
			{Key: "id", Value: -1},
		}).
		SetSkip(offset).
		SetLimit(limit)

	convCursor, err := Conversations.DB.Collection(Conversations.Name).Find(
		queryCtx,
		bson.D{
			{Key: "id", Value: bson.D{{Key: "$in", Value: convIDs}}},
			{Key: "state", Value: 0},
		},
		convFindOpts,
	)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les conversations.",
			err,
		)
	}
	var pageConvs []conversation_models.ConversationPayload
	errDecodeConvs := convCursor.All(queryCtx, &pageConvs)
	if closeErr := convCursor.Close(queryCtx); closeErr != nil {
		numan_log.Warn(queryCtx).Dep(numan_log.DepMongo).Collection(Conversations.Name).Operation("load_conversation_paginated_convs").Err(closeErr).Msg("mongo_cursor_close_failed")
	}
	if errDecodeConvs != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de décoder les données de conversation.",
			errDecodeConvs,
		)
	}
	if len(pageConvs) == 0 {
		return []fullInboxResult{}, nil
	}

	pageConvIDs := make([]int64, len(pageConvs))
	for i := range pageConvs {
		pageConvIDs[i] = pageConvs[i].ID
	}

	// ── ÉTAPE 3 : FIND CIBLÉ DES MEMBRES DE LA PAGE UNIQUEMENT ──────────────
	memCursor, err := Members.DB.Collection(Members.Name).Find(
		queryCtx,
		bson.D{
			{Key: "user_id", Value: userID},
			{Key: "conversation_id", Value: bson.D{{Key: "$in", Value: pageConvIDs}}},
		},
	)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les données des membres.",
			err,
		)
	}
	var pageMembers []member_models.MemberPayload
	errDecodeMems := memCursor.All(queryCtx, &pageMembers)
	if closeErr := memCursor.Close(queryCtx); closeErr != nil {
		numan_log.Warn(queryCtx).Dep(numan_log.DepMongo).Collection(Members.Name).Operation("load_conversation_paginated_members").Err(closeErr).Msg("mongo_cursor_close_failed")
	}
	if errDecodeMems != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les données du membre.",
			errDecodeMems,
		)
	}

	memByConv := make(map[int64]member_models.MemberPayload, len(pageMembers))
	for i := range pageMembers {
		m := pageMembers[i]
		if _, exists := memByConv[m.ConversationID]; !exists {
			memByConv[m.ConversationID] = m
		}
	}

	// Assemblage INNER JOIN dans l'ordre exact retourné par MongoDB (last_message_id DESC, id DESC)
	results := make([]fullInboxResult, 0, len(pageConvs))
	for i := range pageConvs {
		conv := pageConvs[i]
		mem, ok := memByConv[conv.ID]
		if !ok {
			continue
		}
		results = append(results, fullInboxResult{
			Conversation: conv,
			Member:       mem,
		})
	}

	return results, nil
}
