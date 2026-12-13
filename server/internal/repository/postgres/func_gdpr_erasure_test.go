package postgres_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncCreateErasureRequest_SuccessAndConflict(t *testing.T) {
	ctx := context.Background()
	emailHash := strings.Repeat("a", 64)
	rec := compliance_models.ErasureRequestRecord{
		ID:           1001,
		UserID:       42,
		EmailSHA256:  emailHash,
		RequestType:  compliance_models.ErasureTypeUserSelf,
		State:        compliance_models.ErasureStateGracePeriod,
		GraceUntilMs: 2000000,
		RequestedBy:  42,
		CreatedAt:    1000000,
		UpdatedAt:    1000000,
	}

	t.Run("success", func(t *testing.T) {
		test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
			assert.Contains(t, query, "INSERT INTO compliance.erasure_requests")
			return driver.RowsAffected(1), nil
		})

		require.NoError(t, postgres.FuncCreateErasureRequest(ctx, rec))
	})

	t.Run("duplicate key conflict returns CodeErasureAlreadyPending", func(t *testing.T) {
		test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return nil, errors.New("pq: duplicate key value violates unique constraint uq_erasure_requests_active_user")
		})

		err := postgres.FuncCreateErasureRequest(ctx, rec)
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, numan_error.CodeErasureAlreadyPending, appErr.Code)
	})
}

func TestFuncGetAndCancelAndListErasureRequests(t *testing.T) {
	ctx := context.Background()
	emailHash := strings.Repeat("b", 64)
	cols := []string{
		"id", "user_id", "email_sha256", "request_type", "state", "grace_until_ms", "requested_by",
		"reason", "progress_json", "report_json", "last_error", "created_at", "updated_at", "completed_at",
	}

	t.Run("FuncGetLatestErasureRequestByUser returns nil on ErrNoRows", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, nil), nil
		}, nil)

		got, err := postgres.FuncGetLatestErasureRequestByUser(ctx, 42)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("FuncGetLatestErasureRequestByUser returns record", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, [][]driver.Value{{
				int64(1001), int64(42), emailHash, int64(0), "GRACE_PERIOD", int64(2000000), int64(42),
				"bye", []byte(`{"username":"alice"}`), []byte(`{}`), "", int64(1000000), int64(1000000), int64(0),
			}}), nil
		}, nil)

		got, err := postgres.FuncGetLatestErasureRequestByUser(ctx, 42)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, int64(1001), got.ID)
		assert.Equal(t, "GRACE_PERIOD", got.State)
	})

	t.Run("FuncCancelErasureRequestInGrace returns canceled record", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "SET state = 'CANCELED'")
			return test.NewMockRows(cols, [][]driver.Value{{
				int64(1001), int64(42), emailHash, int64(0), "CANCELED", int64(2000000), int64(42),
				"bye", []byte(`{}`), []byte(`{}`), "", int64(1000000), int64(1500000), int64(0),
			}}), nil
		}, nil)

		got, err := postgres.FuncCancelErasureRequestInGrace(ctx, 42, 1500000)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, compliance_models.ErasureStateCanceled, got.State)
	})

	t.Run("FuncCancelErasureRequestInGrace returns nil when expired", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, sql.ErrNoRows
		}, nil)

		got, err := postgres.FuncCancelErasureRequestInGrace(ctx, 42, 9999999)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("FuncListDueErasureRequests returns due list", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "WHERE state NOT IN ('COMPLETED', 'CANCELED')")
			return test.NewMockRows(cols, [][]driver.Value{{
				int64(1001), int64(42), emailHash, int64(0), "REQUESTED", int64(1000000), int64(42),
				"", []byte(`{}`), []byte(`{}`), "", int64(900000), int64(900000), int64(0),
			}}), nil
		}, nil)

		list, err := postgres.FuncListDueErasureRequests(ctx, 1000500, 10)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, int64(42), list[0].UserID)
	})
}

func TestFuncUpdateStateAndDeactivateAndSessionsAndExists(t *testing.T) {
	ctx := context.Background()

	test.SetupMockDB(t,
		func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "SELECT EXISTS") {
				return test.NewMockRows([]string{"exists"}, [][]driver.Value{{true}}), nil
			}
			return test.NewMockRows(nil, nil), nil
		},
		func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(2), nil
		},
	)

	require.NoError(t, postgres.FuncUpdateErasureRequestState(ctx, 1001, "COMPLETED", []byte(`{"l3_rows_deleted":5}`), []byte(`{"l3_rows_deleted":5}`), "", 2000, 2000))
	require.NoError(t, postgres.FuncSetUserDeactivated(ctx, 42, true, 2000))
	n, err := postgres.FuncDeleteAllUserSessionsPG(ctx, 42)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n)

	exists, err := postgres.FuncCheckUserExistsPG(ctx, 42)
	require.NoError(t, err)
	assert.True(t, exists)
}

