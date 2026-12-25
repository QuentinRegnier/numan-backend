package admin_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cluster_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

const stressVisualCandidatesCount = 50

func setupAdminStressInfra(b *testing.B, env *test.RealBenchEnv, mode string, ds *test.StressDataset) {
	b.Helper()
	ctx := context.Background()
	env.SeedRealDataset(b, ctx, ds)

	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO auth.users (id, username, email, password_hash, first_name, last_name, bio, grade, trust_score, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO NOTHING
	`, int64(4001), "admin_stress", "admin_stress@numan.test", "pw-hash-ok", "Admin", "Stress", "", int64(variables.UserGradeAdmin), float64(1.0), ds.NowMs, ds.NowMs)
	require.NoError(b, err)

	_, err = env.MongoDB.Collection("auth.users").InsertOne(ctx, bson.D{
		{Key: "id", Value: int64(4001)},
		{Key: "username", Value: "admin_stress"},
		{Key: "email", Value: "admin_stress@numan.test"},
		{Key: "grade", Value: int32(variables.UserGradeAdmin)},
		{Key: "created_at", Value: ds.NowMs},
		{Key: "updated_at", Value: ds.NowMs},
	})
	require.NoError(b, err)

	if mode == test.StressModeRedis {
		require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID:       4001,
			Username: "admin_stress",
			Grade:    variables.UserGradeAdmin,
		}))
	}
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}
}

// 1. POST /admin/moderation/hard-ban
func runStressAdminHardBan(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	r := gin.New()
	r.POST("/admin/moderation/hard-ban", func(c *gin.Context) {
		c.Set("userID", int64(4001))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.AdminHardBanHandler(c)
	})

	payload, err := json.Marshal(admin_models.AdminHardBanInput{
		TargetUserID:    ds.Users[1].Lite.ID,
		Reason:          "Violation extrême des CGU",
		CGUFeedbackNote: "Compte banni définitivement",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/moderation/hard-ban", payload)
	}
}

// 2. GET /admin/cluster/topology
func runStressGetClusterTopology(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	b.Setenv("DATACENTER_ID", "fr-par")
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	stop := cluster_service.StartNodeHeartbeat(context.Background(), cluster_service.NodeHeartbeatConfig{
		Datacenter:        "fr-par",
		Role:              "api_node",
		NodeID:            1,
		Hostname:          "api-1",
		HeartbeatInterval: time.Second,
		NodeTTL:           10 * time.Second,
	}, nil)
	b.Cleanup(stop)

	r := gin.New()
	r.GET("/admin/cluster/topology", admin_handlers.GetClusterTopologyHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodGet, "/admin/cluster/topology", nil)
	}
}

// 3. GET /admin/moderation/delegation-switch
func runStressGetDelegationSwitch(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	r := gin.New()
	r.GET("/admin/moderation/delegation-switch", admin_handlers.GetDelegationSwitchHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodGet, "/admin/moderation/delegation-switch", nil)
	}
}

// 4. POST /admin/moderation/delegation-switch
func runStressSetDelegationSwitch(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	r := gin.New()
	r.POST("/admin/moderation/delegation-switch", func(c *gin.Context) {
		c.Set("userID", int64(4001))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.SetDelegationSwitchHandler(c)
	})

	payload, err := json.Marshal(admin_models.AdminDelegationSwitchInput{Enabled: true})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/moderation/delegation-switch", payload)
	}
}

// 5. POST /admin/scheduler/jobs
func runStressGetSchedulerJobs(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	eng := scheduler_service.NewEngine("dc-eu-1", scheduler_service.DefaultRegimeConfig(), nil)
	scheduler_service.RegisterAllDefaultJobs(eng)
	scheduler_service.SetDefault(eng)
	b.Cleanup(func() { scheduler_service.SetDefault(nil) })

	r := gin.New()
	r.POST("/admin/scheduler/jobs", func(c *gin.Context) {
		c.Set("userID", int64(1))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.GetSchedulerJobsHandler(c)
	})
	payload := []byte(`{"datacenter":"dc-eu-1"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/scheduler/jobs", payload)
	}
}

// 6. POST /admin/telemetry/overview
func runStressGetTelemetryOverview(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	r := gin.New()
	r.POST("/admin/telemetry/overview", func(c *gin.Context) {
		c.Set("userID", int64(1))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.GetTelemetryOverviewHandler(c)
	})
	payload := []byte(`{"datacenter":"dc-eu-1"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/telemetry/overview", payload)
	}
}

// 7. POST /admin/scheduler/pause
func runStressPauseScheduler(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	scheduler_service.SetDefault(nil)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	r := gin.New()
	r.POST("/admin/scheduler/pause", func(c *gin.Context) {
		c.Set("userID", int64(1))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.PauseSchedulerHandler(c)
	})
	payload := []byte(`{"ttl_minutes":45,"reason":"schema_upgrade"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/scheduler/pause", payload)
	}
}

// 8. POST /admin/scheduler/resume
func runStressResumeScheduler(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	scheduler_service.SetDefault(nil)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)
	ctx := context.Background()
	restore := func() {
		require.NoError(b, scheduler_service.PauseGlobal(ctx, 10*time.Minute, "maintenance"))
	}
	restore()

	r := gin.New()
	r.POST("/admin/scheduler/resume", func(c *gin.Context) {
		c.Set("userID", int64(1))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.ResumeSchedulerHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restore)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/scheduler/resume", nil)
	}
}

// 9. POST /admin/scheduler/jobs/trigger
func runStressTriggerSchedulerJob(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	eng := scheduler_service.NewEngine("dc-eu-1", scheduler_service.DefaultRegimeConfig(), nil)
	eng.Register(scheduler_service.JobDefinition{
		Name:      "stress_manual_job",
		Category:  "hygiene",
		MinRegime: scheduler_models.RegimeDeepIdle,
		LockScope: scheduler_models.LockScopeLocalDC,
		Fn: func(_ context.Context, cp scheduler_models.JobCheckpoint, _ bool) (scheduler_models.JobCheckpoint, bool, error) {
			return cp, true, nil
		},
	})
	scheduler_service.SetDefault(eng)
	b.Cleanup(func() { scheduler_service.SetDefault(nil) })

	r := gin.New()
	r.POST("/admin/scheduler/jobs/trigger", func(c *gin.Context) {
		c.Set("userID", int64(1))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.TriggerSchedulerJobHandler(c)
	})
	payload := []byte(`{"job_name":"stress_manual_job","force":true}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/scheduler/jobs/trigger", payload)
	}
}

// 10. POST /admin/moderation/audit/resolve
func runStressResolveAdminAudit(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	r := gin.New()
	r.POST("/admin/moderation/audit/resolve", func(c *gin.Context) {
		c.Set("userID", int64(4001))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.ResolveAdminAuditHandler(c)
	})

	ctx := context.Background()
	superReportID := int64(909)
	superReport := &moderation_models.ModerationTicketRecord{
		ReportID:       superReportID,
		TargetType:     variables.ReportTargetUser,
		TargetID:       ds.Users[1].Lite.ID,
		TargetOwnerID:  ds.Users[1].Lite.ID,
		ReportOrigin:   variables.ReportOriginSystem,
		State:          variables.ReportStateEscalated,
		EscalationType: "blame_quota_audit",
		AuditBlameRecords: []moderation_models.BlameRecord{
			{ProposerModID: 3001, ValidatorModID: 3002},
			{ProposerModID: 3001, ValidatorModID: 3002},
			{ProposerModID: 3001, ValidatorModID: 3002},
		},
	}

	payload, err := json.Marshal(admin_models.ResolveAdminAuditInput{
		ReportID:  superReportID,
		Decision:  "validate",
		Rationale: "Infractions répétées confirmées par l'audit",
	})
	require.NoError(b, err)

	restore := func() {
		superReport.State = variables.ReportStateEscalated
		require.NoError(b, cache_service.SaveModerationTicket(ctx, superReport))
		require.NoError(b, cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueAdmin, superReportID, 100.0))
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
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/moderation/audit/resolve", payload)
	}
}

// 11. POST /admin/gdpr/legal-hold
func runStressCreateLegalHold(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	r := gin.New()
	r.POST("/admin/gdpr/legal-hold", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.CreateLegalHoldHandler(c)
	})

	payload, err := json.Marshal(moderation_models.CreateLegalHoldInput{
		TargetType: compliance_models.LegalHoldTargetPost,
		TargetID:   ds.HotPostID,
		Reason:     "Réquisition Parquet",
		CaseRef:    "REQ-2026-5001",
	})
	require.NoError(b, err)

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_, _ = env.Postgres.ExecContext(ctx, `DELETE FROM moderation.legal_holds WHERE target_id = $1`, ds.HotPostID)
		b.StartTimer()
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/gdpr/legal-hold", payload)
	}
}

// 12. POST /admin/gdpr/legal-hold/release
func runStressReleaseLegalHold(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	_, _ = env.Postgres.ExecContext(ctx, `DELETE FROM moderation.legal_holds`)
	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO moderation.legal_holds (id, target_type, target_id, post_id, reason, case_ref, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (id) DO UPDATE SET released_at = NULL
	`, int64(999), compliance_models.LegalHoldTargetPost, ds.HotPostID, ds.HotPostID, "Réquisition Parquet", "REQ-2026-5001", int64(9001), ds.NowMs)
	require.NoError(b, err)

	r := gin.New()
	r.POST("/admin/gdpr/legal-hold/release", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.ReleaseLegalHoldHandler(c)
	})

	payload, err := json.Marshal(moderation_models.ReleaseLegalHoldInput{
		HoldID:        999,
		LegalBasisRef: "MAINLEVEE-2026-5001",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_, _ = env.Postgres.ExecContext(ctx, `UPDATE moderation.legal_holds SET released_at = NULL WHERE id = $1`, int64(999))
		b.StartTimer()
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/gdpr/legal-hold/release", payload)
	}
}

// 13. POST /admin/moderation/pharos-package
func runStressGeneratePHAROSPackage(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	r := gin.New()
	r.POST("/admin/moderation/pharos-package", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.GeneratePHAROSPackageHandler(c)
	})

	payload, err := json.Marshal(moderation_models.PHAROSPackageInput{
		TargetType:    compliance_models.LegalHoldTargetPost,
		TargetID:      ds.HotPostID,
		LegalBasisRef: "PHAROS-2026-5001",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/moderation/pharos-package", payload)
	}
}

// 14. POST /admin/media/visual-search
func runStressStartVisualSearch(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	_ = setupMinioPoolsForBench(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminStressInfra(b, env, mode, ds)

	r := gin.New()
	r.POST("/admin/media/visual-search", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.StartVisualSearchHandler(c)
	})

	payload, err := json.Marshal(vision_models.StartVisualSearchInput{BlobID: 500, Limit: 100})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/media/visual-search", payload)
	}
}

