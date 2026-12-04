package metrics_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/stretchr/testify/assert"
)

func TestWatermarkIngestMetrics_Render(t *testing.T) {
	reg := metrics.NewRegistry()
	reg.RecordWatermarkIngestRequest("/internal/watermark/v1/resolve", 200)
	reg.RecordWatermarkIngestAuthReject("datacenter_mismatch")
	reg.RecordWatermarkLeaseAllocated(false)
	reg.RecordWatermarkLeaseAllocated(true)
	reg.RecordWatermarkResolve(true)
	reg.RecordWatermarkResolve(false)
	reg.RecordWatermarkRenderEvent(false)
	reg.RecordWatermarkRenderEvent(true)

	out := reg.Render(context.Background())
	assert.Contains(t, out, `numan_worker_ingest_requests_total{path="/internal/watermark/v1/resolve",status="200"} 1`)
	assert.Contains(t, out, `numan_worker_ingest_auth_rejections_total{reason="datacenter_mismatch"} 1`)
	assert.Contains(t, out, `numan_worker_ingest_leases_total{outcome="allocated"} 1`)
	assert.Contains(t, out, `numan_worker_ingest_leases_total{outcome="idempotent_hit"} 1`)
	assert.Contains(t, out, `numan_worker_ingest_resolve_total{outcome="created"} 1`)
	assert.Contains(t, out, `numan_worker_ingest_resolve_total{outcome="existing"} 1`)
	assert.Contains(t, out, `numan_worker_ingest_render_events_total{outcome="enqueued"} 1`)
	assert.Contains(t, out, `numan_worker_ingest_render_events_total{outcome="duplicate"} 1`)
}
