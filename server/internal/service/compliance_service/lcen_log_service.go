package compliance_service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

func lcenActionMetricLabel(actionType int16) string {
	switch actionType {
	case compliance_models.LCENActionLogin:
		return "login"
	case compliance_models.LCENActionLogout:
		return "logout"
	case compliance_models.LCENActionCreate:
		return "create"
	case compliance_models.LCENActionUpdate:
		return "update"
	case compliance_models.LCENActionDelete:
		return "delete"
	case compliance_models.LCENActionAccountClose:
		return "account_close"
	case compliance_models.LCENActionModerationTakedown:
		return "moderation_takedown"
	default:
		return "other"
	}
}

// BuildLCENEnqueueItem construit et valide un EnqueueItem LCEN (TargetPostgres uniquement)
// afin qu'il puisse être regroupé dans un appel redis.EnqueueDBBatch synchrone.
func BuildLCENEnqueueItem(ctx context.Context, userID, sessionID int64, actionType, entityType int16, entityID int64) (redis.EnqueueItem, string, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	meta := compliance_models.ClientMetaFromContext(ctx)
	nowMs := domain.TimeToMillis(time.Now().UTC())
	logID := pkg.SafeGenerateID()

	payload := compliance_models.LCENActivityLogPayload{
		ID:            logID,
		UserID:        userID,
		SessionID:     sessionID,
		IPAddr:        meta.IP,
		SourcePort:    meta.SourcePort,
		ActionType:    actionType,
		EntityType:    entityType,
		EntityID:      entityID,
		UserAgentHash: meta.UserAgentHash,
		OccurredAt:    nowMs,
	}

	if err := payload.Validate(); err != nil {
		numan_log.Warn(ctx).Err(err).Int("action_type", int(actionType)).Int("lcen_entity_type", int(entityType)).Msg("lcen_activity_log_payload_invalid")
		return redis.EnqueueItem{}, "", false
	}

	item := redis.EnqueueItem{
		ID:           logID,
		PartitionKey: userID,
		Entity:       redis.EntityLCENLog,
		Action:       redis.ActionCreate,
		Data:         payload,
		Target:       redis.TargetPostgres, // STRICT COST & CNIL RULE: PostgreSQL compliance.lcen_activity_logs ONLY
	}
	return item, lcenActionMetricLabel(actionType), true
}

// RecordLCENMetric incrémente la métrique Prometheus après un EnqueueDBBatch réussi contenant un événement LCEN.
func RecordLCENMetric(actionLabel string) {
	if actionLabel != "" {
		metrics.Default().RecordLCENLogIngested(actionLabel, 1)
	}
}

// RecordLCENEvent asynchronously enqueues a technical LCEN Décret 2021-1362 activity log
// via the Write-Behind bus targeting PostgreSQL ONLY (NEVER MongoDB L2, Redis Object Cache L1, or MinIO/S3).
//
// This function is intentionally non-blocking to preserve sub-5ms API latency:
// enqueue failures are logged at Warn level without failing the caller's business transaction.
func RecordLCENEvent(ctx context.Context, userID, sessionID int64, actionType, entityType int16, entityID int64) {
	item, label, ok := BuildLCENEnqueueItem(ctx, userID, sessionID, actionType, entityType, entityID)
	if !ok {
		return
	}

	if err := redis.EnqueueDB(
		ctx,
		item.ID,
		item.PartitionKey,
		item.Entity,
		item.Action,
		item.Data,
		item.Target,
	); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Int("action_type", int(actionType)).Msg("lcen_activity_log_enqueue_failed")
		return
	}

	RecordLCENMetric(label)
}
