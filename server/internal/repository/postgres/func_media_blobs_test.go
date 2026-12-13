package postgres

import (
	"context"
	"database/sql/driver"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMediaBlobsPostgresRepository(t *testing.T) {
	ctx := context.Background()
	sha := strings.Repeat("ef", 32)
	path := "blobs/v1/ef/ef/" + sha + ".avif"
	blobCols := []string{
		"id", "sha256", "storage_path", "size_bytes", "format",
		"width", "height", "storage_status", "ref_count",
		"grace_until", "purge_claimed_at", "created_at", "updated_at",
	}

	t.Run("uninitialized_db_returns_database_error", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		_, err1 := FuncGetMediaBlobByID(ctx, 1)
		test.AssertDatabaseError_Postgres(t, err1)
		_, err2 := FuncGetMediaBlobBySHA256(ctx, sha)
		test.AssertDatabaseError_Postgres(t, err2)
		_, err3 := FuncResolveOrCreateMediaBlob(ctx, media_models.MediaBlobPayload{ID: 1, SHA256: sha})
		test.AssertDatabaseError_Postgres(t, err3)
		err4 := FuncUpsertMediaBlob(ctx, media_models.MediaBlobPayload{ID: 1, SHA256: sha})
		test.AssertDatabaseError_Postgres(t, err4)
		_, err5 := FuncMarkUnreferencedMediaBlobsForGC(ctx, 1000, 2000, 100)
		test.AssertDatabaseError_Postgres(t, err5)
		_, err6 := FuncClaimMediaBlobsForHardDelete(ctx, 1000, 500, 100)
		test.AssertDatabaseError_Postgres(t, err6)
		_, err7 := FuncConfirmMediaBlobHardDelete(ctx, []int64{1})
		test.AssertDatabaseError_Postgres(t, err7)
	})

	t.Run("get_by_id_and_sha256_and_resolve_and_upsert", func(t *testing.T) {
		resolveCols := append(append([]string(nil), blobCols...), "was_created", "prev_storage_status")
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "content.func_get_media_blob_by_id"):
				return test.NewMockRows(blobCols, [][]driver.Value{
					{int64(801), sha, path, int64(5120), "avif", int64(1024), int64(768), int64(1), int64(3), int64(0), int64(0), int64(1700000000000), int64(1700000000000)},
				}), nil
			case strings.Contains(query, "content.func_get_media_blob_by_sha256"):
				return test.NewMockRows(blobCols, nil), nil
			case strings.Contains(query, "content.func_resolve_or_create_media_blob"):
				return test.NewMockRows(resolveCols, [][]driver.Value{
					{int64(801), sha, path, int64(5120), "avif", int64(1024), int64(768), int64(1), int64(4), int64(0), int64(0), int64(1700000000000), int64(1700000005000), false, int64(2)},
				}), nil
			}
			return test.NewMockRows(nil, nil), nil
		}, func(query string, args []driver.NamedValue) (driver.Result, error) {
			assert.Contains(t, query, "content.func_upsert_media_blob")
			return driver.RowsAffected(1), nil
		})

		got, err := FuncGetMediaBlobByID(ctx, 801)
		require.NoError(t, err)
		assert.Equal(t, int64(801), got.ID)
		assert.Equal(t, sha, got.SHA256)
		assert.Equal(t, int64(3), got.RefCount)

		_, errNF := FuncGetMediaBlobBySHA256(ctx, sha)
		test.AssertNotFoundError_Postgres(t, errNF, numan_error.CodeNotFound)

		res, errRes := FuncResolveOrCreateMediaBlob(ctx, media_models.MediaBlobPayload{
			ID:            999,
			SHA256:        sha,
			StoragePath:   path,
			SizeBytes:     5120,
			Format:        "avif",
			Width:         1024,
			Height:        768,
			StorageStatus: variables.MediaBlobStatusActive,
			CreatedAt:     1700000005000,
		})
		require.NoError(t, errRes)
		assert.Equal(t, int64(801), res.Blob.ID)
		assert.False(t, res.WasCreated)
		assert.Equal(t, variables.MediaBlobStatusPendingDelete, res.PrevStorageStatus)

		require.NoError(t, FuncUpsertMediaBlob(ctx, res.Blob))
	})

	t.Run("gc_mark_claim_and_confirm", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "content.func_mark_unreferenced_media_blobs_for_gc"):
				return test.NewMockRows([]string{"id", "sha256"}, [][]driver.Value{
					{int64(801), sha},
				}), nil
			case strings.Contains(query, "content.func_claim_media_blobs_for_hard_delete"):
				return test.NewMockRows([]string{"id", "sha256", "storage_path"}, [][]driver.Value{
					{int64(801), sha, path},
				}), nil
			case strings.Contains(query, "content.func_confirm_media_blob_hard_delete"):
				return test.NewMockRows([]string{"func_confirm_media_blob_hard_delete"}, [][]driver.Value{{int64(1)}}), nil
			}
			return test.NewMockRows(nil, nil), nil
		}, nil)

		marked, errM := FuncMarkUnreferencedMediaBlobsForGC(ctx, 1000, 2000, 100)
		require.NoError(t, errM)
		require.Len(t, marked, 1)
		assert.Equal(t, int64(801), marked[0].ID)

		claimed, errC := FuncClaimMediaBlobsForHardDelete(ctx, 3000, 2500, 100)
		require.NoError(t, errC)
		require.Len(t, claimed, 1)
		assert.Equal(t, path, claimed[0].StoragePath)

		deleted, errConf := FuncConfirmMediaBlobHardDelete(ctx, []int64{801})
		require.NoError(t, errConf)
		assert.Equal(t, int64(1), deleted)

		emptyDel, errEmpty := FuncConfirmMediaBlobHardDelete(ctx, nil)
		require.NoError(t, errEmpty)
		assert.Equal(t, int64(0), emptyDel)
	})
}

func TestSchemaSQL_Phase1MediaBlobContracts(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "..", "schema.sql")
	raw, err := os.ReadFile(schemaPath)
	require.NoError(t, err)
	sqlText := string(raw)

	assert.Contains(t, sqlText, "CREATE TABLE content.media_blobs")
	assert.Contains(t, sqlText, "ADD CONSTRAINT media_blobs_sha256_key UNIQUE (sha256)")
	assert.Contains(t, sqlText, "ADD CONSTRAINT media_blob_id_fkey FOREIGN KEY (blob_id) REFERENCES content.media_blobs(id) ON DELETE RESTRICT")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_resolve_or_create_media_blob(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_mark_unreferenced_media_blobs_for_gc(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_claim_media_blobs_for_hard_delete(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_confirm_media_blob_hard_delete(")
}
