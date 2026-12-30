package postgres_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"sync/atomic"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infraPg "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var mediaBatchDriverSeq atomic.Int64

type mediaBatchMockDriver struct {
	queryFn func(query string, args []driver.NamedValue) (driver.Rows, error)
}

func (d *mediaBatchMockDriver) Open(string) (driver.Conn, error) {
	return &mediaBatchMockConn{queryFn: d.queryFn}, nil
}

type mediaBatchMockConn struct {
	queryFn func(query string, args []driver.NamedValue) (driver.Rows, error)
}

func (c *mediaBatchMockConn) Prepare(string) (driver.Stmt, error) {
	return nil, numan_error.New("unsupported")
}
func (c *mediaBatchMockConn) Close() error { return nil }
func (c *mediaBatchMockConn) Begin() (driver.Tx, error) {
	return nil, numan_error.New("unsupported")
}
func (c *mediaBatchMockConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.queryFn(query, args)
}

type mediaBatchMockRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *mediaBatchMockRows) Columns() []string { return r.cols }
func (r *mediaBatchMockRows) Close() error      { return nil }
func (r *mediaBatchMockRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func setupMediaBatchMockDB(t *testing.T, queryFn func(query string, args []driver.NamedValue) (driver.Rows, error)) {
	t.Helper()
	name := fmt.Sprintf("media_batch_mock_%d", mediaBatchDriverSeq.Add(1))
	sql.Register(name, &mediaBatchMockDriver{queryFn: queryFn})
	db, err := sql.Open(name, "")
	require.NoError(t, err)

	origDB := infraPg.PostgresDB
	origRead := infraPg.PostgresReadDB
	infraPg.PostgresDB = db
	infraPg.PostgresReadDB = db
	t.Cleanup(func() {
		_ = db.Close()
		infraPg.PostgresDB = origDB
		infraPg.PostgresReadDB = origRead
	})
}

func TestLoadMediaBatch(t *testing.T) {
	ctx := context.Background()
	cols := []string{"id", "owner_id", "blob_id", "storage_path", "visibility", "ia_score", "created_at", "updated_at"}

	t.Run("empty input returns non-nil empty map without touching DB", func(t *testing.T) {
		origDB := infraPg.PostgresDB
		origRead := infraPg.PostgresReadDB
		infraPg.PostgresDB = nil
		infraPg.PostgresReadDB = nil
		t.Cleanup(func() {
			infraPg.PostgresDB = origDB
			infraPg.PostgresReadDB = origRead
		})

		got, err := postgres.FuncLoadMediaBatch(ctx, nil)
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("zero rows returns non-nil mutable empty map", func(t *testing.T) {
		setupMediaBatchMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return &mediaBatchMockRows{cols: cols}, nil
		})

		got, err := postgres.FuncLoadMediaBatch(ctx, []int64{300001, 300002})
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("multiple rows scanned in strict column order", func(t *testing.T) {
		setupMediaBatchMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return &mediaBatchMockRows{
				cols: cols,
				data: [][]driver.Value{
					{int64(500001), int64(42), int64(901), "avatars/500001.avif", int64(1), float64(0.95), int64(1000), int64(2000)},
					{int64(500002), int64(43), int64(902), "avatars/500002.avif", int64(1), float64(0.80), int64(1100), int64(2100)},
				},
			}, nil
		})

		got, err := postgres.FuncLoadMediaBatch(ctx, []int64{500001, 500002, 500003})
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, "avatars/500001.avif", got[500001].StoragePath)
		assert.Equal(t, int64(42), got[500001].OwnerID)
		assert.Equal(t, int64(902), got[500002].BlobID)
		assert.Equal(t, int64(2100), got[500002].UpdatedAt)
	})

	t.Run("query error propagates wrapped AppError", func(t *testing.T) {
		setupMediaBatchMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("connection refused")
		})

		_, err := postgres.FuncLoadMediaBatch(ctx, []int64{500001})
		require.Error(t, err)
	})
}
