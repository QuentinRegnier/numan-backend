package gdpr_service_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/gdpr_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecuteAccountErasureSaga_FullEndToEndAndZeroS3ListCalls(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	pools := test.SetupTestMinioPools(t)

	origSweep := variables.S3EnablePrefixSweepOnAccountDelete
	variables.S3EnablePrefixSweepOnAccountDelete = false
	t.Cleanup(func() { variables.S3EnablePrefixSweepOnAccountDelete = origSweep })

	// Seed user legacy media + shared deduplicated blob on minio-hot and user profile in Redis L1
	pools.Hot.SeedObject(variables.DefaultPrivateBucketName, "users/42/photo1.avif", []byte("img-bytes"))
	pools.Hot.SeedObject(variables.DefaultPrivateBucketName, "blobs/v1/aa/bb/shared.avif", []byte("shared-blob-bytes"))
	require.NoError(t, repoRedis.Users.SetPrimitive(ctx, int64(42), "alice-cached"))

	var statesSeen []string
	var capturedAccountMetaEnc []byte
	var capturedAccExpires, capturedCivilExpires int64
	mediaListedOnce := false

	test.SetupMockDB(t,
		func(query string, args []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "auth.func_load_user"):
				return mockUserRows(42, "alice", "alice@numan.test", "pw"), nil
			case strings.Contains(query, "SELECT m.id, COALESCE(m.blob_id"):
				if !mediaListedOnce {
					mediaListedOnce = true
					return test.NewMockRows([]string{"id", "blob_id", "storage_path"}, [][]driver.Value{
						{int64(501), int64(0), "users/42/photo1.avif"},
						{int64(502), int64(9001), "blobs/v1/aa/bb/shared.avif"},
					}), nil
				}
				return test.NewMockRows([]string{"id", "blob_id", "storage_path"}, nil), nil
			case strings.Contains(query, "SELECT id, target_type, target_id"):
				return test.NewMockRows(
					[]string{"id", "target_type", "target_id", "post_id", "reason", "case_ref", "created_by", "snapshot_json", "vault_media_paths", "expires_at", "released_at", "created_at"},
					nil,
				), nil
			case strings.Contains(query, "SELECT conversation_id FROM messaging.members"):
				return test.NewMockRows([]string{"conversation_id"}, [][]driver.Value{{int64(700)}}), nil
			case strings.Contains(query, "SELECT id FROM content.posts"):
				return test.NewMockRows([]string{"id"}, [][]driver.Value{{int64(900)}}), nil
			}
			return test.NewMockRows(nil, nil), nil
		},
		func(query string, args []driver.NamedValue) (driver.Result, error) {
			if strings.Contains(query, "INSERT INTO compliance.lcen_identity_vault") && len(args) >= 8 {
				if b, ok := args[3].Value.([]byte); ok {
					capturedAccountMetaEnc = append([]byte(nil), b...)
				}
				if v, ok := args[6].Value.(int64); ok {
					capturedAccExpires = v
				}
				if v, ok := args[7].Value.(int64); ok {
					capturedCivilExpires = v
				}
			}
			if strings.Contains(query, "UPDATE compliance.erasure_requests") && len(args) >= 2 {
				if st, ok := args[1].Value.(string); ok {
					statesSeen = append(statesSeen, st)
				}
			}
			return driver.RowsAffected(1), nil
		},
	)

	req := compliance_models.ErasureRequestRecord{
		ID:           99001,
		UserID:       42,
		EmailSHA256:  strings.Repeat("f", 64),
		RequestType:  compliance_models.ErasureTypeUserSelf,
		State:        compliance_models.ErasureStateGracePeriod,
		GraceUntilMs: domain.NowMillis() - 1000,
		RequestedBy:  42,
		CreatedAt:    domain.NowMillis() - 5000,
		UpdatedAt:    domain.NowMillis() - 5000,
	}

	finalReq, err := gdpr_service.ExecuteAccountErasureSaga(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, compliance_models.ErasureStateCompleted, finalReq.State)
	assert.Greater(t, finalReq.CompletedAt, int64(0))
	assert.Equal(t, []string{
		compliance_models.ErasureStateVaulted,
		compliance_models.ErasureStatePurgingMedia,
		compliance_models.ErasureStatePurgingMessaging,
		compliance_models.ErasureStatePurgingL3,
		compliance_models.ErasureStatePurgingL2,
		compliance_models.ErasureStatePurgingL1,
		compliance_models.ErasureStateCompleted,
	}, statesSeen)

	// Verify PII email and username were scrubbed from final report_json before sealing COMPLETED
	var finalProg gdpr_models.ErasureSagaProgress
	require.NoError(t, json.Unmarshal(finalReq.ReportJSON, &finalProg))
	assert.Empty(t, finalProg.Email, "PII email must be cleared from report_json upon COMPLETED")
	assert.Empty(t, finalProg.Username, "PII username must be cleared from report_json upon COMPLETED")
	assert.NotContains(t, string(finalReq.ReportJSON), "alice")
	assert.NotContains(t, string(finalReq.ReportJSON), "alice@numan.test")
	assert.Equal(t, int64(1), finalProg.MediaPurged)

	// Verify LCEN vault compliance (Décret n° 2021-1362): 1-year civil retention + PasswordHash sealed in AccountMetaVaultPayload
	assert.Equal(t, 365*24*time.Hour, variables.LCENCivilIdentityRetention)
	assert.Equal(t, capturedAccExpires, capturedCivilExpires, "civil_expires_at must equal account_expires_at (1 year)")
	require.NotEmpty(t, capturedAccountMetaEnc)
	vc, errCrypto := compliance_service.LoadVaultCryptoFromEnv(ctx)
	require.NoError(t, errCrypto)
	var decryptedMeta compliance_models.AccountMetaVaultPayload
	require.NoError(t, vc.DecryptJSON(capturedAccountMetaEnc, &decryptedMeta))
	assert.Equal(t, "pw", decryptedMeta.PasswordHash, "AccountMetaVaultPayload must include PasswordHash")

	// Verify physical deletion on MinIO hot for legacy media ONLY, shared blob preserved for 2-phase blob GC,
	// + STRICT ZERO ListObjects calls (Scaleway S3 cost rule)
	assert.False(t, pools.Hot.HasObject(variables.DefaultPrivateBucketName, "users/42/photo1.avif"))
	assert.True(t, pools.Hot.HasObject(variables.DefaultPrivateBucketName, "blobs/v1/aa/bb/shared.avif"), "shared deduplicated blob must NOT be deleted directly during GDPR account erasure")
	assert.Equal(t, int64(0), pools.Hot.ListCalls.Load(), "S3EnablePrefixSweepOnAccountDelete=false must issue ZERO ListObjects calls")
	assert.Equal(t, int64(0), pools.LegalVault.ListCalls.Load())

	// Verify L1 cache was purged
	_, errGet := repoRedis.Users.GetBytes(ctx, int64(42))
	assert.Error(t, errGet)
}

