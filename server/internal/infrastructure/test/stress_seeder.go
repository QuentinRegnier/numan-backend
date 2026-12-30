package test

import (
	"context"
	"database/sql/driver"
	"strconv"
	"testing"

	infraRedis "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/goccy/go-json"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// ResetL1ForFallback is the canonical helper to call at the start of each b.N iteration
// in StressModeMongo and StressModePostgres. It stops the benchmark timer, flushes L1 Redis
// so rehydration from iteration i never pollutes iteration i+1, optionally re-seeds non-target
// prerequisites (e.g. auth session or feed pool), and restarts the timer.
func ResetL1ForFallback(b *testing.B, mode string, restorePrereqs func()) {
	b.Helper()
	if mode == StressModeRedis {
		return
	}
	b.StopTimer()
	if infraRedis.Rdb != nil {
		_ = infraRedis.Rdb.FlushDB(context.Background()).Err()
	}
	if restorePrereqs != nil {
		restorePrereqs()
	}
	b.StartTimer()
}

// SeedUsersL1 seeds up to limit users from the dataset into SpeedCache (UsersLite).
// If limit <= 0, all users in the dataset are seeded.
func (ds *StressDataset) SeedUsersL1(tb testing.TB, ctx context.Context, limit int) {
	tb.Helper()
	n := len(ds.Users)
	if limit > 0 && limit < n {
		n = limit
	}
	for i := 0; i < n; i++ {
		require.NoError(tb, cache_service.UpdateUserLiteInSpeedCache(ctx, ds.Users[i].Lite))
	}
}

// SeedPostsL1 seeds up to limit posts from the dataset into ObjectCache.
func (ds *StressDataset) SeedPostsL1(tb testing.TB, ctx context.Context, limit int) {
	tb.Helper()
	n := len(ds.Posts)
	if limit > 0 && limit < n {
		n = limit
	}
	for i := 0; i < n; i++ {
		require.NoError(tb, object_cache_service.SetPostInObjectCache(ctx, ds.Posts[i]))
	}
}

// SeedConversationsL1 seeds conversations + primary user's inbox + owner membership into L1.
func (ds *StressDataset) SeedConversationsL1(tb testing.TB, ctx context.Context, limit int) {
	tb.Helper()
	n := len(ds.Conversations)
	if limit > 0 && limit < n {
		n = limit
	}
	for i := 0; i < n; i++ {
		c := ds.Conversations[i]
		require.NoError(tb, object_cache_service.SetConversationInObjectCache(ctx, c))
		require.NoError(tb, redis.ConvParticipants.SAdd(ctx, c.ID, ds.PrimaryUserID))
		require.NoError(tb, redis.UserInbox.ZAdd(ctx, ds.PrimaryUserID, float64(c.UpdatedAt), strconv.FormatInt(c.ID, 10)))
	}
}

// SeedMegaConversationMembersL1 seeds all active members of the flagship mega-conversation into L1.
func (ds *StressDataset) SeedMegaConversationMembersL1(tb testing.TB, ctx context.Context) {
	tb.Helper()
	require.NoError(tb, object_cache_service.SetConversationInObjectCache(ctx, ds.Conversations[0]))
	for _, m := range ds.MegaMembers {
		require.NoError(tb, object_cache_service.SetMemberInObjectCache(ctx, m))
		require.NoError(tb, redis.ConvParticipants.SAdd(ctx, m.ConversationID, m.UserID))
	}
}

// SeedMegaMessagesL1 seeds all messages of the flagship mega-conversation into L1 ObjectCache.
func (ds *StressDataset) SeedMegaMessagesL1(tb testing.TB, ctx context.Context) {
	tb.Helper()
	for _, msg := range ds.MegaMessages {
		require.NoError(tb, object_cache_service.SetMessageInObjectCache(ctx, msg))
	}
}

// PostMongoDocs builds coherent BSON documents for the first limit posts.
func (ds *StressDataset) PostMongoDocs(limit int) bson.A {
	n := len(ds.Posts)
	if limit > 0 && limit < n {
		n = limit
	}
	docs := make(bson.A, 0, n)
	for i := 0; i < n; i++ {
		p := ds.Posts[i]
		tags := make(bson.A, 0, len(p.Hashtags))
		for _, t := range p.Hashtags {
			tags = append(tags, t)
		}
		docs = append(docs, bson.D{
			{Key: "id", Value: p.ID},
			{Key: "user_id", Value: p.UserID},
			{Key: "content", Value: p.Content},
			{Key: "hashtags", Value: tags},
			{Key: "visibility", Value: int32(p.Visibility)},
			{Key: "like_count", Value: int32(p.LikeCount)},
			{Key: "comment_count", Value: int32(p.CommentCount)},
			{Key: "view_count", Value: int32(p.ViewCount)},
			{Key: "lang", Value: int32(p.Lang)},
			{Key: "created_at", Value: p.CreatedAt},
			{Key: "updated_at", Value: p.UpdatedAt},
		})
	}
	return docs
}

// PostPGRows builds coherent PostgreSQL rows matching func_load_posts for the first limit posts.
func (ds *StressDataset) PostPGRows(limit int) [][]driver.Value {
	n := len(ds.Posts)
	if limit > 0 && limit < n {
		n = limit
	}
	rows := make([][]driver.Value, 0, n)
	for i := 0; i < n; i++ {
		p := ds.Posts[i]
		rows = append(rows, []driver.Value{
			p.ID, p.UserID, p.Content,
			pq.Array(p.Hashtags), pq.Array(p.IndirectHashtags), pq.Array([]string{}), pq.Array(p.MediaIDs),
			int64(p.Visibility), int64(p.PriorityLevel), nil, p.CreatedAt, p.UpdatedAt,
			int64(p.LikeCount), int64(p.CommentCount), int64(p.ViewCount), int64(p.ReportCount), p.HasMedia,
			"{}", int64(1), float64(0), float64(0),
			int64(0), int64(p.Lang), int64(p.RepostCount),
		})
	}
	return rows
}

// ConversationMongoDocs builds coherent BSON documents for the first limit conversations.
func (ds *StressDataset) ConversationMongoDocs(limit int) bson.A {
	n := len(ds.Conversations)
	if limit > 0 && limit < n {
		n = limit
	}
	docs := make(bson.A, 0, n)
	for i := 0; i < n; i++ {
		c := ds.Conversations[i]
		docs = append(docs, bson.D{
			{Key: "id", Value: c.ID},
			{Key: "type", Value: c.Type},
			{Key: "title", Value: c.Title},
			{Key: "description", Value: c.Description},
			{Key: "state", Value: c.State},
			{Key: "lang", Value: c.Lang},
			{Key: "last_message_id", Value: c.LastMessageID},
			{Key: "created_at", Value: c.CreatedAt},
			{Key: "updated_at", Value: c.UpdatedAt},
		})
	}
	return docs
}

// ConversationJSONPGRows builds coherent PostgreSQL JSON rows matching func_get_conversation_json.
func (ds *StressDataset) ConversationJSONPGRows(limit int) [][]driver.Value {
	n := len(ds.Conversations)
	if limit > 0 && limit < n {
		n = limit
	}
	rows := make([][]driver.Value, 0, n)
	for i := 0; i < n; i++ {
		raw, _ := json.Marshal(ds.Conversations[i])
		rows = append(rows, []driver.Value{raw})
	}
	return rows
}

// MegaMemberParticipantPGRows returns all 500 participant user_id rows for the mega-conversation.
func (ds *StressDataset) MegaMemberParticipantPGRows() [][]driver.Value {
	rows := make([][]driver.Value, 0, len(ds.MegaMembers))
	for _, m := range ds.MegaMembers {
		rows = append(rows, []driver.Value{m.UserID})
	}
	return rows
}

// MegaBannedPGRows returns all 100 banned member rows for the mega-conversation.
func (ds *StressDataset) MegaBannedPGRows() [][]driver.Value {
	rows := make([][]driver.Value, 0, len(ds.MegaBanned))
	for _, m := range ds.MegaBanned {
		rows = append(rows, []driver.Value{
			m.ID, m.ConversationID, m.UserID, int64(m.Role),
			m.JoinedAt, int64(m.UnreadCount), nil, nil, m.CreatedAt, m.UpdatedAt,
		})
	}
	return rows
}

// NotificationMongoDocs builds coherent BSON documents for the first limit notifications.
func (ds *StressDataset) NotificationMongoDocs(limit int) bson.A {
	n := len(ds.Notifications)
	if limit > 0 && limit < n {
		n = limit
	}
	docs := make(bson.A, 0, n)
	for i := 0; i < n; i++ {
		nf := ds.Notifications[i]
		docs = append(docs, bson.D{
			{Key: "id", Value: nf.ID},
			{Key: "user_id", Value: nf.UserID},
			{Key: "actor_id", Value: nf.ActorID},
			{Key: "type", Value: nf.Type},
			{Key: "target_id", Value: nf.TargetID},
			{Key: "is_read", Value: nf.IsRead},
			{Key: "created_at", Value: nf.CreatedAt},
		})
	}
	return docs
}
