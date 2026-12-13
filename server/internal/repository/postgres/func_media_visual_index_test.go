package postgres

import (
	"bytes"
	"context"
	"database/sql/driver"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMediaVisualIndexPostgresRepository(t *testing.T) {
	ctx := context.Background()
	sha := strings.Repeat("12", 32)
	pdq := bytes.Repeat([]byte{0xab}, 32)

	t.Run("uninitialized_db_returns_database_error", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		_, err1 := FuncListLegacyMediaWithoutBlob(ctx, 0, 10)
		test.AssertDatabaseError_Postgres(t, err1)
		_, err2 := FuncLinkMediaToBlob(ctx, 1, 2, "blobs/v1/x", 1000)
		test.AssertDatabaseError_Postgres(t, err2)
		_, err3 := FuncListBlobsPendingPDQ(ctx, 0, 5, 10)
		test.AssertDatabaseError_Postgres(t, err3)
		_, err4 := FuncGetMediaVisualIndexByBlob(ctx, 1)
		test.AssertDatabaseError_Postgres(t, err4)
		err5 := FuncUpsertMediaVisualIndexPDQ(ctx, 1, sha, pdq, 90, "pdq-v1", 1000)
		test.AssertDatabaseError_Postgres(t, err5)
		_, err6 := FuncRecordMediaVisualIndexFailure(ctx, 1, sha, "pdq-v1", "boom", 5, 1000)
		test.AssertDatabaseError_Postgres(t, err6)
		_, err7 := FuncListActiveBlobsForIntegrity(ctx, 0, 10)
		test.AssertDatabaseError_Postgres(t, err7)
		_, err8 := FuncGetVisionIndexingDebt(ctx, 1000)
		test.AssertDatabaseError_Postgres(t, err8)
		_, err9 := FuncListBlobsPendingORB(ctx, 0, 5, 10)
		test.AssertDatabaseError_Postgres(t, err9)
		err10 := FuncUpsertMediaVisualIndexORB(ctx, 1, sha, 500, "orb/v1/12/12/x.orb", "orb-v1", 1000)
		test.AssertDatabaseError_Postgres(t, err10)
		_, err11 := FuncListBlobsForVisualIndexRebuild(ctx, 0, 10)
		test.AssertDatabaseError_Postgres(t, err11)
	})

	t.Run("nominal_queries_and_validation", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "content.func_list_legacy_media_without_blob"):
				return test.NewMockRows([]string{"id", "owner_id", "storage_path", "visibility", "created_at"}, [][]driver.Value{
					{int64(10), int64(5), "users/5/media/old.avif", int64(1), int64(1700000000000)},
				}), nil
			case strings.Contains(query, "content.func_link_media_to_blob"):
				return test.NewMockRows([]string{"func_link_media_to_blob"}, [][]driver.Value{{true}}), nil
			case strings.Contains(query, "content.func_list_blobs_pending_pdq"):
				return test.NewMockRows([]string{"blob_id", "sha256", "storage_path", "format", "retry_count", "created_at"}, [][]driver.Value{
					{int64(500), sha, "blobs/v1/12/12/" + sha + ".avif", "avif", int64(0), int64(1700000000000)},
				}), nil
			case strings.Contains(query, "content.func_get_media_visual_index_by_blob"):
				return test.NewMockRows([]string{
					"blob_id", "sha256", "pdq_hash", "pdq_quality", "algo_version",
					"index_status", "orb_keypoints_count", "orb_feature_path",
					"retry_count", "last_error", "indexed_at", "updated_at",
				}, [][]driver.Value{
					{int64(500), sha, pdq, int64(95), "pdq-v1", int64(1), int64(0), "", int64(0), "", int64(1700000005000), int64(1700000005000)},
				}), nil
			case strings.Contains(query, "content.func_record_media_visual_index_failure"):
				return test.NewMockRows([]string{"func_record_media_visual_index_failure"}, [][]driver.Value{{int64(variables.VisualIndexStatusQuarantined)}}), nil
			case strings.Contains(query, "content.func_list_active_blobs_for_integrity"):
				return test.NewMockRows([]string{"id", "sha256", "storage_path", "size_bytes"}, [][]driver.Value{
					{int64(500), sha, "blobs/v1/12/12/" + sha + ".avif", int64(2048)},
				}), nil
			case strings.Contains(query, "content.func_get_vision_indexing_debt"):
				return test.NewMockRows([]string{
					"sha256_backlog_count", "sha256_oldest_age_ms",
					"pdq_backlog_count", "pdq_oldest_age_ms",
					"orb_backlog_count", "orb_oldest_age_ms",
					"quarantined_count", "indexed_pdq_count", "indexed_orb_count",
				}, [][]driver.Value{
					{int64(12), int64(86400000), int64(45), int64(3600000), int64(100), int64(172800000), int64(2), int64(900), int64(0)},
				}), nil
			case strings.Contains(query, "content.func_list_blobs_pending_orb"):
				return test.NewMockRows([]string{"blob_id", "sha256", "storage_path", "format", "retry_count", "created_at"}, [][]driver.Value{
					{int64(500), sha, "blobs/v1/12/12/" + sha + ".avif", "avif", int64(0), int64(1700000000000)},
				}), nil
			case strings.Contains(query, "content.func_list_blobs_for_visual_index_rebuild"):
				return test.NewMockRows([]string{"blob_id", "sha256", "storage_path", "orb_feature_path", "orb_keypoints_count"}, [][]driver.Value{
					{int64(500), sha, "blobs/v1/12/12/" + sha + ".avif", "orb/v1/12/12/" + sha + ".orb", int64(840)},
				}), nil
			}
			return test.NewMockRows(nil, nil), nil
		}, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		})

		legacy, err1 := FuncListLegacyMediaWithoutBlob(ctx, 0, 10)
		require.NoError(t, err1)
		require.Len(t, legacy, 1)
		assert.Equal(t, int64(10), legacy[0].ID)

		linked, err2 := FuncLinkMediaToBlob(ctx, 10, 500, "blobs/v1/12/12/"+sha+".avif", 1700000005000)
		require.NoError(t, err2)
		assert.True(t, linked)

		pending, err3 := FuncListBlobsPendingPDQ(ctx, 0, 5, 10)
		require.NoError(t, err3)
		require.Len(t, pending, 1)
		assert.Equal(t, int64(500), pending[0].BlobID)

		// Invalid PDQ hash length rejected before DB write
		errBadPDQ := FuncUpsertMediaVisualIndexPDQ(ctx, 500, sha, []byte{1, 2}, 90, "pdq-v1", 1700000005000)
		test.AssertBadRequestError_Postgres(t, errBadPDQ)

		require.NoError(t, FuncUpsertMediaVisualIndexPDQ(ctx, 500, sha, pdq, 95, "pdq-v1", 1700000005000))

		idxRow, err4 := FuncGetMediaVisualIndexByBlob(ctx, 500)
		require.NoError(t, err4)
		assert.Equal(t, int16(95), idxRow.PDQQuality)
		assert.Equal(t, pdq, idxRow.PDQHash)

		newStatus, err5 := FuncRecordMediaVisualIndexFailure(ctx, 500, sha, "pdq-v1", "corrupt image", 5, 1700000006000)
		require.NoError(t, err5)
		assert.Equal(t, variables.VisualIndexStatusQuarantined, newStatus)

		integrityItems, err6 := FuncListActiveBlobsForIntegrity(ctx, 0, 10)
		require.NoError(t, err6)
		require.Len(t, integrityItems, 1)

		debt, err7 := FuncGetVisionIndexingDebt(ctx, 1700000007000)
		require.NoError(t, err7)
		assert.Equal(t, int64(12), debt.SHA256.BacklogCount)
		assert.Equal(t, int64(86400000), debt.SHA256.OldestAgeMs)
		assert.Equal(t, int64(45), debt.PDQ.BacklogCount)
		assert.Equal(t, int64(100), debt.ORB.BacklogCount)
		assert.Equal(t, int64(2), debt.QuarantinedCount)
		assert.Equal(t, int64(900), debt.IndexedPDQCount)

		pendingORB, err8 := FuncListBlobsPendingORB(ctx, 0, 5, 10)
		require.NoError(t, err8)
		require.Len(t, pendingORB, 1)
		assert.Equal(t, int64(500), pendingORB[0].BlobID)

		errBadORB := FuncUpsertMediaVisualIndexORB(ctx, 500, sha, 840, "   ", "orb-v1", 1700000008000)
		test.AssertBadRequestError_Postgres(t, errBadORB)
		require.NoError(t, FuncUpsertMediaVisualIndexORB(ctx, 500, sha, 840, "orb/v1/12/12/"+sha+".orb", "orb-v1", 1700000008000))

		rebuildItems, err9 := FuncListBlobsForVisualIndexRebuild(ctx, 0, 10)
		require.NoError(t, err9)
		require.Len(t, rebuildItems, 1)
		assert.Equal(t, 840, rebuildItems[0].ORBKeypointsCount)
	})

	t.Run("not_found_visual_index_returns_404", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{
				"blob_id", "sha256", "pdq_hash", "pdq_quality", "algo_version",
				"index_status", "orb_keypoints_count", "orb_feature_path",
				"retry_count", "last_error", "indexed_at", "updated_at",
			}, nil), nil
		}, nil)
		_, err := FuncGetMediaVisualIndexByBlob(ctx, 9999)
		test.AssertNotFoundError_Postgres(t, err, numan_error.CodeNotFound)
	})
}

func TestSchemaSQL_Phase2VisualIndexContracts(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "..", "schema.sql")
	raw, err := os.ReadFile(schemaPath)
	require.NoError(t, err)
	sqlText := string(raw)

	assert.Contains(t, sqlText, "CREATE TABLE content.media_visual_index")
	assert.Contains(t, sqlText, "ADD CONSTRAINT media_visual_index_blob_id_fkey FOREIGN KEY (blob_id) REFERENCES content.media_blobs(id) ON DELETE CASCADE")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_list_legacy_media_without_blob(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_list_blobs_pending_pdq(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_upsert_media_visual_index_pdq(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_record_media_visual_index_failure(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_list_active_blobs_for_integrity(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_get_vision_indexing_debt(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_list_blobs_pending_orb(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_upsert_media_visual_index_orb(")
	assert.Contains(t, sqlText, "CREATE FUNCTION content.func_list_blobs_for_visual_index_rebuild(")
}