func TestExecuteAccountErasureSaga_CrashAndResumeIdempotency(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	_ = test.SetupTestMinioPools(t)

	// Run 1: Fail during PURGING_MESSAGING
	failMessaging := true
	test.SetupMockDB(t,
		func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "SELECT conversation_id FROM messaging.members") {
				if failMessaging {
					return nil, errors.New("simulated pod crash during messaging purge")
				}
				return test.NewMockRows([]string{"conversation_id"}, nil), nil
			}
			return test.NewMockRows(nil, nil), nil
		},
		func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		},
	)

	req := compliance_models.ErasureRequestRecord{
		ID:           99002,
		UserID:       88,
		EmailSHA256:  strings.Repeat("a", 64),
		State:        compliance_models.ErasureStatePurgingMessaging,
		GraceUntilMs: domain.NowMillis() - 1000,
	}

	pausedReq, err := gdpr_service.ExecuteAccountErasureSaga(ctx, req)
	require.Error(t, err)
	assert.Equal(t, compliance_models.ErasureStatePurgingMessaging, pausedReq.State)
	assert.NotEmpty(t, pausedReq.LastError)

	// Run 2: Transient error cleared -> resumes directly from PURGING_MESSAGING and reaches COMPLETED
	failMessaging = false
	finalReq, err := gdpr_service.ExecuteAccountErasureSaga(ctx, pausedReq)
	require.NoError(t, err)
	assert.Equal(t, compliance_models.ErasureStateCompleted, finalReq.State)

	// Run 3: Calling Saga again on COMPLETED record is a pure no-op
	noopReq, err := gdpr_service.ExecuteAccountErasureSaga(ctx, finalReq)
	require.NoError(t, err)
	assert.Equal(t, compliance_models.ErasureStateCompleted, noopReq.State)
}