func TestFuncUserMediaAndMessagingAndChunkedL3Purge(t *testing.T) {
	ctx := context.Background()

	t.Run("FuncListUserMediaForErasure & FuncConfirmUserMediaDeletedPG", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "FROM content.media") {
					return test.NewMockRows([]string{"id", "blob_id", "storage_path"}, [][]driver.Value{
						{int64(501), int64(0), "users/42/avatar.avif"},
						{int64(502), int64(9001), "blobs/v1/aa/bb/hash.avif"},
					}), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(2), nil
			},
		)

		items, err := postgres.FuncListUserMediaForErasure(ctx, 42, false, 100)
		require.NoError(t, err)
		require.Len(t, items, 2)
		assert.Equal(t, "users/42/avatar.avif", items[0].StoragePath)

		delCount, err := postgres.FuncConfirmUserMediaDeletedPG(ctx, []int64{501, 502})
		require.NoError(t, err)
		assert.Equal(t, int64(2), delCount)
	})

	t.Run("FuncProcessUserMessagingErasurePG dissociates messages and transfers ownership", func(t *testing.T) {
		var sawDissociate, sawTransfer bool
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "SELECT conversation_id FROM messaging.members") {
					return test.NewMockRows([]string{"conversation_id"}, [][]driver.Value{{int64(700)}, {int64(701)}}), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				if strings.Contains(query, "WITH owned_convs AS") {
					sawTransfer = true
				}
				if strings.Contains(query, "SET sender_id = 0") {
					sawDissociate = true
					assert.Contains(t, query, "media_unavailable")
				}
				return driver.RowsAffected(3), nil
			},
		)

		res, err := postgres.FuncProcessUserMessagingErasurePG(ctx, 42, true, 1700000000000)
		require.NoError(t, err)
		assert.True(t, sawTransfer)
		assert.True(t, sawDissociate)
		assert.Equal(t, []int64{700, 701}, res.AffectedConvIDs)
		assert.Equal(t, int64(3), res.MessagesDissociated)
		assert.Equal(t, int64(3), res.OwnershipsTransferred)
	})

	t.Run("FuncPurgeUserL3DataChunked deletes user tables including reposts, banned_devices, banned_certifications, and stegano_bans", func(t *testing.T) {
		var (
			sawDeleteUsers           bool
			sawDeleteStegano         bool
			sawDeleteReposts         bool
			sawDeleteExpiredDevices  bool
			sawDecoupleActiveDevices bool
			sawDeleteExpiredCerts    bool
			sawDecoupleActiveCerts   bool
		)
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "SELECT id FROM content.posts") {
					return test.NewMockRows([]string{"id"}, [][]driver.Value{{int64(9001)}}), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				switch {
				case strings.Contains(query, "DELETE FROM auth.users"):
					sawDeleteUsers = true
				case strings.Contains(query, "DELETE FROM moderation.stegano_bans"):
					sawDeleteStegano = true
				case strings.Contains(query, "DELETE FROM content.reposts"):
					sawDeleteReposts = true
				case strings.Contains(query, "DELETE FROM moderation.banned_devices"):
					sawDeleteExpiredDevices = true
				case strings.Contains(query, "UPDATE moderation.banned_devices SET user_id = 0"):
					sawDecoupleActiveDevices = true
				case strings.Contains(query, "DELETE FROM moderation.banned_certifications"):
					sawDeleteExpiredCerts = true
				case strings.Contains(query, "UPDATE moderation.banned_certifications SET user_id = 0"):
					sawDecoupleActiveCerts = true
				}
				return driver.RowsAffected(1), nil
			},
		)

		deleted, postIDs, done, err := postgres.FuncPurgeUserL3DataChunked(ctx, 42, 250, true)
		require.NoError(t, err)
		assert.True(t, done)
		assert.True(t, sawDeleteUsers)
		assert.True(t, sawDeleteStegano)
		assert.True(t, sawDeleteReposts)
		assert.True(t, sawDeleteExpiredDevices)
		assert.True(t, sawDecoupleActiveDevices)
		assert.True(t, sawDeleteExpiredCerts)
		assert.True(t, sawDecoupleActiveCerts)
		assert.Equal(t, []int64{9001}, postIDs)
		assert.Greater(t, deleted, int64(0))
	})
}
