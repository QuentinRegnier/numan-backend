package admin_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/infra_telemetry_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// GetTelemetryOverviewService retourne le snapshot unifié de télémétrie d'un datacenter pour l'Admin Panel.
func GetTelemetryOverviewService(ctx context.Context, callerID int64, adminGrade int, input *admin_models.GetTelemetryOverviewInput) (*admin_models.GetTelemetryOverviewOutput, error) {
	if callerID <= 0 {
		return nil, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification requise.", nil)
	}
	if adminGrade != variables.UserGradeAdmin && adminGrade != variables.MemberRoleAdmin {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Privilèges d'administrateur requis.", nil)
	}
	if input == nil {
		input = &admin_models.GetTelemetryOverviewInput{}
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by admin_models.GetTelemetryOverviewInput.Validate; propagate it without wrapping again.
		return nil, err
	}

	snap, err := infra_telemetry_service.GetOrComputeTelemetrySnapshot(ctx, input.Datacenter)
	if err != nil {
		if appErr, ok := numan_error.AsAppError(err); ok {
			// Error already wrapped by infra_telemetry_service.GetOrComputeTelemetrySnapshot; propagate it without wrapping again.
			return nil, appErr
		}
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeInternalError, "Impossible de récupérer le snapshot de télémétrie datacenter.", err)
	}
	if snap == nil {
		return nil, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "Aucun snapshot de télémétrie disponible pour ce datacenter.", nil)
	}

	if snap.VisionIndexing == nil {
		if debtSnap := metrics.Default().VisionIndexingDebtSnapshot(); debtSnap != nil {
			snap.VisionIndexing = debtSnap
		} else if debt, errDebt := vision_service.RefreshVisionIndexingDebt(ctx); errDebt == nil && debt.ObservedAtMs > 0 {
			snap.VisionIndexing = &debt
		}
	}

	numan_log.Info(ctx).
		Datacenter(snap.Datacenter).
		Str("regime", string(snap.SchedulerRegime)).
		Msg("admin_telemetry_overview_viewed")

	return snap, nil
}
