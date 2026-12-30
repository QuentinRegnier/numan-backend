package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/docs"
	"github.com/QuentinRegnier/numan-backend/server/internal/api"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/billing_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/health_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/websocket"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/worker_ingest"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	infrafx "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/fx"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	mongogo "github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/admin_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/billing_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cluster_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/health_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/infra_telemetry_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/variables_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/watermark_ingest_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/QuentinRegnier/numan-backend/server/internal/worker"
	"github.com/gin-gonic/gin"
)

// @title           Mon API Propre
// @version         1.0
// @description     Documentation de l'API.
// @description Pour mettre à jour :
//
//	cd server && go run github.com/swaggo/swag/cmd/swag@latest init -g cmd/api/main.go -d . --parseDependency --parseInternal
//
// @BasePath        /api/v12
func main() {
	ctx := context.Background()

	// 1. Initialise le logger avant toute chose
	logger.InitLogger()
	// 2. Le 'defer' garantit que même si le serveur crashe (panic),
	// le buffer de logs sera vidé sur le disque avant de mourir.
	defer logger.CloseLogger()

	role := ResolveServerRole()
	datacenter := ResolveDatacenterID()
	logger.SetServiceMeta(string(role), datacenter)

	numan_log.Info(ctx).
		Str(numan_log.LogKeyServerRole, string(role)).
		Datacenter(datacenter).
		Msg("api_server_starting")

	// --- INITIALISATION SNOWFLAKE (NL-11 : unicité multi-instances K8s, zéro défaut silencieux en prod) ---

	nodeID, err := pkg.ResolveNodeIDFromEnv()
	if err != nil {
		numan_log.Fatal(ctx).Err(err).Msg("snowflake_node_id_resolution_failed")
	}

	err = pkg.InitSnowflake(nodeID)
	if err != nil {
		numan_log.Fatal(ctx).Err(err).Int64("node_id", nodeID).Msg("snowflake_init_failed")
	}

	health_service.SetNodeIdentity(datacenter, string(role), nodeID)
	numan_log.Info(ctx).
		Int64("node_id", nodeID).
		Datacenter(datacenter).
		Str(numan_log.LogKeyServerRole, string(role)).
		Msg("snowflake_initialized")

	// Initialiser PostgreSQL
	if err := postgres.InitPostgres(); err != nil {
		numan_log.Fatal(ctx).Err(err).Dep(numan_log.DepPostgres).Msg("postgres_init_failed")
	}

	// Initialiser MongoDB
	if err := mongo.InitMongo(); err != nil {
		numan_log.Fatal(ctx).Err(err).Dep(numan_log.DepMongo).Msg("mongo_init_failed")
	}

	// Initialiser Redis
	if err := redis.InitRedis(); err != nil {
		numan_log.Fatal(ctx).Err(err).Dep(numan_log.DepRedis).Msg("redis_init_failed")
	}

	// NOUVEAU : Initialiser les collections du Repository Redis
	redisgo.InitCacheDatabase()

	// 🚨 SÉCURITÉ AOF : On ne vide la base au démarrage que si on l'exige explicitement !
	// Sinon, on détruit toutes les requêtes en attente sauvées par l'AOF de Redis.
	if os.Getenv("CLEAN_DB_ON_STARTUP") == "true" {
		numan_log.Warn(ctx).Msg("startup_db_clean_enabled_dev")
		service.InitData()
	} else {
		numan_log.Info(ctx).Msg("startup_preserving_existing_data")
	}

	// Initialisation et synchronisation des variables dynamiques depuis Redis (L1)
	variables_service.InitDynamicVariables(ctx)

	// Initialiser le Hub WebSocket uniquement sur les nœuds qui servent /ws (monolith / ws_node)
	if role.RunsWebSocket() {
		websocket.InitHub()
	}

	// Initialiser MinIO (requis sur tous les rôles : upload REST, activation média WS, cleanup Worker)
	if err := minio.InitMinio(); err != nil {
		numan_log.Fatal(ctx).Err(err).Dep(numan_log.DepMinIO).Msg("minio_init_failed")
	}

	// Initialiser la structure MongoDB
	mongogo.InitCacheDatabase()

	// Initialiser le Cuckoo Filter uniquement sur les rôles REST / Worker (inutile sur un ws_node pur)
	if role.NeedsCuckooFilter() {
		if err := service.WarmUpCuckooFilter(ctx); err != nil {
			numan_log.Fatal(ctx).Err(err).Dep(numan_log.DepCuckoo).Msg("cuckoo_filter_warmup_failed")
		}
	}

	// Enregistrement du callback non-bloquant de calcul initial des recommandations de communautés publiques
	cache_service.RegisterCommunityRecoInitialComputeHook(func(bgCtx context.Context) {
		if _, errReco := worker.RunCommunityRecommendationCronCycle(bgCtx); errReco != nil {
			numan_log.Warn(bgCtx).Err(errReco).Job("community_recommendation_initial").Msg("community_reco_initial_compute_failed")
		}
	})

	// --- SMART SEEDING & INDEXATION MONGO (verrou distribué pour éviter toute course au boot multi-pods) ---
	if role.NeedsStartupSeeding() {
		seedCtx := context.Background()
		lockToken, acquired, errLock := redisgo.AcquireCronLock(seedCtx, "startup_seeding", 2*time.Minute)
		if errLock != nil {
			numan_log.Warn(seedCtx).Err(errLock).Dep(numan_log.DepRedis).Job("startup_seeding").Msg("startup_seeding_lock_acquire_failed_fallback_local")
			acquired = true
		}
		if acquired {
			func() {
				if lockToken != "" {
					defer func() {
						if errRelease := redisgo.ReleaseCronLock(context.Background(), "startup_seeding", lockToken); errRelease != nil {
							numan_log.Warn(context.Background()).Err(errRelease).Dep(numan_log.DepRedis).Job("startup_seeding").Msg("startup_seeding_lock_release_failed")
						}
					}()
				}

				count, err := redisgo.RankedPosts.ZCard(seedCtx, variables.StrictRankSubKey(variables.StrictTypeRecent, variables.DefaultContentLanguage))
				if err != nil {
					numan_log.Warn(seedCtx).Err(err).Dep(numan_log.DepRedis).Msg("startup_seeding_ranked_posts_zcard_failed")
				}

				if count == 0 {
					numan_log.Warn(seedCtx).Dep(numan_log.DepRedis).Msg("startup_seeding_empty_redis_started")
					if err := cache_service.SeedMostCache(seedCtx); err != nil {
						numan_log.Warn(seedCtx).Err(err).Dep(numan_log.DepRedis).Msg("startup_seeding_most_cache_failed")
					}
					if err := cache_service.SeedGraphCache(seedCtx); err != nil {
						numan_log.Warn(seedCtx).Err(err).Dep(numan_log.DepRedis).Msg("startup_seeding_graph_cache_failed")
					}

					// ✅ Seeding du profilage allégé et du graphe relationnel restreint
					if err := cache_service.SeedSpeedCache(seedCtx); err != nil {
						numan_log.Warn(seedCtx).Err(err).Dep(numan_log.DepRedis).Msg("startup_seeding_speed_cache_failed")
					}

					// ✅ Seeding des chronologies utilisateurs pour le profil
					if err := cache_service.SeedUserCache(seedCtx); err != nil {
						numan_log.Warn(seedCtx).Err(err).Dep(numan_log.DepRedis).Msg("startup_seeding_user_cache_failed")
					}
				} else {
					numan_log.Info(seedCtx).Dep(numan_log.DepRedis).Int64("ranked_posts_count", count).Msg("startup_seeding_skipped_cache_warm")

					// Amorçage dédié des recommandations de communautés publiques si le ZSET n'existe pas encore
					commRankedCount, errComm := redisgo.CommunityRecoRanked.ZCard(seedCtx, variables.DefaultContentLanguage)
					if errComm != nil {
						numan_log.Warn(seedCtx).Err(errComm).Dep(numan_log.DepRedis).Msg("startup_seeding_community_reco_zcard_failed")
					}
					if errComm != nil || commRankedCount == 0 {
						if errSeedComm := cache_service.SeedCommunityRecommendations(seedCtx); errSeedComm != nil {
							numan_log.Warn(seedCtx).Err(errSeedComm).Dep(numan_log.DepRedis).Msg("startup_seeding_community_reco_failed")
						}
					}
				}

				// Amorçage dédié du SET global Passkeys (NL-9) s'il n'est pas encore marqué complet
				if !object_cache_service.IsPasskeyUsersSetReady(seedCtx) {
					if errPk := cache_service.SeedPasskeyUsersSet(seedCtx); errPk != nil {
						numan_log.Warn(seedCtx).Err(errPk).Dep(numan_log.DepRedis).Msg("startup_seeding_passkey_users_set_failed")
					}
				}

				// Amorçage dédié de SpeedRelations (NL-9) s'il n'est pas encore marqué complet
				if !cache_service.IsSpeedRelationsReady(seedCtx) {
					if errRel := cache_service.SeedSpeedRelations(seedCtx); errRel != nil {
						numan_log.Warn(seedCtx).Err(errRel).Dep(numan_log.DepRedis).Msg("startup_seeding_speed_relations_failed")
					}
				}

				// Amorçage autoritaire des blacklists anti-réinscription Tier 1 Core TTL=0 (NL-6)
				if !cache_service.IsBanEvasionBlacklistReady(seedCtx) {
					if errBan := cache_service.SeedBanEvasionBlacklists(seedCtx); errBan != nil {
						numan_log.Warn(seedCtx).Err(errBan).Dep(numan_log.DepRedis).Msg("startup_seeding_ban_evasion_blacklists_failed")
					}
				}

				// Amorçage dédié de l'index Redis L1 persistant des articles (Tier 2 Object Pool) s'il n'est pas encore initialisé
				artInit, errInit := redisgo.ExistsOnObjects(seedCtx, variables.RedisKeyArticlesIndexInit)
				if errInit != nil {
					numan_log.Warn(seedCtx).Err(errInit).Dep(numan_log.DepRedis).Msg("startup_seeding_articles_index_check_failed")
				}
				if errInit != nil || !artInit {
					if err := cache_service.SeedArticles(seedCtx); err != nil {
						numan_log.Warn(seedCtx).Err(err).Dep(numan_log.DepRedis).Msg("startup_seeding_articles_failed")
					}
				}

				// Initialiser les Index Mongo
				if err := mongo.EnsureIndexes(seedCtx, mongo.MongoClient.Database(variables.MongoDatabaseName)); err != nil {
					numan_log.Fatal(seedCtx).Err(err).Dep(numan_log.DepMongo).Msg("mongo_ensure_indexes_failed")
				}
			}()
		} else {
			numan_log.Info(seedCtx).Str(numan_log.LogKeyServerRole, string(role)).Msg("startup_seeding_handled_by_peer_pod")
		}
	} else {
		numan_log.Info(ctx).Str(numan_log.LogKeyServerRole, string(role)).Msg("startup_seeding_skipped_lightweight_role")
	}

	// Contexte dédié aux workers de fond pour contrôler précisément l'ordre d'arrêt sur SIGTERM
	workerCtx, cancelWorkers := context.WithCancel(context.Background())

	// 1. Workers temps réel Write-Behind (monolith / worker_node uniquement ; jamais sur scheduler_node/api_node/ws_node)
	if role.RunsWriteBehind() {
		if err := worker.StartWriteBehindWorkers(workerCtx); err != nil {
			numan_log.Fatal(ctx).Err(err).Worker("write_behind_manager").Msg("write_behind_workers_init_failed")
		}
	} else {
		numan_log.Info(ctx).Str(numan_log.LogKeyServerRole, string(role)).Msg("write_behind_workers_disabled_for_role")
	}

	// 2. Activity-Aware Job Scheduler & Agrégateur Télémétrie DC (monolith embarqué OU pod dédié scheduler_node)
	// Inject Frankfurter v2 adapter behind ExchangeRateProvider interface (billing_service never imports infrastructure/fx).
	fxBaseURL := strings.TrimSpace(os.Getenv("FRANKFURTER_API_URL"))
	fxRequireTLS := fxBaseURL == "" ||
		strings.HasPrefix(strings.ToLower(fxBaseURL), "https://") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENV")), "production")
	if fxAdapter, errFX := infrafx.NewFrankfurterProvider(infrafx.FrankfurterConfig{
		BaseURL:    fxBaseURL,
		RequireTLS: fxRequireTLS,
	}); errFX != nil {
		numan_log.Warn(ctx).Err(errFX).Msg("frankfurter_fx_adapter_init_failed")
	} else {
		billing_service.SetDefaultFXUpstream(fxAdapter)
	}
	// Wire permanent account hard-ban hook for SEPA/card chargeback fraud (controlled hot-swappably via BILLING_CHARGEBACK_AUTO_BAN_ENABLED).
	billing_service.SetDefaultChargebackHardBanHook(func(banCtx context.Context, targetUserID int64, reason string, paymentID int64) error {
		_, errBan := admin_service.ExecuteAdminHardBanService(banCtx, 1, admin_models.AdminHardBanInput{
			TargetUserID:    targetUserID,
			Reason:          fmt.Sprintf("Automated permanent ban following payment chargeback (payment_id=%d): %s", paymentID, reason),
			CGUFeedbackNote: "Révocation définitive suite à un rejet bancaire abusif (chargeback SEPA/carte).",
		})
		return errBan
	})
	billingSvc := billing_service.DefaultService()
	var schedEngine *scheduler_service.Engine
	var stopTelemetryAgg func()
	if role.RunsScheduler() {
		scheduler_service.SetBillingReconciler(billingSvc)
		schedEngine = scheduler_service.NewEngine(datacenter, scheduler_service.ResolveRegimeConfigFromEnv(), time.Now)
		scheduler_service.RegisterAllDefaultJobs(schedEngine)
		scheduler_service.SetDefault(schedEngine)
		schedEngine.Start(workerCtx)

		stopTelemetryAgg = infra_telemetry_service.StartDatacenterTelemetryAggregator(workerCtx, infra_telemetry_service.AggregatorConfig{
			DatacenterID: datacenter,
			Scheduler:    schedEngine,
		})
		numan_log.Info(ctx).Str(numan_log.LogKeyServerRole, string(role)).Datacenter(datacenter).Msg("scheduler_and_telemetry_started")
	}

	// Auto-discovery Redis L1 par datacenter (heartbeat périodique + désenregistrement propre sur shutdown)
	var wsStatsProvider func() (int64, int64)
	if role.RunsWebSocket() {
		wsStatsProvider = websocket.HubStats
	}
	stopHeartbeat := cluster_service.StartNodeHeartbeat(ctx, cluster_service.NodeHeartbeatConfig{
		Datacenter: datacenter,
		Role:       string(role),
		NodeID:     nodeID,
		PodName:    os.Getenv("POD_NAME"),
	}, wsStatsProvider)

	// Bus de télémétrie inter-pods (10s -> Redis Core `infra:telemetry:dc:<dc_id>:pod:<pod_name>`, actif sur TOUS les rôles)
	stopTelemetryHB := infra_telemetry_service.StartPodHeartbeatPublisher(ctx, infra_telemetry_service.HeartbeatConfig{
		DatacenterID: datacenter,
		PodName:      os.Getenv("POD_NAME"),
		Hostname:     os.Getenv("NODE_NAME"),
		Role:         string(role),
		NodeID:       nodeID,
		WSStatsFn:    wsStatsProvider,
		CuckooFillFn: cuckoo.FillRatio,
	})

	// On passe de gin.Default() à gin.New() pour retirer les vieux middlewares
	r := gin.New()
	r.ContextWithFallback = true

	// ✅ NOUVEAU : SÉCURITÉ ANTI-USURPATION D'IP
	errTrust := r.SetTrustedProxies([]string{"127.0.0.1", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"})
	if errTrust != nil {
		numan_log.Warn(ctx).Err(errTrust).Msg("trusted_proxies_config_failed")
	}

	// 1. On branche NOTRE générateur de TraceID en premier
	r.Use(middleware.TraceIDMiddleware())

	// 2. On branche NOTRE Recovery Anti-Crash en second
	r.Use(middleware.CustomRecoveryMiddleware())

	// 3. Structured HTTP access log middleware
	r.Use(middleware.AccessLogMiddleware())

	// 3. Métriques Prometheus (compteurs HTTP normalisés par route Gin + GeoIP privacy-safe, sans explosion de cardinalité)
	metrics.Default().SetDatacenter(datacenter)
	r.Use(metrics.GinMiddleware())
	if role.RunsWebSocket() {
		metrics.Default().SetWSStatsProvider(websocket.HubStats)
	}
	metrics.Default().SetPostgresStatsProvider(func() (sql.DBStats, bool) {
		db := postgres.WriteDB()
		if db == nil {
			return sql.DBStats{}, false
		}
		return db.Stats(), true
	})
	metrics.Default().SetPostgresReadStatsProvider(func() (sql.DBStats, bool) {
		db := postgres.ReadDB()
		if db == nil {
			return sql.DBStats{}, false
		}
		return db.Stats(), true
	})
	metrics.Default().SetQueueDepthProvider(func(ctx context.Context) (int64, bool) {
		depth, err := redisgo.TotalQueueDepth(ctx)
		if err != nil {
			return 0, false
		}
		return depth, true
	})
	metrics.Default().SetQueueOldestAgeProvider(func(ctx context.Context) (float64, bool) {
		ageSec, err := redisgo.OldestQueueEventAgeSeconds(ctx)
		if err != nil {
			return 0, false
		}
		return ageSec, true
	})
	metrics.Default().SetDLQSizeProvider(func(ctx context.Context) (int64, bool) {
		if redisgo.DLQ == nil {
			return 0, false
		}
		n, err := redisgo.DLQ.LLen(ctx, "dead_events")
		if err != nil {
			return 0, false
		}
		return n, true
	})
	metrics.Default().SetRedisEvictedKeysProvider(redis.CollectEvictedKeys)
	metrics.Default().SetRedis3TierProvider(infra_telemetry_service.CollectRedis3TierMetrics)
	metrics.Default().SetCuckooFillProvider(cuckoo.FillRatio)
	if schedEngine != nil {
		metrics.Default().SetSchedulerMetricsProvider(schedEngine.MetricsSnapshot)
	}
	metrics.Default().SetDCSaturationProvider(func() (string, float64, bool) {
		snap := infra_telemetry_service.LatestCachedSnapshot()
		if snap == nil {
			return datacenter, 0, false
		}
		return snap.Datacenter, snap.DCSaturationRatio, true
	})

	// Sondes Kubernetes actives sur tous les rôles (monolith, api_node, ws_node, worker_node, scheduler_node), sans auth ni rate-limit
	r.GET("/healthz", health_handlers.LivenessHandler)
	r.GET("/readyz", health_handlers.ReadinessHandler)

	if role.RunsAPI() {
		api.SetupCommonMiddlewares(r)
	}
	if role.RunsWebSocket() {
		api.SetupWebSocketRoutes(r)
	}
	if role.RunsREST() {
		billing_handlers.SetBillingFacade(billingSvc)
		billing_handlers.SetPriceCatalogFacade(billingSvc)
		api.SetupRESTRoutes(r)
		// Initialiser la documentation
		docs.InitDocsRoutes(r)
	}
	if !role.RunsAPI() {
		numan_log.Info(ctx).Str(numan_log.LogKeyServerRole, string(role)).Msg("public_api_routes_disabled_for_role")
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	metricsPort := strings.TrimSpace(os.Getenv("METRICS_PORT"))
	if metricsPort == "" {
		metricsPort = "9090"
	}

	numan_log.Info(ctx).
		Str("port", port).
		Datacenter(datacenter).
		Str(numan_log.LogKeyServerRole, string(role)).
		Str("metrics_port", metricsPort).
		Msg("http_server_listening")

	// SÉCURITÉ : ReadHeaderTimeout court (5s) contre Slowloris, mais Read/Write (60s) adaptés aux uploads mobiles
	httpTimeouts := ResolveHTTPTimeouts()
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           r,
		ReadHeaderTimeout: httpTimeouts.ReadHeaderTimeout,
		ReadTimeout:       httpTimeouts.ReadTimeout,
		WriteTimeout:      httpTimeouts.WriteTimeout,
		IdleTimeout:       httpTimeouts.IdleTimeout,
	}

	// Serveur interne dédié (port 9090, jamais exposé par l'Ingress Traefik) :
	// - GET  /metrics (Prometheus)
	// - GET  /internal/cli-telemetry (numan-cli via proxy K8s API sans JWT)
	// - POST /internal/scheduler/pause, /resume & /jobs/trigger (contrôle SRE / préemption avant Node Drain)
	metricsMux := buildInternalMetricsMux(datacenter)
	metricsSrv := &http.Server{
		Addr:              ":" + metricsPort,
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	srvErrCh := make(chan error, 2)

	// Serveur interne dédié d'ingestion Watermark (:8081, jamais exposé par Traefik Ingress).
	// Actif EXCLUSIVEMENT sur les nœuds qui exécutent les workers Write-Behind (monolith ou worker_node).
	var workerIngestSrv *http.Server
	if role.RunsWriteBehind() {
		ingestKeys := worker_ingest.LoadIngestKeysFromEnv()
		ingestPort := worker_ingest.ResolveIngestPort()
		if len(ingestKeys) == 0 {
			numan_log.Warn(ctx).
				Datacenter(datacenter).
				Str("worker_ingest_port", ingestPort).
				Msg("worker_ingest_keys_unconfigured")
		}
		ingestSvc := watermark_ingest_service.NewService(datacenter, os.Getenv("POD_NAME"), nil)
		ingestHandler := worker_ingest.NewServer(ingestSvc, ingestKeys)
		paymentIngestKeys := worker_ingest.LoadPaymentIngestKeysFromEnv()
		if len(paymentIngestKeys) == 0 {
			numan_log.Warn(ctx).
				Datacenter(datacenter).
				Str("worker_ingest_port", ingestPort).
				Msg("payment_ingest_keys_unconfigured")
		}
		ingestHandler.WithPaymentIngest(billingSvc, paymentIngestKeys)
		visionIngestKeys := worker_ingest.LoadVisionIngestKeysFromEnv()
		if len(visionIngestKeys) == 0 {
			numan_log.Warn(ctx).
				Datacenter(datacenter).
				Str("worker_ingest_port", ingestPort).
				Msg("vision_ingest_keys_unconfigured")
		}
		ingestHandler.WithVisionIngest(vision_service.NewIngestProcessor(), visionIngestKeys)
		workerIngestSrv = worker_ingest.NewHTTPServer(ingestPort, ingestHandler.Handler())
		go func() {
			numan_log.Info(ctx).
				Str("worker_ingest_port", ingestPort).
				Datacenter(datacenter).
				Str(numan_log.LogKeyServerRole, string(role)).
				Msg("worker_ingest_server_started")
			if err := workerIngestSrv.ListenAndServe(); err != nil && !numan_error.Is(err, http.ErrServerClosed) {
				numan_log.Error(ctx).Err(err).Str("worker_ingest_port", ingestPort).Msg("worker_ingest_server_stopped_with_error")
				srvErrCh <- err
			}
		}()
	}

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()

	go func() {
		if err := metricsSrv.ListenAndServe(); err != nil && !numan_error.Is(err, http.ErrServerClosed) {
			numan_log.Warn(ctx).Err(err).Str("metrics_port", metricsPort).Msg("metrics_server_stopped_with_error")
		}
	}()

	go func() {
		if err := srv.ListenAndServe(); err != nil && !numan_error.Is(err, http.ErrServerClosed) {
			srvErrCh <- err
		}
		close(srvErrCh)
	}()

	select {
	case err := <-srvErrCh:
		if err != nil {
			stopTelemetryHB()
			stopHeartbeat()
			if stopTelemetryAgg != nil {
				stopTelemetryAgg()
			}
			if schedEngine != nil {
				schedEngine.Stop(5 * time.Second)
			}
			cancelWorkers()
			numan_log.Fatal(ctx).Err(err).Msg("http_server_fatal_error")
		}
	case <-sigCtx.Done():
		health_service.SetShuttingDown(true)
		stopTelemetryHB()
		stopHeartbeat()
		numan_log.Info(ctx).Str(numan_log.LogKeyServerRole, string(role)).Datacenter(datacenter).
			Msg("graceful_shutdown_started")
	}

	// 1. Drain des requêtes HTTP en cours (25s max) + arrêt du serveur /metrics interne
	httpShutdownCtx, cancelHTTP := context.WithTimeout(context.Background(), 25*time.Second)
	if err := srv.Shutdown(httpShutdownCtx); err != nil {
		numan_log.Warn(httpShutdownCtx).Err(err).Msg("http_server_forced_shutdown")
	}
	if err := metricsSrv.Shutdown(httpShutdownCtx); err != nil {
		numan_log.Warn(httpShutdownCtx).Err(err).Msg("metrics_server_forced_shutdown")
	}
	if workerIngestSrv != nil {
		if err := workerIngestSrv.Shutdown(httpShutdownCtx); err != nil {
			numan_log.Warn(httpShutdownCtx).Err(err).Msg("worker_ingest_server_forced_shutdown")
		}
	}
	cancelHTTP()

	// 2. Arrêt propre du Scheduler (sauvegarde checkpoints <200ms) et de l'agrégateur télémétrie
	if stopTelemetryAgg != nil {
		stopTelemetryAgg()
	}
	if schedEngine != nil {
		schedEngine.Stop(5 * time.Second)
		scheduler_service.SetDefault(nil)
	}

	// 3. Arrêt et vidage propre des 64 workers Write-Behind (60s max pour les lots en cours)
	cancelWorkers()
	if role.RunsWriteBehind() {
		workerShutdownCtx, cancelWorkerWait := context.WithTimeout(context.Background(), 60*time.Second)
		if err := worker.WaitForShutdown(workerShutdownCtx); err != nil {
			numan_log.Warn(workerShutdownCtx).Err(err).Worker("write_behind_manager").Msg("write_behind_shutdown_timeout")
		} else {
			numan_log.Info(workerShutdownCtx).Worker("write_behind_manager").Msg("write_behind_shutdown_completed")
		}
		cancelWorkerWait()
	}

	// 4. Fermeture propre du Hub WebSocket et des pools de bases de données
	if role.RunsWebSocket() {
		websocket.Shutdown()
	}
	dbShutdownCtx, cancelDB := context.WithTimeout(context.Background(), 10*time.Second)
	if err := mongo.CloseMongo(dbShutdownCtx); err != nil {
		numan_log.Warn(dbShutdownCtx).Err(err).Dep(numan_log.DepMongo).Msg("mongo_close_failed")
	}
	cancelDB()
	if err := postgres.ClosePostgres(); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepPostgres).Msg("postgres_close_failed")
	}
	if err := redis.CloseRedis(); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("redis_close_failed")
	}

	numan_log.Info(ctx).Msg("graceful_shutdown_completed")
}
