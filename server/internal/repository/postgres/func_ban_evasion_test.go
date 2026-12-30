package postgres

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncCheckSignupBans(t *testing.T) {
	ctx := context.Background()

	t.Run("handles_uninitialized_db", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		_, _, err := FuncCheckSignupBans(ctx, "ehash", "phash", "dhash", "firebase_installation_id", 1000)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("returns_false_for_all_empty", func(t *testing.T) {
		test.SetupMockDB(t, nil, nil)
		idBanned, devBanned, err := FuncCheckSignupBans(ctx, "", "", "", "firebase_installation_id", 1000)
		require.NoError(t, err)
		assert.False(t, idBanned)
		assert.False(t, devBanned)
	})

	t.Run("combined_single_query_checks_identity_and_device", func(t *testing.T) {
		callCount := 0
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			callCount++
			assert.Contains(t, query, "moderation.func_is_identity_banned")
			assert.Contains(t, query, "moderation.func_is_device_banned")
			require.Len(t, args, 5)
			assert.Equal(t, "email-h", args[0].Value)
			assert.Equal(t, "phone-h", args[1].Value)
			assert.Equal(t, int64(5000), args[2].Value)
			assert.Equal(t, "dev-h", args[3].Value)
			assert.Equal(t, "firebase_installation_id", args[4].Value)
			return test.NewMockRows(
				[]string{"func_is_identity_banned", "func_is_device_banned"},
				[][]driver.Value{{false, true}},
			), nil
		}, nil)

		idBanned, devBanned, err := FuncCheckSignupBans(ctx, "email-h", "phone-h", "dev-h", "firebase_installation_id", 5000)
		require.NoError(t, err)
		assert.False(t, idBanned)
		assert.True(t, devBanned)
		assert.Equal(t, 1, callCount)
	})

	t.Run("handles_query_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("db error")
		}, nil)

		_, _, err := FuncCheckSignupBans(ctx, "email-h", "phone-h", "dev-h", "firebase_installation_id", 5000)
		test.AssertDatabaseError_Postgres(t, err)
	})
}

func TestFuncIsIdentityBanned(t *testing.T) {
	ctx := context.Background()

	t.Run("handles_uninitialized_db", func(t *testing.T) {
		orig := infradb.PostgresDB
		infradb.PostgresDB = nil
		defer func() { infradb.PostgresDB = orig }()

		_, err := FuncIsIdentityBanned(ctx, "ehash", "", 1000)
		test.AssertDatabaseError_Postgres(t, err)
	})

	t.Run("returns_false_for_empty_hashes", func(t *testing.T) {
		test.SetupMockDB(t, nil, nil)
		banned, err := FuncIsIdentityBanned(ctx, "  ", "", 1000)
		require.NoError(t, err)
		assert.False(t, banned)
	})

	t.Run("returns_true_when_banned", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "moderation.func_is_identity_banned")
			require.Len(t, args, 3)
			assert.Equal(t, "email-h", args[0].Value)
			assert.Equal(t, "phone-h", args[1].Value)
			assert.Equal(t, int64(5000), args[2].Value)
			return test.NewMockRows([]string{"func_is_identity_banned"}, [][]driver.Value{{true}}), nil
		}, nil)

		banned, err := FuncIsIdentityBanned(ctx, "email-h", "phone-h", 5000)
		require.NoError(t, err)
		assert.True(t, banned)
	})

	t.Run("handles_query_error", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("db error")
		}, nil)

		_, err := FuncIsIdentityBanned(ctx, "email-h", "", 5000)
		test.AssertDatabaseError_Postgres(t, err)
	})
}

func TestFuncBannedDevices(t *testing.T) {
	ctx := context.Background()

	t.Run("register_device_success", func(t *testing.T) {
		test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
			assert.Contains(t, query, "moderation.func_register_banned_device")
			require.Len(t, args, 5)
			assert.Equal(t, "dev-hash", args[0].Value)
			assert.Equal(t, "firebase_installation_id", args[1].Value)
			assert.Equal(t, int64(42), args[2].Value)
			assert.Equal(t, "hard ban", args[3].Value)
			assert.Equal(t, int64(999999), args[4].Value)
			return driver.RowsAffected(1), nil
		})

		err := FuncRegisterBannedDevice(ctx, "dev-hash", "firebase_installation_id", 42, "hard ban", 999999)
		require.NoError(t, err)
	})

	t.Run("is_device_banned_true", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "moderation.func_is_device_banned")
			return test.NewMockRows([]string{"func_is_device_banned"}, [][]driver.Value{{true}}), nil
		}, nil)

		banned, err := FuncIsDeviceBanned(ctx, "dev-hash", "firebase_installation_id", 1000)
		require.NoError(t, err)
		assert.True(t, banned)
	})

	t.Run("purge_expired_banned_devices", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "moderation.func_purge_expired_banned_devices")
			return test.NewMockRows(
				[]string{"device_hash", "device_type"},
				[][]driver.Value{{"h1", "firebase_installation_id"}, {"h2", "hardware_id_hash"}},
			), nil
		}, nil)

		refs, err := FuncPurgeExpiredBannedDevices(ctx, 10000, 100)
		require.NoError(t, err)
		require.Len(t, refs, 2)
		assert.Equal(t, "h1", refs[0].DeviceHash)
		assert.Equal(t, "hardware_id_hash", refs[1].DeviceType)
	})
}

func TestFuncBannedCertifications(t *testing.T) {
	ctx := context.Background()

	t.Run("register_certification_success", func(t *testing.T) {
		test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
			assert.Contains(t, query, "moderation.func_register_banned_certification")
			require.Len(t, args, 5)
			assert.Equal(t, "cert-hash", args[0].Value)
			assert.Equal(t, int64(42), args[1].Value)
			assert.Equal(t, "federation_francaise", args[2].Value)
			return driver.RowsAffected(1), nil
		})

		err := FuncRegisterBannedCertification(ctx, "cert-hash", 42, "federation_francaise", "hard ban", 999999)
		require.NoError(t, err)
	})

	t.Run("is_certification_banned_true", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "moderation.func_is_certification_banned")
			return test.NewMockRows([]string{"func_is_certification_banned"}, [][]driver.Value{{true}}), nil
		}, nil)

		banned, err := FuncIsCertificationBanned(ctx, "cert-hash", 1000)
		require.NoError(t, err)
		assert.True(t, banned)
	})

	t.Run("purge_expired_banned_certifications", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "moderation.func_purge_expired_banned_certifications")
			return test.NewMockRows([]string{"cert_hash"}, [][]driver.Value{{"ch-1"}}), nil
		}, nil)

		hashes, err := FuncPurgeExpiredBannedCertifications(ctx, 10000, 100)
		require.NoError(t, err)
		assert.Equal(t, []string{"ch-1"}, hashes)
	})
}

func TestFuncListBannedUserMediaPDQ(t *testing.T) {
	ctx := context.Background()
	pdq := make([]byte, 32)
	pdq[0] = 0xAA

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		assert.Contains(t, query, "content.func_list_banned_user_media_pdq")
		return test.NewMockRows(
			[]string{"blob_id", "owner_id", "sha256", "pdq_hash"},
			[][]driver.Value{{int64(101), int64(7001), "0123456789abcdef", pdq}},
		), nil
	}, nil)

	items, err := FuncListBannedUserMediaPDQ(ctx, 0, 50)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, int64(101), items[0].BlobID)
	assert.Equal(t, int64(7001), items[0].OwnerID)
	assert.Equal(t, pdq, items[0].PDQHash)
}
