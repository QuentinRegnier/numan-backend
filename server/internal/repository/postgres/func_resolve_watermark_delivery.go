package postgres

import (
	"context"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncResolveWatermarkDelivery atomically persists or retrieves the canonical 61-bit
// watermark_id in PostgreSQL (content.func_resolve_watermark_delivery) on the Primary writer.
// Critical path: guarantees that concurrent/retried requests for the same canonical delivery
// scope ALWAYS receive one durable watermark_id BEFORE any image is rendered.
func FuncResolveWatermarkDelivery(
	ctx context.Context,
	in watermark_models.ResolveDeliveryInput,
) (watermark_models.ResolveDeliveryOutput, error) {
	db := infradb.WriteDB()
	if db == nil {
		return watermark_models.ResolveDeliveryOutput{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeDatabaseError,
			"Base de données PostgreSQL indisponible pour la résolution watermark.",
			numan_error.New("postgres write db is nil"),
		)
	}

	var out watermark_models.ResolveDeliveryOutput
	query := "SELECT * FROM content.func_resolve_watermark_delivery($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)"
	row := db.QueryRowContext(
		ctx,
		query,
		in.CandidateWatermarkID,
		in.MediaID,
		in.MediaVersionOrETag,
		in.AuthorID,
		in.RecipientID,
		in.ContextType,
		in.ContextID,
		in.IdempotencyKey,
		in.IssuedAtMs,
		strings.ToLower(strings.TrimSpace(in.DatacenterID)),
	)

	if err := row.Scan(
		&out.WatermarkID,
		&out.MediaID,
		&out.MediaVersionOrETag,
		&out.AuthorID,
		&out.RecipientID,
		&out.ContextType,
		&out.ContextID,
		&out.Status,
		&out.DatacenterID,
		&out.CreatedNew,
	); err != nil {
		return watermark_models.ResolveDeliveryOutput{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Échec de la résolution canonique watermark en base de données.",
			err,
		)
	}

	return out, nil
}
