package metrics

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestComplianceMetrics_RenderPrometheus(t *testing.T) {
	reg := NewRegistry()

	reg.RecordHardDelete("post", "l3", "ok", 5)
	reg.RecordHardDelete("media", "s3", "error", 1)
	reg.RecordS3PurgeFailure("hot", 2)
	reg.RecordS3PurgeFailure("legal_vault", 1)
	reg.RecordErasureSagaRun("COMPLETED", "ok")
	reg.RecordErasureSagaRun("PURGING_MEDIA", "error")
	reg.RecordErasureSagaDuration(0.35)
	reg.RecordErasureSagaDuration(12.5)
	reg.RecordLCENLogIngested("CREATE", 10)
	reg.RecordComplianceVaultExpiration("lcen_identity_vault", 3)
	reg.AddActiveLegalHolds(2)
	reg.AddActiveLegalHolds(-1)

	out := reg.Render(context.Background())

	assert.Contains(t, out, `numan_hard_delete_total{entity="post",layer="l3",status="ok"} 5`)
	assert.Contains(t, out, `numan_hard_delete_total{entity="media",layer="s3",status="error"} 1`)
	assert.Contains(t, out, `numan_s3_purge_failures_total{pool="hot"} 2`)
	assert.Contains(t, out, `numan_s3_purge_failures_total{pool="legal_vault"} 1`)
	assert.Contains(t, out, `numan_erasure_saga_runs_total{stage="COMPLETED",status="ok"} 1`)
	assert.Contains(t, out, `numan_erasure_saga_runs_total{stage="PURGING_MEDIA",status="error"} 1`)
	assert.Contains(t, out, `numan_erasure_saga_duration_seconds_bucket{le="0.5"} 1`)
	assert.Contains(t, out, `numan_erasure_saga_duration_seconds_bucket{le="15"} 2`)
	assert.Contains(t, out, `numan_erasure_saga_duration_seconds_count 2`)
	assert.Contains(t, out, `numan_lcen_logs_ingested_total{action="CREATE"} 10`)
	assert.Contains(t, out, `numan_compliance_vault_expirations_total{vault_table="lcen_identity_vault"} 3`)
	assert.Contains(t, out, "numan_legal_holds_active 1\n")

	// Clamping negative gauge to 0
	reg.AddActiveLegalHolds(-99)
	out2 := reg.Render(context.Background())
	assert.Contains(t, out2, "numan_legal_holds_active 0\n")
}
