package moderation_handlers_benchmark_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const stressModQueueSize = 50

// 1. POST /moderation/tickets/claim
func runStressClaimTicket(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)
	ctx := context.Background()

	r := gin.New()
	r.POST("/moderation/tickets/claim", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		moderation_handlers.ClaimTicketHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ticketID := int64(9000 + i)
		payload, _ := json.Marshal(moderation_models.ClaimTicketInput{ReportID: ticketID})
		restore := func() {
			require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
				ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: ds.HotPostID, State: variables.ReportStatePending, PriorityScore: 20.0,
			}))
			require.NoError(b, cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueActive, ticketID, 20.0))
		}
		if mode == test.StressModeRedis {
			b.StopTimer()
			restore()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restore)
		}
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/claim", payload)
	}
}

// 2. POST /moderation/tickets/close
func runStressCloseTicket(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)
	ctx := context.Background()

	r := gin.New()
	r.POST("/moderation/tickets/close", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		moderation_handlers.CloseTicketHandler(c)
	})

	ticketID := int64(7001)
	payload, _ := json.Marshal(moderation_models.CloseTicketInput{ReportID: ticketID, IsDismiss: true, Rationale: "Signalement abusif sans fondement réel."})
	restore := func() {
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: ds.HotPostID,
			State: variables.ReportStateInProgress, ClaimedByModID: 3001, ReporterIDs: []int64{8001}, CreatedAt: ds.NowMs, UpdatedAt: ds.NowMs,
		}))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restore()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restore)
		}
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/close", payload)
	}
}

// 3. POST /moderation/tickets/escalate
func runStressEscalateTicket(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)
	ctx := context.Background()

	r := gin.New()
	r.POST("/moderation/tickets/escalate", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		c.Set("user_grade", variables.UserGradeModerator)
		moderation_handlers.EscalateTicketHandler(c)
	})

	ticketID := int64(908)
	payload, _ := json.Marshal(moderation_models.EscalateTicketInput{ReportID: ticketID, EscalationType: "hard_ban_request", Reason: "Menace explicite"})
	restore := func() {
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: ds.HotPostID,
			State: variables.ReportStateInProgress, ClaimedByModID: 3001, PriorityScore: 50.0,
		}))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restore()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restore)
		}
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/escalate", payload)
	}
}

// 4. POST /moderation/tickets/blame/final-vote
func runStressFinalVoteBlame(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)
	ctx := context.Background()

	r := gin.New()
	r.POST("/moderation/tickets/blame/final-vote", func(c *gin.Context) {
		c.Set("userID", int64(3003))
		c.Set("user_grade", variables.UserGradeModerator)
		moderation_handlers.FinalVoteBlameHandler(c)
	})

	ticketID := int64(907)
	payload, _ := json.Marshal(moderation_models.FinalVoteBlameInput{ReportID: ticketID, Decision: "reject_blame", Rationale: "Rejeté après analyse complémentaire"})
	restore := func() {
		require.NoError(b, cache_service.SaveModeratorStats(ctx, &moderation_models.ModeratorStatsRecord{
			UserID: 3003, Grade: variables.UserGradeModerator, ModeratorTrustScore: 0.95,
		}))
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: ds.HotPostID,
			State: variables.ReportStatePendingFinalVote, ProposerModID: 3001, ProposerPseudonym: "mod_anon_3001",
			ReviewerModID: 3002, BlameMotivation: "Contradiction", PriorityScore: 35.0,
		}))
		require.NoError(b, cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueFinalVote, ticketID, 35.0))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restore()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restore)
		}
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/blame/final-vote", payload)
	}
}

