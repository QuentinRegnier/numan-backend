package main

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/docs"
	"github.com/QuentinRegnier/numan-backend/server/internal/api"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/health_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/websocket"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/worker_ingest"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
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
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cluster_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/health_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/infra_telemetry_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/variables_service"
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

	numan_log.Info(ctx).
		Str("server_role", string(role)).
		Str("datacenter", datacenter).
		Msg("🚀 Démarrage de l'API numan V12")

	// --- INITIALISATION SNOWFLAKE ---

	// 1. On récupère la variable définie dans le docker-compose / StatefulSet
	nodeIDStr := os.Getenv("NODE_ID")
	if nodeIDStr == "" {
		// Par sécurité, si tu oublies de le mettre, on prévient ou on met 0 par défaut
		numan_log.Warn(ctx).Msg("⚠️ ATTENTION : NODE_ID non défini, utilisation de 0 par défaut")
		nodeIDStr = "0"
	}

	// 2. On convertit le string "1" en int64 1
	nodeID, err := pkg.ParseInt64Strict(nodeIDStr)
	if err != nil {
		numan_log.Fatal(ctx).Err(err).Str("node_id_raw", nodeIDStr).Msg("Erreur: NODE_ID doit être un nombre entier")
	}

	// 3. On lance le moteur Snowflake
	err = pkg.InitSnowflake(nodeID)
	if err != nil {
		numan_log.Fatal(ctx).Err(err).Int64("node_id", nodeID).Msg("Impossible d'initialiser Snowflake")
	}

	health_service.SetNodeIdentity(datacenter, string(role), nodeID)
	numan_log.Info(ctx).
		Int64("node_id", nodeID).
		Str("datacenter", datacenter).
		Str("server_role", string(role)).
		Msg("✅ Snowflake initialisé")

	// Initialiser PostgreSQL
	postgres.InitPostgres()

	// Initialiser MongoDB
	mongo.InitMongo()

	// Initialiser Redis
	redis.InitRedis()

	// NOUVEAU : Initialiser les collections du Repository Redis
	redisgo.InitCacheDatabase()

	// 🚨 SÉCURITÉ AOF : On ne vide la base au démarrage que si on l'exige explicitement !
	// Sinon, on détruit toutes les requêtes en attente sauvées par l'AOF de Redis.
	if os.Getenv("CLEAN_DB_ON_STARTUP") == "true" {
		numan_log.Warn(ctx).Msg("⚠️ ATTENTION: Nettoyage total des bases de données activé (Mode DEV)")
		service.InitData()
	} else {
		numan_log.Info(ctx).Msg("💾 Démarrage classique : Conservation des données existantes (AOF Actif)")
	}

	// Initialisation et synchronisation des variables dynamiques depuis Redis (L1)
	variables_service.InitDynamicVariables(ctx)

	// Initialiser le Hub WebSocket uniquement sur les nœuds qui servent /ws (monolith / ws_node)
	if role.RunsWebSocket() {
		websocket.InitHub()
	}

	// Initialiser MinIO (requis sur tous les rôles : upload REST, activation média WS, cleanup Worker)
	minio.InitMinio()

	// Initialiser la structure MongoDB
	mongogo.InitCacheDatabase()

	// Initialiser le Cuckoo Filter uniquement sur les rôles REST / Worker (inutile sur un ws_node pur)
	if role.NeedsCuckooFilter() {
		service.WarmUpCuckooFilter(ctx)
	}

	// Enregistrement du callback non-bloquant de calcul initial des recommandations de communautés publiques
	cache_service.RegisterCommunityRecoInitialComputeHook(func(bgCtx context.Context) {
		if _, errReco := worker.RunCommunityRecommendationCronCycle(bgCtx); errReco != nil {
			numan_log.Warn(bgCtx).Err(errReco).Msg("Échec du calcul initial des recommandations de communautés publiques")
		}
	})

	// --- SMART SEEDING & INDEXATION MONGO (verrou distribué pour éviter toute course au boot multi-pods) ---
	if role.NeedsStartupSeeding() {
		seedCtx := context.Background()
		lockToken, acquired, errLock := redisgo.AcquireCronLock(seedCtx, "startup_seeding", 2*time.Minute)
		if errLock != nil {
			numan_log.Warn(seedCtx).Err(errLock).Msg("Impossible d'acquérir le verrou distribué startup_seeding ; exécution locale de secours")
			acquired = true
		}
		if acquired {
			func() {
				if lockToken != "" {
					defer func() {
						if errRelease := redisgo.ReleaseCronLock(context.Background(), "startup_seeding", lockToken); errRelease != nil {
							numan_log.Warn(context.Background()).Err(errRelease).Msg("Impossible de libérer le verrou distribué startup_seeding")
						}
					}()
				}

				count, err := redisgo.RankedPosts.ZCard(seedCtx, variables.StrictRankSubKey(variables.StrictTypeRecent, variables.DefaultContentLanguage))
				if err != nil {
					numan_log.Warn(seedCtx).Err(err).Msg("Erreur lors de la lecture ZCard pour le Smart Seeding")
				}

				if count == 0 {
					numan_log.Warn(seedCtx).Msg("⚠️ Cache Redis vide détecté : Lancement du Seeding massif...")
					if err := cache_service.SeedMostCache(seedCtx); err != nil {
						numan_log.Warn(seedCtx).Err(err).Msg("⚠️ Avertissement lors du seeding MOST")
					}
					if err := cache_service.SeedGraphCache(seedCtx); err != nil {
						numan_log.Warn(seedCtx).Err(err).Msg("⚠️ Avertissement lors du seeding du graphe")
					}

					// ✅ Seeding du profilage allégé et du graphe relationnel restreint
					if err := cache_service.SeedSpeedCache(seedCtx); err != nil {
						numan_log.Warn(seedCtx).Err(err).Msg("⚠️ Avertissement lors du seeding du SPEED cache")
					}

					// ✅ Seeding des chronologies utilisateurs pour le profil
					if err := cache_service.SeedUserCache(seedCtx); err != nil {
						numan_log.Warn(seedCtx).Err(err).Msg("⚠️ Avertissement lors du seeding du USER cache")
					}
				} else {
					numan_log.Info(seedCtx).Int64("ranked_posts_count", count).Msg("✅ Cache Redis déjà peuplé. Seeding ignoré, démarrage éclair !")

					// Amorçage dédié des recommandations de communautés publiques si le ZSET n'existe pas encore
					commRankedCount, errComm := redisgo.CommunityRecoRanked.ZCard(seedCtx, variables.DefaultContentLanguage)
					if errComm != nil {
						numan_log.Warn(seedCtx).Err(errComm).Msg("Erreur lors de la vérification du ZSET des recommandations de communautés")
					}
					if errComm != nil || commRankedCount == 0 {
						if errSeedComm := cache_service.SeedCommunityRecommendations(seedCtx); errSeedComm != nil {
							numan_log.Warn(seedCtx).Err(errSeedComm).Msg("⚠️ Avertissement lors du seeding des recommandations de communautés")
						}
					}
				}

				// Amorçage dédié de l'index Redis L1 persistant des articles (Tier 2 Object Pool) s'il n'est pas encore initialisé
				artInit, errInit := redisgo.ExistsOnObjects(seedCtx, variables.RedisKeyArticlesIndexInit)
				if errInit != nil {
					numan_log.Warn(seedCtx).Err(errInit).Msg("Erreur lors de la vérification de l'index Redis des articles")
				}
				if errInit != nil || !artInit {
					if err := cache_service.SeedArticles(seedCtx); err != nil {
						numan_log.Warn(seedCtx).Err(err).Msg("⚠️ Avertissement lors du seeding des articles")
					}
				}

				// Initialiser les Index Mongo
				if err := mongo.EnsureIndexes(seedCtx, mongo.MongoClient.Database(variables.MongoDatabaseName)); err != nil {
					numan_log.Fatal(seedCtx).Err(err).Msg("Erreur lors de la création des index MongoDB")
				}
			}()
		} else {
			numan_log.Info(seedCtx).Str("server_role", string(role)).Msg("⏳ Seeding initial déjà pris en charge par un autre pod du datacenter ; démarrage direct.")
		}
	} else {
		numan_log.Info(ctx).Str("server_role", string(role)).Msg("⚡ Rôle léger (ws_node / scheduler_node) : Smart Seeding ignoré pour démarrage ultra-rapide.")
	}

	// Contexte dédié aux workers de fond pour contrôler précisément l'ordre d'arrêt sur SIGTERM
	workerCtx, cancelWorkers := context.WithCancel(context.Background())

	// 1. Workers temps réel Write-Behind (monolith / worker_node uniquement ; jamais sur scheduler_node/api_node/ws_node)
	if role.RunsWriteBehind() {
		worker.StartWriteBehindWorkers(workerCtx)
	} else {
		numan_log.Info(ctx).Str("server_role", string(role)).Msg("Workers Write-Behind désactivés sur cette instance.")
	}

	// 2. Activity-Aware Job Scheduler & Agrégateur Télémétrie DC (monolith embarqué OU pod dédié scheduler_node)
	var schedEngine *scheduler_service.Engine
	var stopTelemetryAgg func()
	if role.RunsScheduler() {
		schedEngine = scheduler_service.NewEngine(datacenter, scheduler_service.ResolveRegimeConfigFromEnv(), time.Now)
		scheduler_service.RegisterAllDefaultJobs(schedEngine)
		scheduler_service.SetDefault(schedEngine)
		schedEngine.Start(workerCtx)

		stopTelemetryAgg = infra_telemetry_service.StartDatacenterTelemetryAggregator(workerCtx, infra_telemetry_service.AggregatorConfig{
			DatacenterID: datacenter,
			Scheduler:    schedEngine,
		})
		numan_log.Info(ctx).Str("server_role", string(role)).Str("datacenter", datacenter).Msg("🌙 Activity-Aware Job Scheduler & DC Telemetry Aggregator démarrés.")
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

	// ✅ NOUVEAU : SÉCURITÉ ANTI-USURPATION D'IP
	errTrust := r.SetTrustedProxies([]string{"127.0.0.1", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"})
	if errTrust != nil {
		numan_log.Warn(ctx).Err(errTrust).Msg("Impossible de configurer les TrustedProxies")
	}

	// 1. On branche NOTRE générateur de TraceID en premier
	r.Use(middleware.TraceIDMiddleware())

	// 2. On branche NOTRE Recovery Anti-Crash en second
	r.Use(middleware.CustomRecoveryMiddleware())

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
		api.SetupRESTRoutes(r)
		// Initialiser la documentation
		docs.InitDocsRoutes(r)
	}
	if !role.RunsAPI() {
		numan_log.Info(ctx).Str("server_role", string(role)).Msg("Mode Worker/Scheduler : Routes API publiques et WebSocket désactivées.")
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
		Str("datacenter", datacenter).
		Str("server_role", string(role)).
		Str("metrics_port", metricsPort).
		Msg("Server listening — v12 API ready")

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
				Str("datacenter", datacenter).
				Str("worker_ingest_port", ingestPort).
				Msg("⚠️ WATERMARK_WORKER_INGEST_KEYS/SECRET non configuré : le serveur interne worker-ingest répondra 503 tant qu'une clé n'est pas injectée.")
		}
		ingestSvc := watermark_ingest_service.NewService(datacenter, os.Getenv("POD_NAME"), nil)
		ingestHandler := worker_ingest.NewServer(ingestSvc, ingestKeys)
		workerIngestSrv = worker_ingest.NewHTTPServer(ingestPort, ingestHandler.Handler())
		go func() {
			numan_log.Info(ctx).
				Str("worker_ingest_port", ingestPort).
				Str("datacenter", datacenter).
				Str("server_role", string(role)).
				Msg("🔐 Serveur interne worker-ingest Watermark démarré (ClusterIP uniquement)")
			if err := workerIngestSrv.ListenAndServe(); err != nil && !numan_error.Is(err, http.ErrServerClosed) {
				numan_log.Error(ctx).Err(err).Str("worker_ingest_port", ingestPort).Msg("Serveur interne worker-ingest arrêté avec erreur critique")
				srvErrCh <- err
			}
		}()
	}

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()

	go func() {
		if err := metricsSrv.ListenAndServe(); err != nil && !numan_error.Is(err, http.ErrServerClosed) {
			numan_log.Warn(ctx).Err(err).Str("metrics_port", metricsPort).Msg("Serveur interne /metrics arrêté avec erreur")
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
			numan_log.Fatal(ctx).Err(err).Msg("❌ Erreur fatale du serveur HTTP")
		}
	case <-sigCtx.Done():
		health_service.SetShuttingDown(true)
		stopTelemetryHB()
		stopHeartbeat()
		numan_log.Info(ctx).Str("server_role", string(role)).Str("datacenter", datacenter).
			Msg("🛑 Signal d'arrêt (SIGTERM/SIGINT) reçu : démarrage du Graceful Shutdown...")
	}

	// 1. Drain des requêtes HTTP en cours (25s max) + arrêt du serveur /metrics interne
	httpShutdownCtx, cancelHTTP := context.WithTimeout(context.Background(), 25*time.Second)
	if err := srv.Shutdown(httpShutdownCtx); err != nil {
		numan_log.Warn(httpShutdownCtx).Err(err).Msg("Arrêt forcé du serveur HTTP après expiration du délai")
	}
	if err := metricsSrv.Shutdown(httpShutdownCtx); err != nil {
		numan_log.Warn(httpShutdownCtx).Err(err).Msg("Arrêt forcé du serveur interne /metrics après expiration du délai")
	}
	if workerIngestSrv != nil {
		if err := workerIngestSrv.Shutdown(httpShutdownCtx); err != nil {
			numan_log.Warn(httpShutdownCtx).Err(err).Msg("Arrêt forcé du serveur interne worker-ingest après expiration du délai")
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
			numan_log.Warn(workerShutdownCtx).Err(err).Msg("Délai dépassé lors de l'attente des workers Write-Behind")
		} else {
			numan_log.Info(workerShutdownCtx).Msg("✅ Tous les workers Write-Behind ont terminé leurs lots en cours.")
		}
		cancelWorkerWait()
	}

	// 4. Fermeture propre du Hub WebSocket et des pools de bases de données
	if role.RunsWebSocket() {
		websocket.Shutdown()
	}
	dbShutdownCtx, cancelDB := context.WithTimeout(context.Background(), 10*time.Second)
	if err := mongo.CloseMongo(dbShutdownCtx); err != nil {
		numan_log.Warn(dbShutdownCtx).Err(err).Msg("Erreur lors de la fermeture de MongoDB")
	}
	cancelDB()
	if err := postgres.ClosePostgres(); err != nil {
		numan_log.Warn(ctx).Err(err).Msg("Erreur lors de la fermeture de PostgreSQL")
	}
	if err := redis.CloseRedis(); err != nil {
		numan_log.Warn(ctx).Err(err).Msg("Erreur lors de la fermeture de Redis")
	}

	numan_log.Info(ctx).Msg("✅ Graceful Shutdown terminé proprement.")
}
