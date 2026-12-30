package test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infraMongo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/mongo"
	infraPostgres "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	infraRedis "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/goccy/go-json"
	"github.com/lib/pq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	mongodrv "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"
)

// Default endpoints matching docker-compose.bench.yml (dedicated ports so they
// never collide with docker-compose.dev.yml on 6379 / 27017 / 5432).
const (
	defaultRealRedisAddr   = "127.0.0.1:6389"
	defaultRealMongoURI    = "mongodb://127.0.0.1:27018"
	defaultRealPostgresDSN = "postgres://postgres:postgres@127.0.0.1:5433/numan_bench?sslmode=disable"
)

// RealBenchEnv holds live clients connected to ephemeral Docker instances of
// Redis 7, MongoDB 7, and PostgreSQL 16 (initialized with server/schema.sql).
type RealBenchEnv struct {
	Redis    *redis.Client
	Mongo    *mongodrv.Client
	MongoDB  *mongodrv.Database
	Postgres *sql.DB
}

// IsRealBenchEnabled returns true when NUMAN_REAL_BENCH=1 is set.
func IsRealBenchEnabled() bool {
	return os.Getenv("NUMAN_REAL_BENCH") == "1"
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// SetupRealBenchEnvTB connects to real Redis 7, MongoDB 7, and PostgreSQL 16 instances
// (started via `make bench-up`), wires all production infrastructure globals
// (infraRedis.Rdb, infraMongo.MongoClient + all 20 mongo.* collections,
// infraPostgres.PostgresDB & PostgresReadDB), and restores them cleanly in tb.Cleanup.
//
// If NUMAN_REAL_BENCH != "1", the test/benchmark is skipped cleanly.
var (
	sharedRealMu      sync.Mutex
	sharedRealEnv     *RealBenchEnv
	sharedRealInitKey string
)

func getOrConnectSharedRealEnv(tb testing.TB) *RealBenchEnv {
	tb.Helper()
	redisAddr := envOrDefault("REAL_REDIS_ADDR", defaultRealRedisAddr)
	redisPass := os.Getenv("REAL_REDIS_PASSWORD")
	mongoURI := envOrDefault("REAL_MONGO_URI", defaultRealMongoURI)
	dbName := envOrDefault("REAL_MONGO_DB", variables.MongoDatabaseName)
	pgDSN := envOrDefault("REAL_POSTGRES_DSN", defaultRealPostgresDSN)
	key := redisAddr + "|" + mongoURI + "|" + dbName + "|" + pgDSN

	sharedRealMu.Lock()
	defer sharedRealMu.Unlock()

	if sharedRealEnv != nil && sharedRealInitKey == key {
		return sharedRealEnv
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	rdb := redis.NewClient(&redis.Options{
		Addr:     redisAddr,
		Password: redisPass,
	})
	require.NoError(tb, rdb.Ping(ctx).Err(), "redis 7 unreachable at %s (did you run `make bench-up`?)", redisAddr)

	mc, err := mongodrv.Connect(ctx, options.Client().ApplyURI(mongoURI))
	require.NoError(tb, err, "mongo 7 connect failed at %s", mongoURI)
	require.NoError(tb, mc.Ping(ctx, readpref.Primary()), "mongo 7 unreachable at %s", mongoURI)
	mdb := mc.Database(dbName)

	pgDB, err := sql.Open("postgres", pgDSN)
	require.NoError(tb, err, "postgres 16 open failed")
	pgDB.SetMaxOpenConns(25)
	pgDB.SetMaxIdleConns(25)
	pgDB.SetConnMaxLifetime(5 * time.Minute)
	require.NoError(tb, pgDB.PingContext(ctx), "postgres 16 unreachable at %s", pgDSN)

	sharedRealEnv = &RealBenchEnv{
		Redis:    rdb,
		Mongo:    mc,
		MongoDB:  mdb,
		Postgres: pgDB,
	}
	sharedRealInitKey = key
	return sharedRealEnv
}

func SetupRealBenchEnvTB(tb testing.TB) *RealBenchEnv {
	tb.Helper()
	if !IsRealBenchEnabled() {
		tb.Skip("real Docker benchmark skipped (run `make bench-up` then set NUMAN_REAL_BENCH=1)")
	}

	env := getOrConnectSharedRealEnv(tb)

	// Save & swap globals so existing services/handlers transparently hit real DBs.
	origRdb := infraRedis.Rdb
	origRdbCore := infraRedis.RdbCore
	origRdbObjects := infraRedis.RdbObjects
	origRdbPubSub := infraRedis.RdbPubSub
	origMongoClient := infraMongo.MongoClient
	origPg := infraPostgres.PostgresDB
	origPgRead := infraPostgres.PostgresReadDB
	restoreColls := ResetCollections()

	infraRedis.Rdb = env.Redis
	infraRedis.RdbCore = env.Redis
	infraRedis.RdbObjects = env.Redis
	infraRedis.RdbPubSub = env.Redis
	repoRedis.InitCacheDatabase()
	infraMongo.MongoClient = env.Mongo
	infraPostgres.PostgresDB = env.Postgres
	infraPostgres.PostgresReadDB = env.Postgres

	// Wire all 20 production MongoDB collections (auth.users, content.posts,
	// messaging.conversations, messaging.members, etc.) to the live Mongo 7 client.
	mongo.InitCacheDatabase()

	tb.Cleanup(func() {
		infraRedis.Rdb = origRdb
		infraRedis.RdbCore = origRdbCore
		infraRedis.RdbObjects = origRdbObjects
		infraRedis.RdbPubSub = origRdbPubSub
		if origRdb != nil {
			repoRedis.InitCacheDatabase()
		}
		infraMongo.MongoClient = origMongoClient
		infraPostgres.PostgresDB = origPg
		infraPostgres.PostgresReadDB = origPgRead
		restoreColls()
	})

	return env
}

// SetupRealRedisTB connects to the real Redis 7 benchmark container (:6389),
// flushes the active DB for isolation, wires infraRedis globals + repoRedis,
// and restores globals + closes the client in tb.Cleanup.
func SetupRealRedisTB(tb testing.TB) *redis.Client {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	redisAddr := envOrDefault("REAL_REDIS_ADDR", defaultRealRedisAddr)
	redisPass := os.Getenv("REAL_REDIS_PASSWORD")
	rdb := redis.NewClient(&redis.Options{
		Addr:     redisAddr,
		Password: redisPass,
	})
	require.NoError(tb, rdb.Ping(ctx).Err(), "redis 7 unreachable at %s (did you run `make bench-up`?)", redisAddr)
	require.NoError(tb, rdb.FlushDB(ctx).Err(), "redis 7 flush failed")

	origRdb := infraRedis.Rdb
	origRdbCore := infraRedis.RdbCore
	origRdbObjects := infraRedis.RdbObjects
	origRdbPubSub := infraRedis.RdbPubSub

	infraRedis.Rdb = rdb
	infraRedis.RdbCore = rdb
	infraRedis.RdbObjects = rdb
	infraRedis.RdbPubSub = rdb
	repoRedis.InitCacheDatabase()

	tb.Cleanup(func() {
		infraRedis.Rdb = origRdb
		infraRedis.RdbCore = origRdbCore
		infraRedis.RdbObjects = origRdbObjects
		infraRedis.RdbPubSub = origRdbPubSub
		if origRdb != nil {
			repoRedis.InitCacheDatabase()
		}
		_ = rdb.Close()
	})

	return rdb
}

// FlushRedis clears the active Redis 7 database (for L1 miss -> L2/L3 fallback iterations).
func (e *RealBenchEnv) FlushRedis(ctx context.Context) error {
	return e.Redis.FlushDB(ctx).Err()
}

// CleanMongo drops the benchmark MongoDB database so each suite starts clean.
func (e *RealBenchEnv) CleanMongo(ctx context.Context) error {
	return e.MongoDB.Drop(ctx)
}

// TruncatePostgres truncates the core relational tables in PostgreSQL 16 cleanly.
func (e *RealBenchEnv) TruncatePostgres(ctx context.Context) error {
	_, err := e.Postgres.ExecContext(ctx, `
		TRUNCATE TABLE
			messaging.messages,
			messaging.members,
			messaging.conversations,
			content.reposts,
			content.likes,
			content.saved,
			content.comments,
			content.media,
			content.posts,
			auth.relations,
			auth.user_settings,
			auth.users
		CASCADE
	`)
	return err
}

// ResetAll resets Redis 7, MongoDB 7, and PostgreSQL 16 to a clean state.
func (e *RealBenchEnv) ResetAll(ctx context.Context) error {
	if err := e.FlushRedis(ctx); err != nil {
		return numan_error.Errorf("flush redis: %w", err)
	}
	if err := e.CleanMongo(ctx); err != nil {
		return numan_error.Errorf("clean mongo: %w", err)
	}
	if err := e.TruncatePostgres(ctx); err != nil {
		return numan_error.Errorf("truncate postgres: %w", err)
	}
	return nil
}

// SeedRealRedis populates Redis 7 (L1) with the deterministic StressDataset.
func (e *RealBenchEnv) SeedRealRedis(tb testing.TB, ctx context.Context, ds *StressDataset) {
	tb.Helper()
	ds.SeedUsersL1(tb, ctx, 0)
	ds.SeedPostsL1(tb, ctx, 0)
	ds.SeedConversationsL1(tb, ctx, 0)
	ds.SeedMegaConversationMembersL1(tb, ctx)
	ds.SeedMegaMessagesL1(tb, ctx)
}

// SeedRealMongo populates MongoDB 7 (L2) with the exact same StressDataset documents.
func (e *RealBenchEnv) SeedRealMongo(tb testing.TB, ctx context.Context, ds *StressDataset) {
	tb.Helper()

	userDocs := make([]any, 0, len(ds.Users))
	for _, u := range ds.Users {
		userDocs = append(userDocs, bson.D{
			{Key: "id", Value: u.Lite.ID},
			{Key: "username", Value: u.Lite.Username},
			{Key: "email", Value: u.Email},
			{Key: "first_name", Value: u.Lite.FirstName},
			{Key: "last_name", Value: u.Lite.LastName},
			{Key: "bio", Value: u.Lite.Bio},
			{Key: "profile_picture_id", Value: u.Lite.ProfilePictureID},
			{Key: "grade", Value: u.Lite.Grade},
			{Key: "trust_score", Value: u.Lite.TrustScore},
			{Key: "created_at", Value: ds.NowMs},
			{Key: "updated_at", Value: ds.NowMs},
		})
	}
	if len(userDocs) > 0 {
		_, err := e.MongoDB.Collection("auth.users").InsertMany(ctx, userDocs)
		require.NoError(tb, err)
	}

	postDocs := ds.PostMongoDocs(0)
	if len(postDocs) > 0 {
		_, err := e.MongoDB.Collection("content.posts").InsertMany(ctx, []any(postDocs))
		require.NoError(tb, err)
	}

	convDocs := ds.ConversationMongoDocs(0)
	if len(convDocs) > 0 {
		_, err := e.MongoDB.Collection("messaging.conversations").InsertMany(ctx, []any(convDocs))
		require.NoError(tb, err)
	}

	memberDocs := make([]any, 0, len(ds.MegaMembers)+len(ds.MegaBanned))
	for _, m := range ds.MegaMembers {
		memberDocs = append(memberDocs, bson.D{
			{Key: "id", Value: m.ID},
			{Key: "conversation_id", Value: m.ConversationID},
			{Key: "user_id", Value: m.UserID},
			{Key: "role", Value: m.Role},
			{Key: "joined_at", Value: m.JoinedAt},
			{Key: "unread_count", Value: m.UnreadCount},
			{Key: "created_at", Value: m.CreatedAt},
			{Key: "updated_at", Value: m.UpdatedAt},
		})
	}
	for _, m := range ds.MegaBanned {
		memberDocs = append(memberDocs, bson.D{
			{Key: "id", Value: m.ID},
			{Key: "conversation_id", Value: m.ConversationID},
			{Key: "user_id", Value: m.UserID},
			{Key: "role", Value: m.Role},
			{Key: "joined_at", Value: m.JoinedAt},
			{Key: "unread_count", Value: m.UnreadCount},
			{Key: "created_at", Value: m.CreatedAt},
			{Key: "updated_at", Value: m.UpdatedAt},
		})
	}
	if len(memberDocs) > 0 {
		_, err := e.MongoDB.Collection("messaging.members").InsertMany(ctx, memberDocs)
		require.NoError(tb, err)
	}

	msgDocs := make([]any, 0, len(ds.MegaMessages))
	for _, m := range ds.MegaMessages {
		msgDocs = append(msgDocs, bson.D{
			{Key: "id", Value: m.ID},
			{Key: "conversation_id", Value: m.ConversationID},
			{Key: "sender_id", Value: m.SenderID},
			{Key: "content", Value: m.Content},
			{Key: "message_type", Value: int(m.MessageType)},
			{Key: "visibility", Value: true},
			{Key: "allow_new_reactions", Value: true},
			{Key: "created_at", Value: m.CreatedAt},
			{Key: "updated_at", Value: m.UpdatedAt},
		})
	}
	if len(msgDocs) > 0 {
		_, err := e.MongoDB.Collection("messaging.messages").InsertMany(ctx, msgDocs)
		require.NoError(tb, err)
	}

	notifDocs := ds.NotificationMongoDocs(0)
	if len(notifDocs) > 0 {
		_, err := e.MongoDB.Collection("activity.notifications").InsertMany(ctx, []any(notifDocs))
		require.NoError(tb, err)
	}

	settingsDocs := make([]any, 0, len(ds.Users))
	for i, u := range ds.Users {
		settingsDocs = append(settingsDocs, bson.D{
			{Key: "id", Value: int64(i + 1)},
			{Key: "user_id", Value: u.Lite.ID},
			{Key: "updated_at", Value: ds.NowMs},
		})
	}
	if len(settingsDocs) > 0 {
		_, err := e.MongoDB.Collection("auth.user_settings").InsertMany(ctx, settingsDocs)
		require.NoError(tb, err)
	}

	commentDocs := make([]any, 0, len(ds.HotComments))
	for _, c := range ds.HotComments {
		commentDocs = append(commentDocs, bson.D{
			{Key: "id", Value: c.ID},
			{Key: "post_id", Value: c.PostID},
			{Key: "postid", Value: c.PostID},
			{Key: "user_id", Value: c.UserID},
			{Key: "userid", Value: c.UserID},
			{Key: "content", Value: c.Content},
			{Key: "visibility", Value: int32(c.Visibility)},
			{Key: "like_count", Value: int32(c.LikeCount)},
			{Key: "score", Value: int32(c.Score)},
			{Key: "created_at", Value: c.CreatedAt},
			{Key: "updated_at", Value: c.UpdatedAt},
		})
	}
	if len(commentDocs) > 0 {
		_, err := e.MongoDB.Collection("content.comments").InsertMany(ctx, commentDocs)
		require.NoError(tb, err)
	}

	likeDocs := make([]any, 0, len(ds.HotLikes))
	for _, l := range ds.HotLikes {
		likeDocs = append(likeDocs, bson.D{
			{Key: "id", Value: l.ID},
			{Key: "target_type", Value: int32(l.TargetType)},
			{Key: "target_id", Value: l.TargetID},
			{Key: "user_id", Value: l.UserID},
			{Key: "created_at", Value: l.CreatedAt.UTC().Format(time.RFC3339)},
		})
	}
	if len(likeDocs) > 0 {
		_, err := e.MongoDB.Collection("content.likes").InsertMany(ctx, likeDocs)
		require.NoError(tb, err)
	}

	relDocs := make([]any, 0, len(ds.Followers)+len(ds.Friends)+len(ds.Blocked))
	for _, rel := range append(append(ds.Followers, ds.Friends...), ds.Blocked...) {
		relDocs = append(relDocs, bson.D{
			{Key: "id", Value: rel.ID},
			{Key: "sender_id", Value: rel.SenderID},
			{Key: "target_id", Value: rel.TargetID},
			{Key: "state", Value: rel.State},
			{Key: "created_at", Value: rel.CreatedAt},
		})
	}
	if len(relDocs) > 0 {
		_, err := e.MongoDB.Collection("auth.relations").InsertMany(ctx, relDocs)
		require.NoError(tb, err)
	}

	savedDocs := make([]any, 0, min(150, len(ds.Posts)))
	for i := 0; i < 150 && i < len(ds.Posts); i++ {
		savedDocs = append(savedDocs, bson.D{
			{Key: "id", Value: int64(900001 + i)},
			{Key: "user_id", Value: ds.PrimaryUserID},
			{Key: "post_id", Value: ds.Posts[i].ID},
			{Key: "created_at", Value: ds.NowMs - int64(i*1000)},
		})
	}
	if len(savedDocs) > 0 {
		_, err := e.MongoDB.Collection("content.saved").InsertMany(ctx, savedDocs)
		require.NoError(tb, err)
	}

	repostDocs := make([]any, 0, min(150, len(ds.Posts)))
	for i := 0; i < 150 && i < len(ds.Posts); i++ {
		repostDocs = append(repostDocs, bson.D{
			{Key: "id", Value: int64(800001 + i)},
			{Key: "user_id", Value: ds.PrimaryUserID},
			{Key: "original_post_id", Value: ds.Posts[i].ID},
			{Key: "created_at", Value: ds.NowMs - int64(i*1000)},
		})
	}
	if len(repostDocs) > 0 {
		_, err := e.MongoDB.Collection("content.reposts").InsertMany(ctx, repostDocs)
		require.NoError(tb, err)
	}

	mediaDocs := make([]any, 0, 50)
	for i := range 50 {
		mid := int64(500000 + i)
		mediaDocs = append(mediaDocs, bson.D{
			{Key: "id", Value: mid},
			{Key: "owner_id", Value: ds.PrimaryUserID},
			{Key: "storage_path", Value: fmt.Sprintf("posts/%d.avif", mid)},
			{Key: "visibility", Value: int32(variables.MediaVisibilityPublic)},
			{Key: "created_at", Value: ds.NowMs},
			{Key: "updated_at", Value: ds.NowMs},
		})
	}
	if len(mediaDocs) > 0 {
		_, err := e.MongoDB.Collection("content.media").InsertMany(ctx, mediaDocs)
		require.NoError(tb, err)
	}
}

// SeedRealPostgres populates PostgreSQL 16 (L3) using pq.CopyIn in strict FK topological order
// matching server/schema.sql (auth.users -> content.posts -> messaging.conversations ->
// messaging.members -> messaging.messages).
func (e *RealBenchEnv) SeedRealPostgres(tb testing.TB, ctx context.Context, ds *StressDataset) {
	tb.Helper()

	tx, err := e.Postgres.BeginTx(ctx, nil)
	require.NoError(tb, err)
	defer func() { _ = tx.Rollback() }()

	// 1. auth.users (active users + synthetic banned/muted/request user IDs so FKs stay valid)
	stmtUsers, err := tx.PrepareContext(ctx, pq.CopyInSchema("auth", "users",
		"id", "username", "email", "password_hash", "first_name", "last_name",
		"bio", "profile_picture_id", "grade", "trust_score", "created_at", "updated_at",
	))
	require.NoError(tb, err)
	for _, u := range ds.Users {
		_, err = stmtUsers.ExecContext(ctx,
			u.Lite.ID, u.Lite.Username, u.Email, "$2a$10$benchhashplaceholder",
			u.Lite.FirstName, u.Lite.LastName, u.Lite.Bio, u.Lite.ProfilePictureID,
			u.Lite.Grade, u.Lite.TrustScore, ds.NowMs, ds.NowMs,
		)
		require.NoError(tb, err)
	}
	for _, m := range ds.MegaBanned {
		_, err = stmtUsers.ExecContext(ctx,
			m.UserID, fmt.Sprintf("banned_%d", m.UserID), fmt.Sprintf("banned_%d@numan.bench.local", m.UserID),
			"$2a$10$benchhashplaceholder", "Banned", "User", "", nil, 0, 0.20, ds.NowMs, ds.NowMs,
		)
		require.NoError(tb, err)
	}
	_, err = stmtUsers.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtUsers.Close())

	// 2. content.posts
	stmtPosts, err := tx.PrepareContext(ctx, pq.CopyInSchema("content", "posts",
		"id", "user_id", "content", "hashtags", "indirect_hashtags", "identifiers", "media_ids",
		"visibility", "priority_level", "like_count", "comment_count", "view_count", "repost_count",
		"report_count", "has_media", "lang", "created_at", "updated_at",
	))
	require.NoError(tb, err)
	for _, p := range ds.Posts {
		_, err = stmtPosts.ExecContext(ctx,
			p.ID, p.UserID, p.Content,
			pq.Array(p.Hashtags), pq.Array(p.IndirectHashtags), pq.Array(p.Identifiers), pq.Array(p.MediaIDs),
			p.Visibility, p.PriorityLevel, p.LikeCount, p.CommentCount, p.ViewCount, p.RepostCount,
			p.ReportCount, p.HasMedia, p.Lang, p.CreatedAt, p.UpdatedAt,
		)
		require.NoError(tb, err)
	}
	_, err = stmtPosts.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtPosts.Close())

	// 3. messaging.conversations
	stmtConvs, err := tx.PrepareContext(ctx, pq.CopyInSchema("messaging", "conversations",
		"id", "type", "title", "description", "avatar_id", "last_message_id",
		"state", "settings", "lang", "created_at", "updated_at",
	))
	require.NoError(tb, err)
	for _, c := range ds.Conversations {
		settingsJSON, _ := json.Marshal(c.Settings)
		var langVal any
		if c.Type == variables.ConversationTypeCommunityPub && c.Lang != "" {
			langVal = c.Lang
		}
		_, err = stmtConvs.ExecContext(ctx,
			c.ID, c.Type, c.Title, c.Description, c.AvatarID, c.LastMessageID,
			c.State, string(settingsJSON), langVal, c.CreatedAt, c.UpdatedAt,
		)
		require.NoError(tb, err)
	}
	_, err = stmtConvs.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtConvs.Close())

	// 4. messaging.members
	stmtMembers, err := tx.PrepareContext(ctx, pq.CopyInSchema("messaging", "members",
		"id", "conversation_id", "user_id", "role", "settings",
		"joined_at", "unread_count", "created_at", "updated_at",
	))
	require.NoError(tb, err)
	for _, m := range append(ds.MegaMembers, ds.MegaBanned...) {
		settingsJSON, _ := json.Marshal(m.Settings)
		_, err = stmtMembers.ExecContext(ctx,
			m.ID, m.ConversationID, m.UserID, m.Role, string(settingsJSON),
			m.JoinedAt, m.UnreadCount, m.CreatedAt, m.UpdatedAt,
		)
		require.NoError(tb, err)
	}
	_, err = stmtMembers.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtMembers.Close())

	// 5. messaging.messages
	stmtMsgs, err := tx.PrepareContext(ctx, pq.CopyInSchema("messaging", "messages",
		"id", "conversation_id", "sender_id", "message_type", "content", "created_at", "updated_at",
	))
	require.NoError(tb, err)
	for _, msg := range ds.MegaMessages {
		_, err = stmtMsgs.ExecContext(ctx,
			msg.ID, msg.ConversationID, msg.SenderID, msg.MessageType,
			msg.Content, msg.CreatedAt, msg.UpdatedAt,
		)
		require.NoError(tb, err)
	}
	_, err = stmtMsgs.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtMsgs.Close())

	// 6. auth.user_settings
	stmtSettings, err := tx.PrepareContext(ctx, pq.CopyInSchema("auth", "user_settings",
		"id", "user_id", "privacy", "notifications", "display_and_content",
		"telemetry_lang_weights", "created_at", "updated_at",
	))
	require.NoError(tb, err)
	for i, u := range ds.Users {
		_, err = stmtSettings.ExecContext(ctx,
			int64(i+1), u.Lite.ID, `{}`, `{}`, `{}`, `{}`, ds.NowMs, ds.NowMs,
		)
		require.NoError(tb, err)
	}
	_, err = stmtSettings.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtSettings.Close())

	// 7. auth.relations (deduplicated by (primary_id, secondary_id) for unique constraint)
	stmtRels, err := tx.PrepareContext(ctx, pq.CopyInSchema("auth", "relations",
		"id", "primary_id", "secondary_id", "state", "created_at", "updated_at",
	))
	require.NoError(tb, err)
	seenRel := make(map[[2]int64]struct{}, len(ds.Followers)+len(ds.Friends)+len(ds.Blocked))
	for _, rel := range append(append(ds.Followers, ds.Friends...), ds.Blocked...) {
		pair := [2]int64{rel.SenderID, rel.TargetID}
		if _, dup := seenRel[pair]; dup {
			continue
		}
		seenRel[pair] = struct{}{}
		_, err = stmtRels.ExecContext(ctx,
			rel.ID, rel.SenderID, rel.TargetID, rel.State, rel.CreatedAt, rel.CreatedAt,
		)
		require.NoError(tb, err)
	}
	_, err = stmtRels.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtRels.Close())

	// 8. content.comments
	stmtComments, err := tx.PrepareContext(ctx, pq.CopyInSchema("content", "comments",
		"id", "post_id", "user_id", "content", "visibility", "like_count", "score", "created_at", "updated_at",
	))
	require.NoError(tb, err)
	for _, c := range ds.HotComments {
		_, err = stmtComments.ExecContext(ctx,
			c.ID, c.PostID, c.UserID, c.Content, c.Visibility, c.LikeCount, c.Score, c.CreatedAt, c.UpdatedAt,
		)
		require.NoError(tb, err)
	}
	_, err = stmtComments.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtComments.Close())

	// 9. content.likes
	stmtLikes, err := tx.PrepareContext(ctx, pq.CopyInSchema("content", "likes",
		"id", "target_type", "target_id", "user_id", "created_at",
	))
	require.NoError(tb, err)
	for _, l := range ds.HotLikes {
		_, err = stmtLikes.ExecContext(ctx,
			l.ID, l.TargetType, l.TargetID, l.UserID, l.CreatedAt,
		)
		require.NoError(tb, err)
	}
	_, err = stmtLikes.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtLikes.Close())

	// 10. content.saved
	stmtSaved, err := tx.PrepareContext(ctx, pq.CopyInSchema("content", "saved",
		"id", "user_id", "post_id", "created_at",
	))
	require.NoError(tb, err)
	for i := 0; i < 150 && i < len(ds.Posts); i++ {
		_, err = stmtSaved.ExecContext(ctx,
			int64(900001+i), ds.PrimaryUserID, ds.Posts[i].ID, ds.NowMs-int64(i*1000),
		)
		require.NoError(tb, err)
	}
	_, err = stmtSaved.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtSaved.Close())

	// 11. content.reposts
	stmtReposts, err := tx.PrepareContext(ctx, pq.CopyInSchema("content", "reposts",
		"id", "user_id", "original_post_id", "created_at",
	))
	require.NoError(tb, err)
	for i := 0; i < 150 && i < len(ds.Posts); i++ {
		_, err = stmtReposts.ExecContext(ctx,
			int64(800001+i), ds.PrimaryUserID, ds.Posts[i].ID, ds.NowMs-int64(i*1000),
		)
		require.NoError(tb, err)
	}
	_, err = stmtReposts.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtReposts.Close())

	// 12. content.media
	stmtMedia, err := tx.PrepareContext(ctx, pq.CopyInSchema("content", "media",
		"id", "owner_id", "storage_path", "visibility", "created_at", "updated_at",
	))
	require.NoError(tb, err)
	for i := range 50 {
		mid := int64(500000 + i)
		_, err = stmtMedia.ExecContext(ctx,
			mid, ds.PrimaryUserID, fmt.Sprintf("posts/%d.avif", mid),
			variables.MediaVisibilityPublic, ds.NowMs, ds.NowMs,
		)
		require.NoError(tb, err)
	}
	_, err = stmtMedia.ExecContext(ctx)
	require.NoError(tb, err)
	require.NoError(tb, stmtMedia.Close())

	require.NoError(tb, tx.Commit())
}

// SeedRealDataset seeds all three real tiers (Redis 7, MongoDB 7, PostgreSQL 16)
// from the exact same StressDataset after resetting them cleanly.
func (e *RealBenchEnv) SeedRealDataset(tb testing.TB, ctx context.Context, ds *StressDataset) {
	tb.Helper()
	var err error
	for range 10 {
		if err = e.ResetAll(ctx); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.NoError(tb, err)
	e.SeedRealPostgres(tb, ctx, ds)
	e.SeedRealMongo(tb, ctx, ds)
	e.SeedRealRedis(tb, ctx, ds)
	// Mark Tier 1 Core authoritative collections ready after full dataset seeding (NL-6 / NL-9)
	if repoRedis.SystemReadiness != nil && repoRedis.SystemReadiness.IsReady() {
		_ = repoRedis.SystemReadiness.SetPrimitive(ctx, variables.BanEvasionBlacklistReadinessKey, "1")
		_ = repoRedis.SystemReadiness.SetPrimitive(ctx, "speed_relations", "1")
		_ = repoRedis.SystemReadiness.SetPrimitive(ctx, "passkey_users_set", "1")
	}
}