// 15. POST /admin/media/visual-search/:search_id/expand
func runStressExpandVisualSearch(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	_ = setupMinioPoolsForBench(b)

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	srcSHA := strings.Repeat("11", 32)
	srcPDQ := bytes.Repeat([]byte{0xAA}, 32)
	setupAdminStressInfra(b, env, mode, ds)

	sess := vision_models.VisualSearchSession{
		SearchID:             99901,
		AdminUserID:          9001,
		SourceMediaID:        1001,
		SourceBlobID:         500,
		SourceStoragePath:    "blobs/v1/11/11/" + srcSHA + ".avif",
		SourceSHA256:         srcSHA,
		SourcePDQHash:        srcPDQ,
		SourceORBFeaturePath: "orb/v1/11/11/" + srcSHA + ".orb",
		CurrentLimit:         100,
		Status:               1,
		CreatedAt:            ds.NowMs,
		UpdatedAt:            ds.NowMs,
		ExpiresAt:            ds.NowMs + 3600_000,
	}
	restore := func() {
		require.NoError(b, repoRedis.SaveVisualSearchSession(context.Background(), sess, time.Hour))
	}
	restore()

	r := gin.New()
	r.POST("/admin/media/visual-search/:search_id/expand", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.ExpandVisualSearchHandler(c)
	})

	payload, err := json.Marshal(vision_models.ExpandVisualSearchInput{Limit: 500})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restore)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/media/visual-search/99901/expand", payload)
	}
}

