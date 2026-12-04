package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncGetWatermarkDeliveryByID resolves forensic attribution metadata from PostgreSQL
// for a 61-bit BCH5 watermark_id extracted from a leaked image.
func FuncGetWatermarkDeliveryByID(ctx context.Context, watermarkID int64) (watermark_models.WatermarkDeliveryRecord, error) {
	if watermarkID <= 0 || watermarkID > watermark_models.MaxWatermarkID61Bit {
		return watermark_models.WatermarkDeliveryRecord{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Identifiant watermark 61 bits invalide.",
			nil,
		)
	}
	db := infradb.ReadDB()
	if db == nil {
		return watermark_models.WatermarkDeliveryRecord{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeDatabaseError,
			"Base de données PostgreSQL indisponible.",
			numan_error.New("postgres read db is nil"),
		)
	}

	var rec watermark_models.WatermarkDeliveryRecord
	query := "SELECT * FROM content.func_get_watermark_delivery_by_id($1)"
	row := db.QueryRowContext(ctx, query, watermarkID)
	if err := row.Scan(
		&rec.WatermarkID,
		&rec.MediaID,
		&rec.MediaVersionOrETag,
		&rec.AuthorID,
		&rec.RecipientID,
		&rec.ContextType,
		&rec.ContextID,
		&rec.IdempotencyKey,
		&rec.IssuedAtMs,
		&rec.RenderedAtMs,
		&rec.Status,
		&rec.DatacenterID,
		&rec.RenderCount,
		&rec.UpdatedAtMs,
	); err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return watermark_models.WatermarkDeliveryRecord{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Aucune livraison watermark trouvée pour cet identifiant.",
				err,
			)
		}
		return watermark_models.WatermarkDeliveryRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur lors de la lecture forensique du watermark.",
			err,
		)
	}

	return rec, nil
}
