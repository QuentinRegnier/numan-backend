package compliance_service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
)

// RecordVaultAccessAudit persists a mandatory CNIL Délib. 2021-122 privileged access audit trail entry
// into PostgreSQL compliance.vault_access_audit before returning sensitive compliance data or executing DPO actions.
func RecordVaultAccessAudit(ctx context.Context, actorUserID int64, action string, targetType int16, targetID int64, legalBasisRef string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	meta := compliance_models.ClientMetaFromContext(ctx)
	audit := compliance_models.VaultAccessAuditPayload{
		ID:            pkg.SafeGenerateID(),
		ActorUserID:   actorUserID,
		ActorIP:       meta.IP,
		Action:        action,
		TargetType:    targetType,
		TargetID:      targetID,
		LegalBasisRef: legalBasisRef,
		CreatedAt:     domain.TimeToMillis(time.Now().UTC()),
	}
	if err := postgres.FuncInsertVaultAccessAudit(ctx, audit); err != nil {
		numan_log.Error(ctx).Err(err).Dep(numan_log.DepPostgres).Int64("actor_user_id", actorUserID).Action(action).Msg("vault_access_audit_insert_failed")
		return err
	}
	numan_log.Info(ctx).
		Int64("actor_user_id", actorUserID).
		Action(action).
		Int("target_type", int(targetType)).
		Int64("target_id", targetID).
		Msg("vault_access_audit_recorded")
	return nil
}
