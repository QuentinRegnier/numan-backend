package scheduler_service_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegisterAllDefaultJobsCatalog(t *testing.T) {
	_ = test.SetupTestRedis(t)
	eng := scheduler_service.NewEngine("dc-eu-1", scheduler_service.DefaultRegimeConfig(), nil)
	scheduler_service.RegisterAllDefaultJobs(eng)

	ov := eng.StatusSnapshot(context.Background())
	// 8 hygiène + 5 BDD/stockage + 5 algo/cache (incl. redis_orphan_cleanup) + 7 crons migrés + 4 conformité + 11 billing + 5 vision = 45 jobs individuels
	require.Len(t, ov.Jobs, 45)

	names := make(map[string]bool, len(ov.Jobs))
	for _, j := range ov.Jobs {
		names[j.Name] = true
		assert.NoError(t, j.Validate())
	}
	assert.True(t, names["pg_expired_sessions_purge"])
	assert.True(t, names["redis_sync_ledger_prune"])
	assert.True(t, names["pg_vacuum_analyze_hot_tables"])
	assert.True(t, names["storage_aborted_multipart_cleanup"])
	assert.True(t, names["most_cache_surgical_purify"])
	assert.True(t, names["object_pool_morning_prewarm"])
	assert.True(t, names["algo_time_decay_deep"])
	assert.True(t, names["redis_orphan_cleanup"])
	assert.True(t, names["compliance_lcen_partitions_maintenance"])
	assert.True(t, names["compliance_vault_expiration_purge"])
	assert.True(t, names["compliance_orphan_conversations_purge"])
	assert.True(t, names["gdpr_account_erasure_saga"])
	assert.True(t, names["billing_reconcile_pending_settlements"])
	assert.True(t, names["billing_reconcile_pending_mandates"])
	assert.True(t, names["billing_reconcile_pending_refunds"])
	assert.True(t, names["billing_grace_period_and_retries"])
	assert.True(t, names["billing_subscription_expiration"])
	assert.True(t, names["billing_loi_chatel_annual_reminders"])
	assert.True(t, names["billing_sepa_prenotifications"])
	assert.True(t, names["billing_archive_retry_pdfs"])
	assert.True(t, names["billing_reconcile_price_cache_outbox"])
	assert.True(t, names["media.compute_sha256"])
	assert.True(t, names["media.compute_pdq"])
	assert.True(t, names["media.extract_orb"])
	assert.True(t, names["media.rebuild_visual_index"])
	assert.True(t, names["media.verify_blob_integrity"])
}
