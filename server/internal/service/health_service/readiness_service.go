package health_service

import (
	"context"
	json "github.com/goccy/go-json"
	"strconv"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/health_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	repoMongo "github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	repoPostgres "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
)

const readinessCheckTimeout = 1500 * time.Millisecond

// ReadinessChecker injecte les vérifications de connectivité L1/L2/L3 (facilitant les tests unitaires).
type ReadinessChecker struct {
	CheckRedis        func(ctx context.Context) error
	CheckRedisObjects func(ctx context.Context) error
	CheckRedisPubSub  func(ctx context.Context) error
	RedisPubSubCrit   bool
	CheckPostgres     func(ctx context.Context) error
	CheckPostgresRead func(ctx context.Context) error
	CheckMongo        func(ctx context.Context) error
}

type readinessRaw struct {
	identity        health_models.NodeIdentity
	status          string
	hasChecks       bool
	hasRedisObjects bool
	hasRedisPubSub  bool
	hasPostgresRead bool
	redisStatus     string
	redisCoreStatus string
	redisObjStatus  string
	redisPubStatus  string
	pgStatus        string
	pgReadStatus    string
	mongoStatus     string
}

type probeTask struct {
	name     string
	fn       func(context.Context) error
	critical bool
	err      error
}

// DefaultReadinessChecker construit le vérificateur standard via cache_service et les repositories L2/L3.
func DefaultReadinessChecker() ReadinessChecker {
	id := CurrentNodeIdentity()
	pubsubCritical := id.Role == "" || id.Role == "monolith" || id.Role == "ws_node"

	checker := ReadinessChecker{
		CheckRedis:      cache_service.PingRedisCore,
		RedisPubSubCrit: pubsubCritical,
		CheckPostgres:   repoPostgres.FuncPingWrite,
		CheckMongo:      repoMongo.FuncPingMongo,
	}

	if cache_service.HasDedicatedObjectPool() {
		checker.CheckRedisObjects = cache_service.PingRedisObjects
	}
	if cache_service.HasDedicatedPubSub() {
		checker.CheckRedisPubSub = cache_service.PingRedisPubSub
	}
	if repoPostgres.FuncHasDedicatedReadPool() {
		checker.CheckPostgresRead = repoPostgres.FuncPingRead
	}
	return checker
}

func runProbe(ctx context.Context, wg *sync.WaitGroup, task *probeTask) {
	defer wg.Done()
	task.err = task.fn(ctx)
}

func executeReadiness(parentCtx context.Context, checker ReadinessChecker) (readinessRaw, bool) {
	id := CurrentNodeIdentity()
	raw := readinessRaw{
		identity: id,
	}

	if IsShuttingDown() {
		raw.status = "shutting_down"
		return raw, false
	}

	ctx, cancel := context.WithTimeout(parentCtx, readinessCheckTimeout)
	defer cancel()

	pubsubCritical := checker.RedisPubSubCrit || id.Role == "" || id.Role == "monolith" || id.Role == "ws_node"

	// Tableau fixe sur la pile : zéro allocation de map, zéro mutex, zéro closure capturant l'état partagé.
	var tasks [6]probeTask
	count := 0
	if checker.CheckRedis != nil {
		tasks[count] = probeTask{name: "redis", fn: checker.CheckRedis, critical: true}
		count++
	}
	if checker.CheckRedisObjects != nil {
		tasks[count] = probeTask{name: "redis_objects", fn: checker.CheckRedisObjects, critical: false}
		count++
	}
	if checker.CheckRedisPubSub != nil {
		tasks[count] = probeTask{name: "redis_pubsub", fn: checker.CheckRedisPubSub, critical: pubsubCritical}
		count++
	}
	if checker.CheckPostgres != nil {
		tasks[count] = probeTask{name: "postgres", fn: checker.CheckPostgres, critical: true}
		count++
	}
	if checker.CheckPostgresRead != nil {
		tasks[count] = probeTask{name: "postgres_read", fn: checker.CheckPostgresRead, critical: false}
		count++
	}
	if checker.CheckMongo != nil {
		tasks[count] = probeTask{name: "mongo", fn: checker.CheckMongo, critical: true}
		count++
	}

	if count > 1 {
		var wg sync.WaitGroup
		wg.Add(count - 1)
		for i := 0; i < count-1; i++ {
			go runProbe(ctx, &wg, &tasks[i])
		}
		// Exécute la dernière sonde sur la goroutine appelante pour économiser un spawn et un réveil scheduler.
		tasks[count-1].err = tasks[count-1].fn(ctx)
		wg.Wait()
	} else if count == 1 {
		tasks[0].err = tasks[0].fn(ctx)
	}

	raw.hasChecks = true
	raw.hasRedisObjects = checker.CheckRedisObjects != nil
	raw.hasRedisPubSub = checker.CheckRedisPubSub != nil
	raw.hasPostgresRead = checker.CheckPostgresRead != nil
	raw.redisStatus = "ok"
	raw.redisCoreStatus = "ok"
	raw.redisObjStatus = "ok"
	raw.redisPubStatus = "ok"
	raw.pgStatus = "ok"
	raw.pgReadStatus = "ok"
	raw.mongoStatus = "ok"

	ready := true
	for i := 0; i < count; i++ {
		t := &tasks[i]
		if t.err == nil {
			continue
		}
		numan_log.Warn(ctx).Err(t.err).Dep(t.name).Bool("critical", t.critical).Msg("readiness_check_failed")
		state := "degraded"
		if t.critical {
			state = "error"
			ready = false
		}
		switch t.name {
		case "redis":
			raw.redisStatus = state
			raw.redisCoreStatus = state
		case "redis_objects":
			raw.redisObjStatus = state
		case "redis_pubsub":
			raw.redisPubStatus = state
		case "postgres":
			raw.pgStatus = state
		case "postgres_read":
			raw.pgReadStatus = state
		case "mongo":
			raw.mongoStatus = state
		}
	}

	if !ready {
		raw.status = "not_ready"
		return raw, false
	}
	raw.status = "ready"
	return raw, true
}

