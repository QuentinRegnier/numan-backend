package variables

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetentionVariables_DefaultsAndRegistryRegistration(t *testing.T) {
	resetAllVariablesForTest(t)
	defer resetAllVariablesForTest(t)

	_, snap, _ := GetSnapshot()

	expectedVars := []string{
		"PostSoftDeleteRetention",
		"CommentSoftDeleteRetention",
		"MessageSoftDeleteRetention",
		"POISoftDeleteRetention",
		"POIReviewSoftDeleteRetention",
		"ArticleSoftDeleteRetention",
		"MediaSoftDeleteRetention",
		"MediaRejectedRetention",
		"MediaPendingUploadRetention",
		"ArticlePendingMediaRetention",
		"AbortedMultipartRetention",
		"ExpiredSessionRetention",
		"SyncLedgerRetention",
		"OrphanConversationRetention",
		"AccountDeletionGracePeriod",
		"AccountErasureBatchSize",
		"DMPrivateMediaPurgeOnAccountDelete",
		"S3EnablePrefixSweepOnAccountDelete",
		"LCENActivityLogRetention",
		"LCENAccountMetaRetention",
		"LCENCivilIdentityRetention",
		"DSAModerationActiveRetention",
		"ModerationProbativeArchiveRetention",
		"IllicitContentVaultRetention",
		"VaultAccessAuditRetention",
		"SteganoBanRetention",
		"MediaHardDeleteLeaseDuration",
		"MediaHardDeleteBatchSize",
		"MediaBlobGracePeriod",
		"MediaBlobHardDeleteLeaseDuration",
		"MediaBlobHardDeleteBatchSize",
	}

	for _, name := range expectedVars {
		entry, ok := snap[name]
		require.True(t, ok, "retention variable %s must be registered in dynamic registry", name)
		assert.Equal(t, "retention", entry.Category, "variable %s must belong to category 'retention'", name)
	}

	// Verify legal/product defaults
	assert.Equal(t, 30*24*time.Hour, PostSoftDeleteRetention)
	assert.Equal(t, 48*time.Hour, MediaSoftDeleteRetention)
	assert.Equal(t, time.Duration(0), MediaRejectedRetention)
	assert.Equal(t, 6*time.Hour, MediaPendingUploadRetention)
	assert.Equal(t, 24*time.Hour, ArticlePendingMediaRetention)
	assert.Equal(t, 14*24*time.Hour, AccountDeletionGracePeriod)
	assert.Equal(t, 500, AccountErasureBatchSize)
	assert.True(t, DMPrivateMediaPurgeOnAccountDelete)
	assert.False(t, S3EnablePrefixSweepOnAccountDelete, "must default to false to avoid paid Scaleway S3 ListObjects calls")
	assert.Equal(t, 365*24*time.Hour, LCENActivityLogRetention)
	assert.Equal(t, 365*24*time.Hour, LCENAccountMetaRetention)
	assert.Equal(t, 5*365*24*time.Hour, LCENCivilIdentityRetention)
	assert.Equal(t, 180*24*time.Hour, DSAModerationActiveRetention)
	assert.Equal(t, 3*365*24*time.Hour, ModerationProbativeArchiveRetention)
	assert.Equal(t, 180*24*time.Hour, IllicitContentVaultRetention)
	assert.Equal(t, 365*24*time.Hour, VaultAccessAuditRetention)
	assert.Equal(t, 3*365*24*time.Hour, SteganoBanRetention)
	assert.Equal(t, 15*time.Minute, MediaHardDeleteLeaseDuration)
	assert.Equal(t, 200, MediaHardDeleteBatchSize)
	assert.Equal(t, 24*time.Hour, MediaBlobGracePeriod)
	assert.Equal(t, 15*time.Minute, MediaBlobHardDeleteLeaseDuration)
	assert.Equal(t, 200, MediaBlobHardDeleteBatchSize)
}

func TestRetentionVariables_ZeroDurationImmediatePurgeAndHotReload(t *testing.T) {
	resetAllVariablesForTest(t)
	defer resetAllVariablesForTest(t)

	// Setting duration to "0s" and raw JSON 0 must succeed for nonNegativeDuration variables
	prepared, err := ValidateAndPreparePatch(map[string]json.RawMessage{
		"PostSoftDeleteRetention":            json.RawMessage(`"0s"`),
		"MEDIA_SOFT_DELETE_RETENTION":        json.RawMessage(`0`),
		"AccountDeletionGracePeriod":         json.RawMessage(`"0s"`),
		"SteganoBanRetention":                json.RawMessage(`"0s"`),
		"DMPrivateMediaPurgeOnAccountDelete": json.RawMessage(`false`),
		"S3EnablePrefixSweepOnAccountDelete": json.RawMessage(`true`),
	})
	require.NoError(t, err)
	ApplyPreparedPatchInMemory(prepared, 42)

	assert.Equal(t, time.Duration(0), PostSoftDeleteRetention)
	assert.Equal(t, time.Duration(0), MediaSoftDeleteRetention)
	assert.Equal(t, time.Duration(0), AccountDeletionGracePeriod)
	assert.Equal(t, time.Duration(0), SteganoBanRetention)
	assert.False(t, DMPrivateMediaPurgeOnAccountDelete)
	assert.True(t, S3EnablePrefixSweepOnAccountDelete)

	// ApplyRemoteState round-trip with "0s"
	err = ApplyRemoteState(map[string]string{
		"PostSoftDeleteRetention":    `"0s"`,
		"CommentSoftDeleteRetention": `"12h"`,
	}, 43)
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), PostSoftDeleteRetention)
	assert.Equal(t, 12*time.Hour, CommentSoftDeleteRetention)

	// Negative durations must be rejected
	_, errNeg := ValidateAndPreparePatch(map[string]json.RawMessage{
		"PostSoftDeleteRetention": json.RawMessage(`"-1s"`),
	})
	assert.Error(t, errNeg)

	// Lease duration must remain strictly positive (> 0)
	_, errZeroLease := ValidateAndPreparePatch(map[string]json.RawMessage{
		"MediaHardDeleteLeaseDuration": json.RawMessage(`"0s"`),
	})
	assert.Error(t, errZeroLease)

	// CutoffMillis helper returns nowMs when retention == 0 (immediate purge)
	nowMs := int64(1700000000000)
	assert.Equal(t, nowMs, CutoffMillis(nowMs, 0))
	assert.Equal(t, nowMs-3600000, CutoffMillis(nowMs, time.Hour))
}
