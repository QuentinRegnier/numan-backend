package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// ResolveMediaBlobResult encapsule le résultat atomique de content.func_resolve_or_create_media_blob.
type ResolveMediaBlobResult struct {
	Blob              media_models.MediaBlobPayload
	WasCreated        bool
	PrevStorageStatus int16
}

// FuncGetMediaBlobByID récupère un blob physique depuis PostgreSQL L3 par son identifiant.
func FuncGetMediaBlobByID(ctx context.Context, blobID int64) (media_models.MediaBlobPayload, error) {
	if pgInfra.ReadDB() == nil {
		return media_models.MediaBlobPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT id, sha256, storage_path, size_bytes, format, width, height, storage_status, ref_count, grace_until, purge_claimed_at, created_at, updated_at FROM content.func_get_media_blob_by_id($1)`

	var b media_models.MediaBlobPayload
	err := pgInfra.ReadDB().QueryRowContext(ctx, query, blobID).Scan(
		&b.ID,
		&b.SHA256,
		&b.StoragePath,
		&b.SizeBytes,
		&b.Format,
		&b.Width,
		&b.Height,
		&b.StorageStatus,
		&b.RefCount,
		&b.GraceUntil,
		&b.PurgeClaimedAt,
		&b.CreatedAt,
		&b.UpdatedAt,
	)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return media_models.MediaBlobPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Blob média introuvable.",
				numan_error.Errorf("media blob %d not found in PostgreSQL (L3)", blobID),
			)
		}
		return media_models.MediaBlobPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer le blob média.",
			err,
		)
	}

	return b, nil
}

// FuncGetMediaBlobBySHA256 récupère un blob physique depuis PostgreSQL L3 par son empreinte SHA-256.
func FuncGetMediaBlobBySHA256(ctx context.Context, sha256Hex string) (media_models.MediaBlobPayload, error) {
	if pgInfra.ReadDB() == nil {
		return media_models.MediaBlobPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	normSHA := strings.ToLower(strings.TrimSpace(sha256Hex))
	const query = `SELECT id, sha256, storage_path, size_bytes, format, width, height, storage_status, ref_count, grace_until, purge_claimed_at, created_at, updated_at FROM content.func_get_media_blob_by_sha256($1)`

	var b media_models.MediaBlobPayload
	err := pgInfra.ReadDB().QueryRowContext(ctx, query, normSHA).Scan(
		&b.ID,
		&b.SHA256,
		&b.StoragePath,
		&b.SizeBytes,
		&b.Format,
		&b.Width,
		&b.Height,
		&b.StorageStatus,
		&b.RefCount,
		&b.GraceUntil,
		&b.PurgeClaimedAt,
		&b.CreatedAt,
		&b.UpdatedAt,
	)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return media_models.MediaBlobPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Blob média introuvable.",
				numan_error.Errorf("media blob sha256=%s not found in PostgreSQL (L3)", normSHA),
			)
		}
		return media_models.MediaBlobPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer le blob média par SHA-256.",
			err,
		)
	}

	return b, nil
}

// FuncResolveOrCreateMediaBlob résout ou crée atomiquement un blob physique dans content.media_blobs
// (ON CONFLICT (sha256) DO NOTHING + FOR UPDATE réactivation) pour garantir un blob_id canonique unique
// même sous uploads simultanés.
func FuncResolveOrCreateMediaBlob(ctx context.Context, candidate media_models.MediaBlobPayload) (ResolveMediaBlobResult, error) {
	if pgInfra.WriteDB() == nil {
		return ResolveMediaBlobResult{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT id, sha256, storage_path, size_bytes, format, width, height, storage_status, ref_count, grace_until, purge_claimed_at, created_at, updated_at, was_created, prev_storage_status
		FROM content.func_resolve_or_create_media_blob($1, $2, $3, $4, $5, $6, $7, $8)`

	var res ResolveMediaBlobResult
	err := pgInfra.WriteDB().QueryRowContext(
		ctx,
		query,
		candidate.ID,
		strings.ToLower(strings.TrimSpace(candidate.SHA256)),
		candidate.StoragePath,
		candidate.SizeBytes,
		candidate.Format,
		candidate.Width,
		candidate.Height,
		candidate.CreatedAt,
	).Scan(
		&res.Blob.ID,
		&res.Blob.SHA256,
		&res.Blob.StoragePath,
		&res.Blob.SizeBytes,
		&res.Blob.Format,
		&res.Blob.Width,
		&res.Blob.Height,
		&res.Blob.StorageStatus,
		&res.Blob.RefCount,
		&res.Blob.GraceUntil,
		&res.Blob.PurgeClaimedAt,
		&res.Blob.CreatedAt,
		&res.Blob.UpdatedAt,
		&res.WasCreated,
		&res.PrevStorageStatus,
	)
	if err != nil {
		return ResolveMediaBlobResult{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de résoudre ou créer le blob média en PostgreSQL.",
			err,
		)
	}

	return res, nil
}

// FuncUpsertMediaBlob exécute un upsert idempotent dans content.media_blobs (utilisé par le worker Write-Behind / backfill).
func FuncUpsertMediaBlob(ctx context.Context, blob media_models.MediaBlobPayload) error {
	if pgInfra.WriteDB() == nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT content.func_upsert_media_blob($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`
	if _, err := pgInfra.WriteDB().ExecContext(
		ctx,
		query,
		blob.ID,
		strings.ToLower(strings.TrimSpace(blob.SHA256)),
		blob.StoragePath,
		blob.SizeBytes,
		blob.Format,
		blob.Width,
		blob.Height,
		blob.StorageStatus,
		blob.RefCount,
		blob.GraceUntil,
		blob.CreatedAt,
		blob.UpdatedAt,
	); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de persister le blob média en PostgreSQL.",
			err,
		)
	}
	return nil
}
