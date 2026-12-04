package message_service

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeleteMessage_EnqueuesActionDelete(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	const senderID int64 = 101
	const convID int64 = 202
	const msgID int64 = 303

	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, strconv.FormatInt(senderID, 10)))

	msg := message_models.MessagePayload{
		ID:                msgID,
		ConversationID:    convID,
		SenderID:          senderID,
		MessageType:       variables.MessageTypeText,
		Content:           "hello world",
		Visibility:        true,
		AllowNewReactions: true,
		CreatedAt:         domain.NowMillis(),
		UpdatedAt:         domain.NowMillis(),
	}
	require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, msg))

	out, err := DeleteMessage(ctx, senderID, message_models.DeleteMessageInput{MessageID: msgID})
	require.NoError(t, err)
	assert.Greater(t, out.InboxUpdateAt, int64(0))

	// Wait deterministically for the async WS broadcast / Sync Ledger goroutine to finish
	// before SetupTestRedis cleanup tears down the global client.
	require.Eventually(t, func() bool {
		cnt, errCard := redis.UserSyncLedger.ZCard(ctx, senderID)
		return errCard == nil && cnt > 0
	}, 2*time.Second, 10*time.Millisecond)

	shardID := redis.GetShardID(convID)
	evts, err := redis.PopSmartBatchBlocking(ctx, shardID, 10)
	require.NoError(t, err)

	var found *redis.AsyncEvent
	for i := range evts {
		if evts[i].Type == redis.EntityMessage && evts[i].ID == msgID {
			found = &evts[i]
			break
		}
	}

	require.NotNil(t, found, "DeleteMessage must enqueue an EntityMessage event")
	assert.Equal(t, redis.ActionDelete, found.Action, "DeleteMessage must enqueue ActionDelete so SQL soft-delete & reaction purge run immediately")
	assert.Equal(t, redis.TargetAll, found.Targets)
}
