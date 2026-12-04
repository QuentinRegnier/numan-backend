package postgres

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncAllocateWatermarkIDLease executes the durable PostgreSQL HiLo lease allocator
// (content.func_allocate_watermark_id_lease) on the Primary writer connection.
// Critical path: never routed through asynchronous Redis QueueDB.
func FuncAllocateWatermarkIDLease(
	ctx context.Context,
	leaseID string,
	datacenterID string,
	blockSize int64,
	ttlMs int64,
	issuedByPod string,
) (watermark_models.LeaseOutput, error) {
	db := infradb.WriteDB()
	if db == nil {
		return watermark_models.LeaseOutput{}, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeDatabaseError,
			"Base de données PostgreSQL indisponible pour l'allocation HiLo.",
			numan_error.New("postgres write db is nil"),
		)
	}

	var (
		outLeaseID string
		outDC      string
		startID    int64
		endID      int64
		issuedMs   int64
		expiresMs  int64
	)

	query := "SELECT * FROM content.func_allocate_watermark_id_lease($1::uuid, $2, $3, $4, $5)"
	row := db.QueryRowContext(ctx, query, leaseID, strings.ToLower(strings.TrimSpace(datacenterID)), blockSize, ttlMs, issuedByPod)
	if err := row.Scan(&outLeaseID, &outDC, &startID, &endID, &issuedMs, &expiresMs); err != nil {
		if strings.Contains(err.Error(), "exhausted") {
			return watermark_models.LeaseOutput{}, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeWatermarkLeaseExhausted,
				"Espace d'identifiants watermark 61 bits épuisé.",
				err,
			)
		}
		return watermark_models.LeaseOutput{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Échec de l'allocation durable d'un bail HiLo watermark.",
			err,
		)
	}

	return watermark_models.LeaseOutput{
		LeaseID:      outLeaseID,
		DatacenterID: outDC,
		StartID:      startID,
		EndID:        endID,
		IssuedAt:     domain.MillisToTime(issuedMs).Format(time.RFC3339),
		ExpiresAt:    domain.MillisToTime(expiresMs).Format(time.RFC3339),
	}, nil
}