// 16. POST /admin/media/visual-search/:search_id/moderate
func runStressBulkModerateVisualMatches(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	srcSHA := strings.Repeat("11", 32)

	mediaIDs := make([]int64, 0, stressVisualCandidatesCount)
	for i := 0; i < stressVisualCandidatesCount; i++ {
		mediaIDs = append(mediaIDs, int64(1001+i))
	}

	setupAdminStressInfra(b, env, mode, ds)

	sess := vision_models.VisualSearchSession{
		SearchID:          99902,
		AdminUserID:       9001,
		SourceMediaID:     1001,
		SourceBlobID:      500,
		SourceStoragePath: "blobs/v1/11/11/" + srcSHA + ".avif",
		SourceSHA256:      srcSHA,
		CurrentLimit:      100,
		Status:            1,
		CreatedAt:         ds.NowMs,
		UpdatedAt:         ds.NowMs,
		ExpiresAt:         ds.NowMs + 3600_000,
	}
	restore := func() {
		require.NoError(b, repoRedis.SaveVisualSearchSession(context.Background(), sess, time.Hour))
	}
	restore()

	r := gin.New()
	r.POST("/admin/media/visual-search/:search_id/moderate", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.BulkModerateVisualMatchesHandler(c)
	})

	payload, err := json.Marshal(vision_models.BulkModerateVisualMatchesInput{
		MediaIDs: mediaIDs,
		Action:   vision_models.BulkModerationActionQuarantine,
		Reason:   "Stress benchmark moderation quarantine",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restore)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/media/visual-search/99902/moderate", payload)
	}
}