// CheckReadiness vérifie l'état de drainage et les 3 couches de stockage L1/L2/L3.
// Retourne le payload typé et un booléen indiquant si le pod est prêt (HTTP 200 vs 503).
//   - redis / redis_core : CRITIQUE (503 en cas d'échec)
//   - redis_objects (Tier 2 non-répliqué) : DÉGRADÉ TOLÉRÉ (200 OK avec "degraded", repli MongoDB L2)
//   - redis_pubsub (Tier 3) : CRITIQUE sur ws_node/monolith, DÉGRADÉ TOLÉRÉ sur api_node/worker_node/scheduler_node
//   - postgres_read : DÉGRADÉ TOLÉRÉ tant que Primary reste joignable
func CheckReadiness(parentCtx context.Context, checker ReadinessChecker) (health_models.ReadinessOutput, bool) {
	raw, ready := executeReadiness(parentCtx, checker)
	out := health_models.ReadinessOutput{
		Status: raw.status,
	}
	if raw.identity.Role != "" {
		out.Role = raw.identity.Role
		out.Datacenter = raw.identity.Datacenter
		out.NodeID = raw.identity.NodeID
	}
	if raw.hasChecks {
		checks := make(map[string]string, 7)
		checks["redis"] = raw.redisStatus
		checks["redis_core"] = raw.redisCoreStatus
		checks["postgres"] = raw.pgStatus
		checks["mongo"] = raw.mongoStatus
		if raw.hasRedisObjects {
			checks["redis_objects"] = raw.redisObjStatus
		}
		if raw.hasRedisPubSub {
			checks["redis_pubsub"] = raw.redisPubStatus
		}
		if raw.hasPostgresRead {
			checks["postgres_read"] = raw.pgReadStatus
		}
		out.Checks = checks
	}
	return out, ready
}

// AppendReadinessJSON exécute les sondes /readyz et sérialise directement le JSON dans dst
// sans allouer de map[string]string ni recourir à la réflexion encoding/json.
func AppendReadinessJSON(dst []byte, parentCtx context.Context, checker ReadinessChecker) ([]byte, bool) {
	raw, ready := executeReadiness(parentCtx, checker)

	dst = append(dst, `{"status":"`...)
	dst = append(dst, raw.status...)
	dst = append(dst, '"')

	if raw.identity.Role != "" {
		dst = append(dst, `,"role":`...)
		dst = appendJSONString(dst, raw.identity.Role)
		if raw.identity.Datacenter != "" {
			dst = append(dst, `,"datacenter":`...)
			dst = appendJSONString(dst, raw.identity.Datacenter)
		}
		if raw.identity.NodeID != 0 {
			dst = append(dst, `,"node_id":`...)
			dst = strconv.AppendInt(dst, raw.identity.NodeID, 10)
		}
	}

	if raw.hasChecks {
		dst = append(dst, `,"checks":{"mongo":"`...)
		dst = append(dst, raw.mongoStatus...)
		dst = append(dst, `","postgres":"`...)
		dst = append(dst, raw.pgStatus...)
		if raw.hasPostgresRead {
			dst = append(dst, `","postgres_read":"`...)
			dst = append(dst, raw.pgReadStatus...)
		}
		dst = append(dst, `","redis":"`...)
		dst = append(dst, raw.redisStatus...)
		dst = append(dst, `","redis_core":"`...)
		dst = append(dst, raw.redisCoreStatus...)
		if raw.hasRedisObjects {
			dst = append(dst, `","redis_objects":"`...)
			dst = append(dst, raw.redisObjStatus...)
		}
		if raw.hasRedisPubSub {
			dst = append(dst, `","redis_pubsub":"`...)
			dst = append(dst, raw.redisPubStatus...)
		}
		dst = append(dst, `"}`...)
	}

	dst = append(dst, '}')
	return dst, ready
}

func appendJSONString(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			b, _ := json.Marshal(s)
			return append(dst, b...)
		}
	}
	dst = append(dst, '"')
	dst = append(dst, s...)
	return append(dst, '"')
}