// 5. POST /moderation/queue
func runStressGetModerationQueue(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)

	r := gin.New()
	r.POST("/moderation/queue", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		c.Set("user_grade", variables.UserGradeAdmin)
		moderation_handlers.GetModerationQueueHandler(c)
	})
	payload := []byte(`{"limit":50,"offset":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doModBenchReq(b, r, http.MethodPost, "/moderation/queue", payload)
	}
}

// 6. POST /moderation/batch-like
func runStressModBatchLike(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)

	r := gin.New()
	r.POST("/moderation/batch-like", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		c.Set("user_grade", variables.UserGradeModerator)
		moderation_handlers.ModBatchLikeHandler(c)
	})

	authorIDs := make([]int64, 0, 20)
	for i := 1; i <= 20 && i < len(ds.Users); i++ {
		authorIDs = append(authorIDs, ds.Users[i].Lite.ID)
	}
	payload, _ := json.Marshal(map[string]any{
		"author_user_ids": authorIDs,
		"reason":          "Validation de publications remarquables",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doModBenchReq(b, r, http.MethodPost, "/moderation/batch-like", payload)
	}
}

// 7. POST /moderation/tickets/blame/propose
func runStressProposeBlame(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)
	ctx := context.Background()

	r := gin.New()
	r.POST("/moderation/tickets/blame/propose", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		c.Set("user_grade", variables.UserGradeModerator)
		moderation_handlers.ProposeBlameHandler(c)
	})

	ticketID := int64(905)
	payload, _ := json.Marshal(moderation_models.ProposeBlameInput{ReportID: ticketID, Motivation: "Harcèlement caractérisé"})
	restore := func() {
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: ds.HotPostID,
			State: variables.ReportStateInProgress, ClaimedByModID: 3001, PriorityScore: 30.0,
		}))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restore()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restore)
		}
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/blame/propose", payload)
	}
}

// 8. POST /moderation/tickets/release
func runStressReleaseTicket(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)
	ctx := context.Background()

	r := gin.New()
	r.POST("/moderation/tickets/release", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		moderation_handlers.ReleaseTicketHandler(c)
	})

	ticketID := int64(902)
	payload, _ := json.Marshal(moderation_models.ReleaseTicketInput{ReportID: ticketID})
	restore := func() {
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: ds.HotPostID,
			State: variables.ReportStateInProgress, ClaimedByModID: 3001, PriorityScore: 20.0,
		}))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restore()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restore)
		}
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/release", payload)
	}
}

// 9. POST /moderation/tickets/info/reply
func runStressReplyTicketInfo(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)
	ctx := context.Background()

	r := gin.New()
	r.POST("/moderation/tickets/info/reply", func(c *gin.Context) {
		c.Set("userID", int64(8001))
		moderation_handlers.ReplyTicketInfoHandler(c)
	})

	ticketID := int64(904)
	payload, _ := json.Marshal(moderation_models.ReplyTicketInfoInput{ReportID: ticketID, Reply: "Voici les précisions demandées."})
	restore := func() {
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: ds.HotPostID,
			State: variables.ReportStateWaitingForInfo, ClaimedByModID: 3001, ReporterIDs: []int64{8001}, InfoRequestMessage: "Question ?",
		}))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restore()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restore)
		}
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/info/reply", payload)
	}
}

// 10. POST /moderation/tickets/info/request
func runStressRequestTicketInfo(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)
	ctx := context.Background()

	r := gin.New()
	r.POST("/moderation/tickets/info/request", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		moderation_handlers.RequestTicketInfoHandler(c)
	})

	ticketID := int64(903)
	payload, _ := json.Marshal(moderation_models.RequestTicketInfoInput{ReportID: ticketID, Question: "Pouvez-vous préciser le contexte ?"})
	restore := func() {
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: ds.HotPostID,
			State: variables.ReportStateInProgress, ClaimedByModID: 3001, ReporterIDs: []int64{8001},
		}))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restore()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restore)
		}
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/info/request", payload)
	}
}

// 11. POST /moderation/tickets/blame/review
func runStressReviewBlame(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)
	ctx := context.Background()

	r := gin.New()
	r.POST("/moderation/tickets/blame/review", func(c *gin.Context) {
		c.Set("userID", int64(3002))
		c.Set("user_grade", variables.UserGradeModerator)
		moderation_handlers.ReviewBlameHandler(c)
	})

	ticketID := int64(906)
	payload, _ := json.Marshal(moderation_models.ReviewBlameInput{ReportID: ticketID, Decision: "validate", Rationale: "Confirmé"})
	restore := func() {
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: ds.HotPostID, TargetOwnerID: 7006,
			State: variables.ReportStatePendingPeerReview, ProposerModID: 3001, ProposerPseudonym: "mod_anon_3001",
			BlameMotivation: "Infraction avérée", PriorityScore: 30.0,
		}))
		require.NoError(b, cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueuePeerReview, ticketID, 30.0))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			restore()
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restore)
		}
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/blame/review", payload)
	}
}

// 12. POST /moderation/quarantine/review
func runStressReviewQuarantine(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(b, pkg.InitSnowflake(1))
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)

	r := gin.New()
	r.POST("/moderation/quarantine/review", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		c.Set("user_grade", variables.UserGradeAdmin)
		moderation_handlers.ReviewQuarantineHandler(c)
	})

	payload, _ := json.Marshal(moderation_models.ReviewQuarantineInput{
		MediaID:  70,
		PostID:   ds.HotPostID,
		Decision: "approve",
		Reason:   "Image conforme",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doModBenchReq(b, r, http.MethodPost, "/moderation/quarantine/review", payload)
	}
}

// 13. POST /moderation/content/takedown
func runStressTakedownContent(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, mode, ds)

	r := gin.New()
	r.POST("/moderation/content/takedown", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		moderation_handlers.TakedownContentHandler(c)
	})
	payload, _ := json.Marshal(moderation_models.TakedownContentInput{
		TargetType: variables.ReportTargetPost,
		TargetID:   ds.HotPostID,
		Reason:     "Contenu illicite vérifié",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doModBenchReq(b, r, http.MethodPost, "/moderation/content/takedown", payload)
	}
}

func BenchmarkStressClaimTicket_Redis(b *testing.B) { runStressClaimTicket(b, test.StressModeRedis) }
func BenchmarkStressClaimTicket_Mongo(b *testing.B) { runStressClaimTicket(b, test.StressModeMongo) }
func BenchmarkStressClaimTicket_Postgres(b *testing.B) {
	runStressClaimTicket(b, test.StressModePostgres)
}

func BenchmarkStressCloseTicket_Redis(b *testing.B) { runStressCloseTicket(b, test.StressModeRedis) }
func BenchmarkStressCloseTicket_Mongo(b *testing.B) { runStressCloseTicket(b, test.StressModeMongo) }
func BenchmarkStressCloseTicket_Postgres(b *testing.B) {
	runStressCloseTicket(b, test.StressModePostgres)
}

func BenchmarkStressEscalateTicket_Redis(b *testing.B) {
	runStressEscalateTicket(b, test.StressModeRedis)
}
func BenchmarkStressEscalateTicket_Mongo(b *testing.B) {
	runStressEscalateTicket(b, test.StressModeMongo)
}
func BenchmarkStressEscalateTicket_Postgres(b *testing.B) {
	runStressEscalateTicket(b, test.StressModePostgres)
}

func BenchmarkStressFinalVoteBlame_Redis(b *testing.B) {
	runStressFinalVoteBlame(b, test.StressModeRedis)
}
func BenchmarkStressFinalVoteBlame_Mongo(b *testing.B) {
	runStressFinalVoteBlame(b, test.StressModeMongo)
}
func BenchmarkStressFinalVoteBlame_Postgres(b *testing.B) {
	runStressFinalVoteBlame(b, test.StressModePostgres)
}

func BenchmarkStressGetModerationQueue_Redis(b *testing.B) {
	runStressGetModerationQueue(b, test.StressModeRedis)
}
func BenchmarkStressGetModerationQueue_Mongo(b *testing.B) {
	runStressGetModerationQueue(b, test.StressModeMongo)
}
func BenchmarkStressGetModerationQueue_Postgres(b *testing.B) {
	runStressGetModerationQueue(b, test.StressModePostgres)
}

func BenchmarkStressModBatchLike_Redis(b *testing.B) {
	runStressModBatchLike(b, test.StressModeRedis)
}
func BenchmarkStressModBatchLike_Mongo(b *testing.B) {
	runStressModBatchLike(b, test.StressModeMongo)
}
func BenchmarkStressModBatchLike_Postgres(b *testing.B) {
	runStressModBatchLike(b, test.StressModePostgres)
}

func BenchmarkStressProposeBlame_Redis(b *testing.B) {
	runStressProposeBlame(b, test.StressModeRedis)
}
func BenchmarkStressProposeBlame_Mongo(b *testing.B) {
	runStressProposeBlame(b, test.StressModeMongo)
}
func BenchmarkStressProposeBlame_Postgres(b *testing.B) {
	runStressProposeBlame(b, test.StressModePostgres)
}

func BenchmarkStressReleaseTicket_Redis(b *testing.B) {
	runStressReleaseTicket(b, test.StressModeRedis)
}
func BenchmarkStressReleaseTicket_Mongo(b *testing.B) {
	runStressReleaseTicket(b, test.StressModeMongo)
}
func BenchmarkStressReleaseTicket_Postgres(b *testing.B) {
	runStressReleaseTicket(b, test.StressModePostgres)
}

func BenchmarkStressReplyTicketInfo_Redis(b *testing.B) {
	runStressReplyTicketInfo(b, test.StressModeRedis)
}
func BenchmarkStressReplyTicketInfo_Mongo(b *testing.B) {
	runStressReplyTicketInfo(b, test.StressModeMongo)
}
func BenchmarkStressReplyTicketInfo_Postgres(b *testing.B) {
	runStressReplyTicketInfo(b, test.StressModePostgres)
}

func BenchmarkStressRequestTicketInfo_Redis(b *testing.B) {
	runStressRequestTicketInfo(b, test.StressModeRedis)
}
func BenchmarkStressRequestTicketInfo_Mongo(b *testing.B) {
	runStressRequestTicketInfo(b, test.StressModeMongo)
}
func BenchmarkStressRequestTicketInfo_Postgres(b *testing.B) {
	runStressRequestTicketInfo(b, test.StressModePostgres)
}

func BenchmarkStressReviewBlame_Redis(b *testing.B) { runStressReviewBlame(b, test.StressModeRedis) }
func BenchmarkStressReviewBlame_Mongo(b *testing.B) { runStressReviewBlame(b, test.StressModeMongo) }
func BenchmarkStressReviewBlame_Postgres(b *testing.B) {
	runStressReviewBlame(b, test.StressModePostgres)
}

func BenchmarkStressReviewQuarantine_Redis(b *testing.B) {
	runStressReviewQuarantine(b, test.StressModeRedis)
}
func BenchmarkStressReviewQuarantine_Mongo(b *testing.B) {
	runStressReviewQuarantine(b, test.StressModeMongo)
}
func BenchmarkStressReviewQuarantine_Postgres(b *testing.B) {
	runStressReviewQuarantine(b, test.StressModePostgres)
}

func BenchmarkStressTakedownContent_Redis(b *testing.B) {
	runStressTakedownContent(b, test.StressModeRedis)
}
func BenchmarkStressTakedownContent_Mongo(b *testing.B) {
	runStressTakedownContent(b, test.StressModeMongo)
}
func BenchmarkStressTakedownContent_Postgres(b *testing.B) {
	runStressTakedownContent(b, test.StressModePostgres)
}

func stressModerationBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressClaimTicket_Redis", Route: "POST /moderation/tickets/claim", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressClaimTicket_Redis},
		{Name: "BenchmarkStressClaimTicket_Mongo", Route: "POST /moderation/tickets/claim", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressClaimTicket_Mongo},
		{Name: "BenchmarkStressClaimTicket_Postgres", Route: "POST /moderation/tickets/claim", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressClaimTicket_Postgres},

		{Name: "BenchmarkStressCloseTicket_Redis", Route: "POST /moderation/tickets/close", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressCloseTicket_Redis},
		{Name: "BenchmarkStressCloseTicket_Mongo", Route: "POST /moderation/tickets/close", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressCloseTicket_Mongo},
		{Name: "BenchmarkStressCloseTicket_Postgres", Route: "POST /moderation/tickets/close", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressCloseTicket_Postgres},

		{Name: "BenchmarkStressEscalateTicket_Redis", Route: "POST /moderation/tickets/escalate", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressEscalateTicket_Redis},
		{Name: "BenchmarkStressEscalateTicket_Mongo", Route: "POST /moderation/tickets/escalate", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressEscalateTicket_Mongo},
		{Name: "BenchmarkStressEscalateTicket_Postgres", Route: "POST /moderation/tickets/escalate", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressEscalateTicket_Postgres},

		{Name: "BenchmarkStressFinalVoteBlame_Redis", Route: "POST /moderation/tickets/blame/final-vote", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressFinalVoteBlame_Redis},
		{Name: "BenchmarkStressFinalVoteBlame_Mongo", Route: "POST /moderation/tickets/blame/final-vote", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressFinalVoteBlame_Mongo},
		{Name: "BenchmarkStressFinalVoteBlame_Postgres", Route: "POST /moderation/tickets/blame/final-vote", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressFinalVoteBlame_Postgres},

		{Name: "BenchmarkStressGetModerationQueue_Redis", Route: "POST /moderation/queue", Mode: test.StressModeRedis, Volume: "50m/50r", Fn: BenchmarkStressGetModerationQueue_Redis},
		{Name: "BenchmarkStressGetModerationQueue_Mongo", Route: "POST /moderation/queue", Mode: test.StressModeMongo, Volume: "50m/50r", Fn: BenchmarkStressGetModerationQueue_Mongo},
		{Name: "BenchmarkStressGetModerationQueue_Postgres", Route: "POST /moderation/queue", Mode: test.StressModePostgres, Volume: "50m/50r", Fn: BenchmarkStressGetModerationQueue_Postgres},

		{Name: "BenchmarkStressModBatchLike_Redis", Route: "POST /moderation/batch-like", Mode: test.StressModeRedis, Volume: "20 authors", Fn: BenchmarkStressModBatchLike_Redis},
		{Name: "BenchmarkStressModBatchLike_Mongo", Route: "POST /moderation/batch-like", Mode: test.StressModeMongo, Volume: "20 authors", Fn: BenchmarkStressModBatchLike_Mongo},
		{Name: "BenchmarkStressModBatchLike_Postgres", Route: "POST /moderation/batch-like", Mode: test.StressModePostgres, Volume: "20 authors", Fn: BenchmarkStressModBatchLike_Postgres},

		{Name: "BenchmarkStressProposeBlame_Redis", Route: "POST /moderation/tickets/blame/propose", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressProposeBlame_Redis},
		{Name: "BenchmarkStressProposeBlame_Mongo", Route: "POST /moderation/tickets/blame/propose", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressProposeBlame_Mongo},
		{Name: "BenchmarkStressProposeBlame_Postgres", Route: "POST /moderation/tickets/blame/propose", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressProposeBlame_Postgres},

		{Name: "BenchmarkStressReleaseTicket_Redis", Route: "POST /moderation/tickets/release", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressReleaseTicket_Redis},
		{Name: "BenchmarkStressReleaseTicket_Mongo", Route: "POST /moderation/tickets/release", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressReleaseTicket_Mongo},
		{Name: "BenchmarkStressReleaseTicket_Postgres", Route: "POST /moderation/tickets/release", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressReleaseTicket_Postgres},

		{Name: "BenchmarkStressReplyTicketInfo_Redis", Route: "POST /moderation/tickets/info/reply", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressReplyTicketInfo_Redis},
		{Name: "BenchmarkStressReplyTicketInfo_Mongo", Route: "POST /moderation/tickets/info/reply", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressReplyTicketInfo_Mongo},
		{Name: "BenchmarkStressReplyTicketInfo_Postgres", Route: "POST /moderation/tickets/info/reply", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressReplyTicketInfo_Postgres},

		{Name: "BenchmarkStressRequestTicketInfo_Redis", Route: "POST /moderation/tickets/info/request", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressRequestTicketInfo_Redis},
		{Name: "BenchmarkStressRequestTicketInfo_Mongo", Route: "POST /moderation/tickets/info/request", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressRequestTicketInfo_Mongo},
		{Name: "BenchmarkStressRequestTicketInfo_Postgres", Route: "POST /moderation/tickets/info/request", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressRequestTicketInfo_Postgres},

		{Name: "BenchmarkStressReviewBlame_Redis", Route: "POST /moderation/tickets/blame/review", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressReviewBlame_Redis},
		{Name: "BenchmarkStressReviewBlame_Mongo", Route: "POST /moderation/tickets/blame/review", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressReviewBlame_Mongo},
		{Name: "BenchmarkStressReviewBlame_Postgres", Route: "POST /moderation/tickets/blame/review", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressReviewBlame_Postgres},

		{Name: "BenchmarkStressReviewQuarantine_Redis", Route: "POST /moderation/quarantine/review", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressReviewQuarantine_Redis},
		{Name: "BenchmarkStressReviewQuarantine_Mongo", Route: "POST /moderation/quarantine/review", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressReviewQuarantine_Mongo},
		{Name: "BenchmarkStressReviewQuarantine_Postgres", Route: "POST /moderation/quarantine/review", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressReviewQuarantine_Postgres},

		{Name: "BenchmarkStressTakedownContent_Redis", Route: "POST /moderation/content/takedown", Mode: test.StressModeRedis, Volume: "500u/500p", Fn: BenchmarkStressTakedownContent_Redis},
		{Name: "BenchmarkStressTakedownContent_Mongo", Route: "POST /moderation/content/takedown", Mode: test.StressModeMongo, Volume: "500u/500p", Fn: BenchmarkStressTakedownContent_Mongo},
		{Name: "BenchmarkStressTakedownContent_Postgres", Route: "POST /moderation/content/takedown", Mode: test.StressModePostgres, Volume: "500u/500p", Fn: BenchmarkStressTakedownContent_Postgres},
	}
}