// 17. POST /admin/media/visual-search/:search_id/preserve
func runStressPreserveVisualMatches(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	pools := setupMinioPoolsForBench(b)

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	sha := strings.Repeat("aa", 32)
	hotPath := "blobs/v1/aa/aa/" + sha + ".avif"
	pools.Hot.SeedObject(variables.DefaultPrivateBucketName, hotPath, []byte("binary-evidence-avif"))

	setupAdminStressInfra(b, env, mode, ds)
	ctx := context.Background()
	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO content.media_blobs (id, sha256, storage_path, size_bytes, format, width, height, storage_status, ref_count, created_at, updated_at)
		VALUES ($1, $2, $3, 1024, 'avif', 64, 64, 1, 1, $4, $4)
		ON CONFLICT (id) DO UPDATE SET sha256 = $2, storage_path = $3
	`, int64(500), sha, hotPath, ds.NowMs)
	require.NoError(b, err)
	_, err = env.Postgres.ExecContext(ctx, `
		INSERT INTO content.media (id, owner_id, blob_id, storage_path, visibility, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 1, $5, $5)
		ON CONFLICT (id) DO UPDATE SET blob_id = $3, storage_path = $4
	`, int64(1001), ds.PrimaryUserID, int64(500), hotPath, ds.NowMs)
	require.NoError(b, err)

	sess := vision_models.VisualSearchSession{
		SearchID:          99903,
		AdminUserID:       9001,
		SourceMediaID:     1001,
		SourceBlobID:      500,
		SourceStoragePath: hotPath,
		SourceSHA256:      sha,
		CurrentLimit:      100,
		Status:            1,
		CreatedAt:         ds.NowMs,
		UpdatedAt:         ds.NowMs,
		ExpiresAt:         ds.NowMs + 3600_000,
	}
	restore := func() {
		require.NoError(b, repoRedis.SaveVisualSearchSession(context.Background(), sess, time.Hour))
	}
	restore()

	r := gin.New()
	r.POST("/admin/media/visual-search/:search_id/preserve", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.PreserveVisualMatchesHandler(c)
	})

	payload, err := json.Marshal(vision_models.PreserveVisualMatchesInput{
		MediaIDs:        []int64{1001},
		Reason:          "Requisition judiciaire PHAROS - scelle de preuve",
		CaseRef:         "REQ-2026-PHAROS-42",
		IncludeLCENLogs: true,
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_, _ = env.Postgres.ExecContext(ctx, `DELETE FROM moderation.legal_holds WHERE target_id = $1`, int64(1001))
		b.StartTimer()
		test.ResetL1ForFallback(b, mode, restore)
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/media/visual-search/99903/preserve", payload)
	}
}

func BenchmarkStressAdminHardBan_Redis(b *testing.B) {
	runStressAdminHardBan(b, test.StressModeRedis)
}
func BenchmarkStressAdminHardBan_Mongo(b *testing.B) {
	runStressAdminHardBan(b, test.StressModeMongo)
}
func BenchmarkStressAdminHardBan_Postgres(b *testing.B) {
	runStressAdminHardBan(b, test.StressModePostgres)
}

func BenchmarkStressGetClusterTopology_Redis(b *testing.B) {
	runStressGetClusterTopology(b, test.StressModeRedis)
}
func BenchmarkStressGetClusterTopology_Mongo(b *testing.B) {
	runStressGetClusterTopology(b, test.StressModeMongo)
}
func BenchmarkStressGetClusterTopology_Postgres(b *testing.B) {
	runStressGetClusterTopology(b, test.StressModePostgres)
}

func BenchmarkStressGetDelegationSwitch_Redis(b *testing.B) {
	runStressGetDelegationSwitch(b, test.StressModeRedis)
}
func BenchmarkStressGetDelegationSwitch_Mongo(b *testing.B) {
	runStressGetDelegationSwitch(b, test.StressModeMongo)
}
func BenchmarkStressGetDelegationSwitch_Postgres(b *testing.B) {
	runStressGetDelegationSwitch(b, test.StressModePostgres)
}

func BenchmarkStressSetDelegationSwitch_Redis(b *testing.B) {
	runStressSetDelegationSwitch(b, test.StressModeRedis)
}
func BenchmarkStressSetDelegationSwitch_Mongo(b *testing.B) {
	runStressSetDelegationSwitch(b, test.StressModeMongo)
}
func BenchmarkStressSetDelegationSwitch_Postgres(b *testing.B) {
	runStressSetDelegationSwitch(b, test.StressModePostgres)
}

func BenchmarkStressGetSchedulerJobs_Redis(b *testing.B) {
	runStressGetSchedulerJobs(b, test.StressModeRedis)
}
func BenchmarkStressGetSchedulerJobs_Mongo(b *testing.B) {
	runStressGetSchedulerJobs(b, test.StressModeMongo)
}
func BenchmarkStressGetSchedulerJobs_Postgres(b *testing.B) {
	runStressGetSchedulerJobs(b, test.StressModePostgres)
}

func BenchmarkStressGetTelemetryOverview_Redis(b *testing.B) {
	runStressGetTelemetryOverview(b, test.StressModeRedis)
}
func BenchmarkStressGetTelemetryOverview_Mongo(b *testing.B) {
	runStressGetTelemetryOverview(b, test.StressModeMongo)
}
func BenchmarkStressGetTelemetryOverview_Postgres(b *testing.B) {
	runStressGetTelemetryOverview(b, test.StressModePostgres)
}

func BenchmarkStressPauseScheduler_Redis(b *testing.B) {
	runStressPauseScheduler(b, test.StressModeRedis)
}
func BenchmarkStressPauseScheduler_Mongo(b *testing.B) {
	runStressPauseScheduler(b, test.StressModeMongo)
}
func BenchmarkStressPauseScheduler_Postgres(b *testing.B) {
	runStressPauseScheduler(b, test.StressModePostgres)
}

func BenchmarkStressResumeScheduler_Redis(b *testing.B) {
	runStressResumeScheduler(b, test.StressModeRedis)
}
func BenchmarkStressResumeScheduler_Mongo(b *testing.B) {
	runStressResumeScheduler(b, test.StressModeMongo)
}
func BenchmarkStressResumeScheduler_Postgres(b *testing.B) {
	runStressResumeScheduler(b, test.StressModePostgres)
}

func BenchmarkStressTriggerSchedulerJob_Redis(b *testing.B) {
	runStressTriggerSchedulerJob(b, test.StressModeRedis)
}
func BenchmarkStressTriggerSchedulerJob_Mongo(b *testing.B) {
	runStressTriggerSchedulerJob(b, test.StressModeMongo)
}
func BenchmarkStressTriggerSchedulerJob_Postgres(b *testing.B) {
	runStressTriggerSchedulerJob(b, test.StressModePostgres)
}

func BenchmarkStressResolveAdminAudit_Redis(b *testing.B) {
	runStressResolveAdminAudit(b, test.StressModeRedis)
}
func BenchmarkStressResolveAdminAudit_Mongo(b *testing.B) {
	runStressResolveAdminAudit(b, test.StressModeMongo)
}
func BenchmarkStressResolveAdminAudit_Postgres(b *testing.B) {
	runStressResolveAdminAudit(b, test.StressModePostgres)
}

func BenchmarkStressCreateLegalHold_Redis(b *testing.B) {
	runStressCreateLegalHold(b, test.StressModeRedis)
}
func BenchmarkStressCreateLegalHold_Mongo(b *testing.B) {
	runStressCreateLegalHold(b, test.StressModeMongo)
}
func BenchmarkStressCreateLegalHold_Postgres(b *testing.B) {
	runStressCreateLegalHold(b, test.StressModePostgres)
}

func BenchmarkStressReleaseLegalHold_Redis(b *testing.B) {
	runStressReleaseLegalHold(b, test.StressModeRedis)
}
func BenchmarkStressReleaseLegalHold_Mongo(b *testing.B) {
	runStressReleaseLegalHold(b, test.StressModeMongo)
}
func BenchmarkStressReleaseLegalHold_Postgres(b *testing.B) {
	runStressReleaseLegalHold(b, test.StressModePostgres)
}

func BenchmarkStressGeneratePHAROSPackage_Redis(b *testing.B) {
	runStressGeneratePHAROSPackage(b, test.StressModeRedis)
}
func BenchmarkStressGeneratePHAROSPackage_Mongo(b *testing.B) {
	runStressGeneratePHAROSPackage(b, test.StressModeMongo)
}
func BenchmarkStressGeneratePHAROSPackage_Postgres(b *testing.B) {
	runStressGeneratePHAROSPackage(b, test.StressModePostgres)
}

func BenchmarkStressStartVisualSearch_Redis(b *testing.B) {
	runStressStartVisualSearch(b, test.StressModeRedis)
}
func BenchmarkStressStartVisualSearch_Mongo(b *testing.B) {
	runStressStartVisualSearch(b, test.StressModeMongo)
}
func BenchmarkStressStartVisualSearch_Postgres(b *testing.B) {
	runStressStartVisualSearch(b, test.StressModePostgres)
}

func BenchmarkStressExpandVisualSearch_Redis(b *testing.B) {
	runStressExpandVisualSearch(b, test.StressModeRedis)
}
func BenchmarkStressExpandVisualSearch_Mongo(b *testing.B) {
	runStressExpandVisualSearch(b, test.StressModeMongo)
}
func BenchmarkStressExpandVisualSearch_Postgres(b *testing.B) {
	runStressExpandVisualSearch(b, test.StressModePostgres)
}

func BenchmarkStressBulkModerateVisualMatches_Redis(b *testing.B) {
	runStressBulkModerateVisualMatches(b, test.StressModeRedis)
}
func BenchmarkStressBulkModerateVisualMatches_Mongo(b *testing.B) {
	runStressBulkModerateVisualMatches(b, test.StressModeMongo)
}
func BenchmarkStressBulkModerateVisualMatches_Postgres(b *testing.B) {
	runStressBulkModerateVisualMatches(b, test.StressModePostgres)
}

func BenchmarkStressPreserveVisualMatches_Redis(b *testing.B) {
	runStressPreserveVisualMatches(b, test.StressModeRedis)
}
func BenchmarkStressPreserveVisualMatches_Mongo(b *testing.B) {
	runStressPreserveVisualMatches(b, test.StressModeMongo)
}
func BenchmarkStressPreserveVisualMatches_Postgres(b *testing.B) {
	runStressPreserveVisualMatches(b, test.StressModePostgres)
}

func stressAdminBenchmarks() []test.StressBenchEntry {
	const vol = "200 users"
	visVol := fmt.Sprintf("%d candidates", stressVisualCandidatesCount)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressAdminHardBan_Redis", Route: "POST /admin/moderation/hard-ban", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminHardBan_Redis},
		{Name: "BenchmarkStressAdminHardBan_Mongo", Route: "POST /admin/moderation/hard-ban", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminHardBan_Mongo},
		{Name: "BenchmarkStressAdminHardBan_Postgres", Route: "POST /admin/moderation/hard-ban", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminHardBan_Postgres},

		{Name: "BenchmarkStressGetClusterTopology_Redis", Route: "GET /admin/cluster/topology", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetClusterTopology_Redis},
		{Name: "BenchmarkStressGetClusterTopology_Mongo", Route: "GET /admin/cluster/topology", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetClusterTopology_Mongo},
		{Name: "BenchmarkStressGetClusterTopology_Postgres", Route: "GET /admin/cluster/topology", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetClusterTopology_Postgres},

		{Name: "BenchmarkStressGetDelegationSwitch_Redis", Route: "GET /admin/moderation/delegation-switch", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetDelegationSwitch_Redis},
		{Name: "BenchmarkStressGetDelegationSwitch_Mongo", Route: "GET /admin/moderation/delegation-switch", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetDelegationSwitch_Mongo},
		{Name: "BenchmarkStressGetDelegationSwitch_Postgres", Route: "GET /admin/moderation/delegation-switch", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetDelegationSwitch_Postgres},

		{Name: "BenchmarkStressSetDelegationSwitch_Redis", Route: "POST /admin/moderation/delegation-switch", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressSetDelegationSwitch_Redis},
		{Name: "BenchmarkStressSetDelegationSwitch_Mongo", Route: "POST /admin/moderation/delegation-switch", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressSetDelegationSwitch_Mongo},
		{Name: "BenchmarkStressSetDelegationSwitch_Postgres", Route: "POST /admin/moderation/delegation-switch", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressSetDelegationSwitch_Postgres},

		{Name: "BenchmarkStressGetSchedulerJobs_Redis", Route: "POST /admin/scheduler/jobs", Mode: test.StressModeRedis, Volume: "default jobs", Fn: BenchmarkStressGetSchedulerJobs_Redis},
		{Name: "BenchmarkStressGetSchedulerJobs_Mongo", Route: "POST /admin/scheduler/jobs", Mode: test.StressModeMongo, Volume: "default jobs", Fn: BenchmarkStressGetSchedulerJobs_Mongo},
		{Name: "BenchmarkStressGetSchedulerJobs_Postgres", Route: "POST /admin/scheduler/jobs", Mode: test.StressModePostgres, Volume: "default jobs", Fn: BenchmarkStressGetSchedulerJobs_Postgres},

		{Name: "BenchmarkStressGetTelemetryOverview_Redis", Route: "POST /admin/telemetry/overview", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetTelemetryOverview_Redis},
		{Name: "BenchmarkStressGetTelemetryOverview_Mongo", Route: "POST /admin/telemetry/overview", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetTelemetryOverview_Mongo},
		{Name: "BenchmarkStressGetTelemetryOverview_Postgres", Route: "POST /admin/telemetry/overview", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetTelemetryOverview_Postgres},

		{Name: "BenchmarkStressPauseScheduler_Redis", Route: "POST /admin/scheduler/pause", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressPauseScheduler_Redis},
		{Name: "BenchmarkStressPauseScheduler_Mongo", Route: "POST /admin/scheduler/pause", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressPauseScheduler_Mongo},
		{Name: "BenchmarkStressPauseScheduler_Postgres", Route: "POST /admin/scheduler/pause", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressPauseScheduler_Postgres},

		{Name: "BenchmarkStressResumeScheduler_Redis", Route: "POST /admin/scheduler/resume", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressResumeScheduler_Redis},
		{Name: "BenchmarkStressResumeScheduler_Mongo", Route: "POST /admin/scheduler/resume", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressResumeScheduler_Mongo},
		{Name: "BenchmarkStressResumeScheduler_Postgres", Route: "POST /admin/scheduler/resume", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressResumeScheduler_Postgres},

		{Name: "BenchmarkStressTriggerSchedulerJob_Redis", Route: "POST /admin/scheduler/jobs/trigger", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressTriggerSchedulerJob_Redis},
		{Name: "BenchmarkStressTriggerSchedulerJob_Mongo", Route: "POST /admin/scheduler/jobs/trigger", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressTriggerSchedulerJob_Mongo},
		{Name: "BenchmarkStressTriggerSchedulerJob_Postgres", Route: "POST /admin/scheduler/jobs/trigger", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressTriggerSchedulerJob_Postgres},

		{Name: "BenchmarkStressResolveAdminAudit_Redis", Route: "POST /admin/moderation/audit/resolve", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressResolveAdminAudit_Redis},
		{Name: "BenchmarkStressResolveAdminAudit_Mongo", Route: "POST /admin/moderation/audit/resolve", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressResolveAdminAudit_Mongo},
		{Name: "BenchmarkStressResolveAdminAudit_Postgres", Route: "POST /admin/moderation/audit/resolve", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressResolveAdminAudit_Postgres},

		{Name: "BenchmarkStressCreateLegalHold_Redis", Route: "POST /admin/gdpr/legal-hold", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressCreateLegalHold_Redis},
		{Name: "BenchmarkStressCreateLegalHold_Mongo", Route: "POST /admin/gdpr/legal-hold", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressCreateLegalHold_Mongo},
		{Name: "BenchmarkStressCreateLegalHold_Postgres", Route: "POST /admin/gdpr/legal-hold", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressCreateLegalHold_Postgres},

		{Name: "BenchmarkStressReleaseLegalHold_Redis", Route: "POST /admin/gdpr/legal-hold/release", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressReleaseLegalHold_Redis},
		{Name: "BenchmarkStressReleaseLegalHold_Mongo", Route: "POST /admin/gdpr/legal-hold/release", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressReleaseLegalHold_Mongo},
		{Name: "BenchmarkStressReleaseLegalHold_Postgres", Route: "POST /admin/gdpr/legal-hold/release", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressReleaseLegalHold_Postgres},

		{Name: "BenchmarkStressGeneratePHAROSPackage_Redis", Route: "POST /admin/moderation/pharos-package", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGeneratePHAROSPackage_Redis},
		{Name: "BenchmarkStressGeneratePHAROSPackage_Mongo", Route: "POST /admin/moderation/pharos-package", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGeneratePHAROSPackage_Mongo},
		{Name: "BenchmarkStressGeneratePHAROSPackage_Postgres", Route: "POST /admin/moderation/pharos-package", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGeneratePHAROSPackage_Postgres},

		{Name: "BenchmarkStressStartVisualSearch_Redis", Route: "POST /admin/media/visual-search", Mode: test.StressModeRedis, Volume: visVol, Fn: BenchmarkStressStartVisualSearch_Redis},
		{Name: "BenchmarkStressStartVisualSearch_Mongo", Route: "POST /admin/media/visual-search", Mode: test.StressModeMongo, Volume: visVol, Fn: BenchmarkStressStartVisualSearch_Mongo},
		{Name: "BenchmarkStressStartVisualSearch_Postgres", Route: "POST /admin/media/visual-search", Mode: test.StressModePostgres, Volume: visVol, Fn: BenchmarkStressStartVisualSearch_Postgres},

		{Name: "BenchmarkStressExpandVisualSearch_Redis", Route: "POST /admin/media/visual-search/:search_id/expand", Mode: test.StressModeRedis, Volume: visVol, Fn: BenchmarkStressExpandVisualSearch_Redis},
		{Name: "BenchmarkStressExpandVisualSearch_Mongo", Route: "POST /admin/media/visual-search/:search_id/expand", Mode: test.StressModeMongo, Volume: visVol, Fn: BenchmarkStressExpandVisualSearch_Mongo},
		{Name: "BenchmarkStressExpandVisualSearch_Postgres", Route: "POST /admin/media/visual-search/:search_id/expand", Mode: test.StressModePostgres, Volume: visVol, Fn: BenchmarkStressExpandVisualSearch_Postgres},

		{Name: "BenchmarkStressBulkModerateVisualMatches_Redis", Route: "POST /admin/media/visual-search/:search_id/moderate", Mode: test.StressModeRedis, Volume: visVol, Fn: BenchmarkStressBulkModerateVisualMatches_Redis},
		{Name: "BenchmarkStressBulkModerateVisualMatches_Mongo", Route: "POST /admin/media/visual-search/:search_id/moderate", Mode: test.StressModeMongo, Volume: visVol, Fn: BenchmarkStressBulkModerateVisualMatches_Mongo},
		{Name: "BenchmarkStressBulkModerateVisualMatches_Postgres", Route: "POST /admin/media/visual-search/:search_id/moderate", Mode: test.StressModePostgres, Volume: visVol, Fn: BenchmarkStressBulkModerateVisualMatches_Postgres},

		{Name: "BenchmarkStressPreserveVisualMatches_Redis", Route: "POST /admin/media/visual-search/:search_id/preserve", Mode: test.StressModeRedis, Volume: visVol, Fn: BenchmarkStressPreserveVisualMatches_Redis},
		{Name: "BenchmarkStressPreserveVisualMatches_Mongo", Route: "POST /admin/media/visual-search/:search_id/preserve", Mode: test.StressModeMongo, Volume: visVol, Fn: BenchmarkStressPreserveVisualMatches_Mongo},
		{Name: "BenchmarkStressPreserveVisualMatches_Postgres", Route: "POST /admin/media/visual-search/:search_id/preserve", Mode: test.StressModePostgres, Volume: visVol, Fn: BenchmarkStressPreserveVisualMatches_Postgres},
	}
}
