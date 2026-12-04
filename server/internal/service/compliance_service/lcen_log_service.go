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

// RecordLCENEvent asynchronously enqueues a technical LCEN Décret 2021-1362 activity log
// via the Write-Behind bus targeting PostgreSQL ONLY (NEVER MongoDB L2, Redis Object Cache L1, or MinIO/S3).
//
// This function is intentionally non-blocking to preserve sub-5ms API latency:
// enqueue failures are logged at Warn level without failing the caller's business transaction.
func RecordLCENEvent(ctx context.Context, userID, sessionID int64, actionType, entityType int16, entityID int64) {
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
		numan_log.Warn(ctx).Err(err).Int("action_type", int(actionType)).Int("entity_type", int(entityType)).Msg("LCEN activity log payload invalide (ignoré)")
		return
	}

	if err := redis.EnqueueDB(
		ctx,
		logID,
		userID,
		redis.EntityLCENLog,
		redis.ActionCreate,
		payload,
		redis.TargetPostgres, // STRICT COST & CNIL RULE: PostgreSQL compliance.lcen_activity_logs ONLY
	); err != nil {
		numan_log.Warn(ctx).Err(err).Int64("user_id", userID).Int("action_type", int(actionType)).Msg("Échec d'enfilage asynchrone du log technique LCEN")
		return
	}

	metrics.Default().RecordLCENLogIngested(lcenActionMetricLabel(actionType), 1)
}
