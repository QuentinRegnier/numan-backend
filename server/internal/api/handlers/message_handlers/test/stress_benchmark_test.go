package message_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/message_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

const stressMsgPageSize = 50

func stressMessageBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetMessages_Redis", Route: "POST /messages/get", Mode: test.StressModeRedis, Volume: "300 msgs", Fn: BenchmarkStressGetMessages_Redis},
		{Name: "BenchmarkStressGetMessages_Mongo", Route: "POST /messages/get", Mode: test.StressModeMongo, Volume: "300 msgs", Fn: BenchmarkStressGetMessages_Mongo},
		{Name: "BenchmarkStressGetMessages_Postgres", Route: "POST /messages/get", Mode: test.StressModePostgres, Volume: "300 msgs", Fn: BenchmarkStressGetMessages_Postgres},
		{Name: "BenchmarkStressGetMessageReactions_Redis", Route: "POST /messages/reactions/list", Mode: test.StressModeRedis, Volume: "120 reacts", Fn: BenchmarkStressGetMessageReactions_Redis},
		{Name: "BenchmarkStressGetMessageReactions_Mongo", Route: "POST /messages/reactions/list", Mode: test.StressModeMongo, Volume: "120 reacts", Fn: BenchmarkStressGetMessageReactions_Mongo},
		{Name: "BenchmarkStressGetMessageReactions_Postgres", Route: "POST /messages/reactions/list", Mode: test.StressModePostgres, Volume: "120 reacts", Fn: BenchmarkStressGetMessageReactions_Postgres},
	}
}

func BenchmarkStressGetMessages_Redis(b *testing.B) {
	benchStressGetMessages(b, test.StressModeRedis)
}

func BenchmarkStressGetMessages_Mongo(b *testing.B) {
	benchStressGetMessages(b, test.StressModeMongo)
}

func BenchmarkStressGetMessages_Postgres(b *testing.B) {
	benchStressGetMessages(b, test.StressModePostgres)
}

func BenchmarkStressGetMessageReactions_Redis(b *testing.B) {
	benchStressGetMessageReactions(b, test.StressModeRedis)
}

func BenchmarkStressGetMessageReactions_Mongo(b *testing.B) {
	benchStressGetMessageReactions(b, test.StressModeMongo)
}

func BenchmarkStressGetMessageReactions_Postgres(b *testing.B) {
	benchStressGetMessageReactions(b, test.StressModePostgres)
}

func benchStressGetMessages(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	pageSize := min(stressMsgPageSize, len(ds.MegaMessages))

	seedMsgIndex := func() {
		for _, m := range ds.MegaMessages {
			_ = redis.MessagesIndex.ZAdd(ctx, ds.MegaConvID, float64(m.ID), strconv.FormatInt(m.ID, 10))
		}
	}

	switch mode {
	case test.StressModeRedis:
		for _, m := range ds.MegaMessages {
			m.Visibility = true
			m.AllowNewReactions = true
			require.NoError(b, object_cache_service.SetMessageInObjectCache(ctx, m))
			require.NoError(b, redis.MessagesIndex.ZAdd(ctx, ds.MegaConvID, float64(m.ID), strconv.FormatInt(m.ID, 10)))
		}
	case test.StressModeMongo:
		seedMsgIndex()
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/messages/get", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		message_handlers.GetMessagesHandler(c)
	})
	payload, _ := json.Marshal(message_models.GetMessagesInput{
		ConversationID: ds.MegaConvID,
		Limit:          int64(pageSize),
		Direction:      "top",
	})

	var restorePrereqs func()
	if mode == test.StressModeMongo {
		restorePrereqs = seedMsgIndex
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)
		req := httptest.NewRequest(http.MethodPost, "/messages/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func benchStressGetMessageReactions(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	msg := ds.MegaMessages[0]

	seedReactionsMongo := func() {
		if len(ds.HotReactions) == 0 {
			return
		}
		reactionDocs := make([]any, 0, len(ds.HotReactions))
		for _, rx := range ds.HotReactions {
			reactionDocs = append(reactionDocs, bson.D{
				{Key: "id", Value: rx.ID},
				{Key: "message_id", Value: rx.MessageID},
				{Key: "user_id", Value: rx.UserID},
				{Key: "reaction", Value: rx.Reaction},
				{Key: "created_at", Value: rx.CreatedAt},
			})
		}
		_, err := env.MongoDB.Collection("messaging.message_reactions").InsertMany(ctx, reactionDocs)
		require.NoError(b, err)
	}

	switch mode {
	case test.StressModeRedis:
		msg.Visibility = true
		msg.AllowNewReactions = true
		require.NoError(b, object_cache_service.SetMessageInObjectCache(ctx, msg))
		seedReactionsMongo()
	case test.StressModeMongo:
		seedReactionsMongo()
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
		_, err := env.Postgres.ExecContext(ctx, `TRUNCATE TABLE messaging.message_reactions`)
		require.NoError(b, err)
		for _, rx := range ds.HotReactions {
			_, err = env.Postgres.ExecContext(ctx,
				`INSERT INTO messaging.message_reactions (id, message_id, user_id, reaction, created_at)
				 VALUES ($1, $2, $3, $4, $5)
				 ON CONFLICT (message_id, user_id) DO NOTHING`,
				rx.ID, rx.MessageID, rx.UserID, rx.Reaction, rx.CreatedAt,
			)
			require.NoError(b, err)
		}
	}

	r := gin.New()
	r.POST("/messages/reactions/list", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		message_handlers.GetMessageReactionsHandler(c)
	})
	payload, _ := json.Marshal(message_models.GetMessageReactionsInput{
		MessageID: ds.HotMessageID,
		Limit:     50,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/messages/reactions/list", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}
