package metrics_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVisionMetrics_DebtAndJobCounters(t *testing.T) {
	reg := metrics.NewRegistry()
	assert.Nil(t, reg.VisionIndexingDebtSnapshot())

	reg.UpdateVisionIndexingDebt(vision_models.VisionIndexingDebtSnapshot{
		SHA256:           vision_models.VisionFamilyDebt{BacklogCount: 15, OldestAgeMs: 172800000},
		PDQ:              vision_models.VisionFamilyDebt{BacklogCount: 42, OldestAgeMs: 3600000},
		ORB:              vision_models.VisionFamilyDebt{BacklogCount: 120, OldestAgeMs: 259200000},
		QuarantinedCount: 3,
		IndexedPDQCount:  800,
		IndexedORBCount:  150,
		ObservedAtMs:     1700000000000,
	})
	reg.RecordVisionJobItems("compute_pdq", "ok", 10)
	reg.RecordVisionJobItems("compute_pdq", "quarantined", 1)

	snap := reg.VisionIndexingDebtSnapshot()
	require.NotNil(t, snap)
	assert.Equal(t, int64(42), snap.PDQ.BacklogCount)
	assert.Equal(t, int64(3), snap.QuarantinedCount)

	out := reg.Render(context.Background())
	assert.Contains(t, out, `numan_vision_indexing_backlog_tasks{family="sha256"} 15`)
	assert.Contains(t, out, `numan_vision_indexing_backlog_tasks{family="pdq"} 42`)
	assert.Contains(t, out, `numan_vision_indexing_backlog_tasks{family="orb"} 120`)
	assert.Contains(t, out, `numan_vision_indexing_backlog_oldest_age_seconds{family="sha256"} 172800.000`)
	assert.Contains(t, out, `numan_vision_indexing_quarantined_blobs 3`)
	assert.Contains(t, out, `numan_vision_indexing_indexed_blobs{family="pdq"} 800`)
	assert.Contains(t, out, `numan_vision_jobs_processed_total{job="compute_pdq",outcome="ok"} 10`)
	assert.Contains(t, out, `numan_vision_jobs_processed_total{job="compute_pdq",outcome="quarantined"} 1`)
}
