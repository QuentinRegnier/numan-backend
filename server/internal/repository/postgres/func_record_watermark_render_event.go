package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncRecordWatermarkRenderEvent updates non-critical post-render telemetry fields
// (rendered_at, status, render_count, last_render_duration_ms, last_error_code) idempotently.
func FuncRecordWatermarkRenderEvent(
	ctx context.Context,
	watermarkID int64,
	renderedAtMs int64,
	status int16,
	durationMs int32,
	errorCode string,
) error {
	db := infradb.WriteDB()
	if db == nil {
		return numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeDatabaseError,
			"Base de données PostgreSQL indisponible.",
			numan_error.New("postgres write db is nil"),
		)
	}

	if _, err := db.ExecContext(
		ctx,
		"SELECT content.func_record_watermark_render_event($1, $2, $3, $4, $5)",
		watermarkID,
		renderedAtMs,
		status,
		durationMs,
		errorCode,
	); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Échec de mise à jour de l'événement de rendu watermark.",
			err,
		)
	}
	return nil
}
