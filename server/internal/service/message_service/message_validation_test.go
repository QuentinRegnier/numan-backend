package message_service

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertMsgServiceError(t *testing.T, err error, status int, code string) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, status, appErr.HTTPStatus)
	assert.Equal(t, code, appErr.Code)
}

func TestMessageServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// Seed conversation and member to ensure internal system messages still work while invalid payloads are blocked early
	convID := int64(9100)
	senderID := int64(50)
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:    convID,
		Type:  variables.ConversationTypeGroup,
		Title: "Valid Group",
		State: variables.ConversationStateActive,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             1,
		ConversationID: convID,
		UserID:         senderID,
		Role:           variables.MemberRoleNormal,
	}))

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	// 1. External system message must still return 403 Forbidden (anti-usurpation precedence)
	_, err = CreateMessage(ctx, senderID, convID, message_models.CreateMessageInput{
		ConversationID: convID,
		MessageType:    variables.MessageTypeSystem,
		Content:        "system",
	}, false)
	assertMsgServiceError(t, err, http.StatusForbidden, numan_error.CodeForbidden)

	// 2. Invalid external CreateMessage inputs return 400 Bad Request
	_, err = CreateMessage(ctx, senderID, convID, message_models.CreateMessageInput{
		ConversationID: convID,
		MessageType:    variables.MessageTypeText,
		Content:        "   ",
	}, false)
	assertMsgServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = CreateMessage(ctx, senderID, convID, message_models.CreateMessageInput{
		ConversationID: convID,
		MessageType:    variables.MessageTypeText,
		Content:        strings.Repeat("é", 2201),
	}, false)
	assertMsgServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = CreateMessage(ctx, senderID, convID, message_models.CreateMessageInput{
		ConversationID: convID,
		MessageType:    variables.MessageTypeMedia,
		Attachments:    nil,
	}, false)
	assertMsgServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	// 3. UpdateMessage & DeleteMessage invalid inputs
	_, err = UpdateMessage(ctx, senderID, message_models.UpdateMessageInput{MessageID: 0, Content: "hello"})
	assertMsgServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = UpdateMessage(ctx, senderID, message_models.UpdateMessageInput{MessageID: 1, Content: "   "})
	assertMsgServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = DeleteMessage(ctx, senderID, message_models.DeleteMessageInput{MessageID: 0})
	assertMsgServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	// 4. Queries & Reactions invalid inputs
	_, err = GetMessages(ctx, senderID, message_models.GetMessagesInput{ConversationID: convID, Direction: "bad"})
	assertMsgServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	_, err = GetMessageReactions(ctx, senderID, message_models.GetMessageReactionsInput{MessageID: 0})
	assertMsgServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	err = ReactToMessage(ctx, senderID, message_models.ReactMessageInput{MessageID: 1, Reaction: "   "})
	assertMsgServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	err = UnreactToMessage(ctx, senderID, message_models.UnreactMessageInput{MessageID: 0})
	assertMsgServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)

	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.Empty(t, queueKeys)

	// 5. Internal call compatibility: callers omit input.ConversationID and pass it in param 3
	out, err := CreateMessage(ctx, senderID, convID, message_models.CreateMessageInput{
		MessageType: variables.MessageTypeSystem,
		Content:     "User joined",
	}, true)
	require.NoError(t, err)
	assert.NotZero(t, out.MessageID)
}

func TestMessageServices_ErrorPaths_NoDoubleWrap(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	convID := int64(9200)
	senderID := int64(51)
	msgID := int64(92001)

	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:    convID,
		Type:  variables.ConversationTypeGroup,
		Title: "Error Path Group",
		State: variables.ConversationStateActive,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             10,
		ConversationID: convID,
		UserID:         senderID,
		Role:           variables.MemberRoleNormal,
	}))
	require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, message_models.MessagePayload{
		ID:                msgID,
		ConversationID:    convID,
		SenderID:          senderID,
		MessageType:       variables.MessageTypeText,
		Visibility:        true,
		Content:           "initial",
		AllowNewReactions: true,
		CreatedAt:         1000,
		UpdatedAt:         1000,
	}))

	assertNoDoubleWrap := func(t *testing.T, err error, expectedStatus int, expectedCode string) {
		t.Helper()
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, expectedStatus, appErr.HTTPStatus)
		assert.Equal(t, expectedCode, appErr.Code)
		innerAppErr, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.Nil(t, innerAppErr)
		assert.False(t, innerIsAppErr)
	}

	t.Run("UpdateMessage propagates EnqueueDB error without double-wrapping", func(t *testing.T) {
		mr.SetFailCmd("RPUSH", numan_error.New("simulated rpush error"))
		t.Cleanup(func() { mr.SetFailCmd("RPUSH", nil) })

		_, err := UpdateMessage(ctx, senderID, message_models.UpdateMessageInput{
			MessageID: msgID,
			Content:   "updated content",
		})
		assertNoDoubleWrap(t, err, http.StatusInternalServerError, numan_error.CodeInternalError)
	})

	t.Run("ReactToMessage propagates EnqueueDB error without double-wrapping", func(t *testing.T) {
		mr.SetFailCmd("RPUSH", numan_error.New("simulated rpush error"))
		t.Cleanup(func() { mr.SetFailCmd("RPUSH", nil) })

		err := ReactToMessage(ctx, senderID, message_models.ReactMessageInput{
			MessageID: msgID,
			Reaction:  "🔥",
		})
		assertNoDoubleWrap(t, err, http.StatusInternalServerError, numan_error.CodeInternalError)
	})

	t.Run("UnreactToMessage propagates EnqueueDB error without double-wrapping", func(t *testing.T) {
		mr.SetFailCmd("RPUSH", numan_error.New("simulated rpush error"))
		t.Cleanup(func() { mr.SetFailCmd("RPUSH", nil) })

		err := UnreactToMessage(ctx, senderID, message_models.UnreactMessageInput{
			MessageID: msgID,
		})
		assertNoDoubleWrap(t, err, http.StatusInternalServerError, numan_error.CodeInternalError)
	})

	t.Run("DeleteMessage propagates EnqueueDB error without double-wrapping", func(t *testing.T) {
		mr.SetFailCmd("RPUSH", numan_error.New("simulated rpush error"))
		t.Cleanup(func() { mr.SetFailCmd("RPUSH", nil) })

		_, err := DeleteMessage(ctx, senderID, message_models.DeleteMessageInput{
			MessageID: msgID,
		})
		assertNoDoubleWrap(t, err, http.StatusInternalServerError, numan_error.CodeInternalError)
	})
}
