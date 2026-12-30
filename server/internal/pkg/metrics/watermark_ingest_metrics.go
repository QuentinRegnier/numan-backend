package metrics

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type watermarkIngestReqKey struct {
	path   string
	status string
}

type watermarkIngestMetricsState struct {
	mu               sync.RWMutex
	requests         map[watermarkIngestReqKey]uint64
	authRejects      map[string]uint64
	leasesAllocated  uint64
	leaseCacheHits   uint64
	resolveCreated   uint64
	resolveExisting  uint64
	renderEnqueued   uint64
	renderDuplicates uint64
}

func newWatermarkIngestMetricsState() *watermarkIngestMetricsState {
	return &watermarkIngestMetricsState{
		requests:    make(map[watermarkIngestReqKey]uint64),
		authRejects: make(map[string]uint64),
	}
}

// RecordWatermarkIngestRequest increments the worker-ingest HTTP counter for (path, statusCode).
func (r *Registry) RecordWatermarkIngestRequest(path string, statusCode int) {
	if r == nil || r.watermarkIngest == nil {
		return
	}
	if path == "" {
		path = "unknown"
	}
	key := watermarkIngestReqKey{path: path, status: strconv.Itoa(statusCode)}
	r.watermarkIngest.mu.Lock()
	r.watermarkIngest.requests[key]++
	r.watermarkIngest.mu.Unlock()
}

// RecordWatermarkIngestAuthReject increments the worker-ingest auth/replay/locality rejection counter.
func (r *Registry) RecordWatermarkIngestAuthReject(reason string) {
	if r == nil || r.watermarkIngest == nil {
		return
	}
	if reason == "" {
		reason = "unknown"
	}
	r.watermarkIngest.mu.Lock()
	r.watermarkIngest.authRejects[reason]++
	r.watermarkIngest.mu.Unlock()
}

// RecordWatermarkLeaseAllocated increments either durable lease allocations or idempotent cache hits.
func (r *Registry) RecordWatermarkLeaseAllocated(fromCache bool) {
	if r == nil || r.watermarkIngest == nil {
		return
	}
	r.watermarkIngest.mu.Lock()
	if fromCache {
		r.watermarkIngest.leaseCacheHits++
	} else {
		r.watermarkIngest.leasesAllocated++
	}
	r.watermarkIngest.mu.Unlock()
}

// RecordWatermarkResolve increments canonical watermark resolution outcomes (created_new vs existing).
func (r *Registry) RecordWatermarkResolve(createdNew bool) {
	if r == nil || r.watermarkIngest == nil {
		return
	}
	r.watermarkIngest.mu.Lock()
	if createdNew {
		r.watermarkIngest.resolveCreated++
	} else {
		r.watermarkIngest.resolveExisting++
	}
	r.watermarkIngest.mu.Unlock()
}

// RecordWatermarkRenderEvent increments post-render telemetry ingestion outcomes.
func (r *Registry) RecordWatermarkRenderEvent(duplicate bool) {
	if r == nil || r.watermarkIngest == nil {
		return
	}
	r.watermarkIngest.mu.Lock()
	if duplicate {
		r.watermarkIngest.renderDuplicates++
	} else {
		r.watermarkIngest.renderEnqueued++
	}
	r.watermarkIngest.mu.Unlock()
}

func (r *Registry) renderWatermarkIngestMetrics(b *strings.Builder) {
	if r == nil || r.watermarkIngest == nil {
		return
	}
	r.watermarkIngest.mu.RLock()
	reqs := make([]watermarkIngestReqKey, 0, len(r.watermarkIngest.requests))
	reqVals := make(map[watermarkIngestReqKey]uint64, len(r.watermarkIngest.requests))
	for k, v := range r.watermarkIngest.requests {
		reqs = append(reqs, k)
		reqVals[k] = v
	}
	rejectReasons := make([]string, 0, len(r.watermarkIngest.authRejects))
	rejectVals := make(map[string]uint64, len(r.watermarkIngest.authRejects))
	for k, v := range r.watermarkIngest.authRejects {
		rejectReasons = append(rejectReasons, k)
		rejectVals[k] = v
	}
	leasesAllocated := r.watermarkIngest.leasesAllocated
	leaseCacheHits := r.watermarkIngest.leaseCacheHits
	resolveCreated := r.watermarkIngest.resolveCreated
	resolveExisting := r.watermarkIngest.resolveExisting
	renderEnqueued := r.watermarkIngest.renderEnqueued
	renderDuplicates := r.watermarkIngest.renderDuplicates
	r.watermarkIngest.mu.RUnlock()

	if len(reqs) > 0 {
		sort.Slice(reqs, func(i, j int) bool {
			if reqs[i].path != reqs[j].path {
				return reqs[i].path < reqs[j].path
			}
			return reqs[i].status < reqs[j].status
		})
		b.WriteString("# HELP numan_worker_ingest_requests_total Total internal worker-ingest HTTP requests.\n")
		b.WriteString("# TYPE numan_worker_ingest_requests_total counter\n")
		for _, k := range reqs {
			_, _ = fmt.Fprintf(b, "numan_worker_ingest_requests_total{path=%q,status=%q} %d\n", k.path, k.status, reqVals[k])
		}
	}

	if len(rejectReasons) > 0 {
		sort.Strings(rejectReasons)
		b.WriteString("# HELP numan_worker_ingest_auth_rejections_total Total worker-ingest auth, replay, or datacenter rejections.\n")
		b.WriteString("# TYPE numan_worker_ingest_auth_rejections_total counter\n")
		for _, reason := range rejectReasons {
			_, _ = fmt.Fprintf(b, "numan_worker_ingest_auth_rejections_total{reason=%q} %d\n", reason, rejectVals[reason])
		}
	}

	b.WriteString("# HELP numan_worker_ingest_leases_total Total 61-bit HiLo watermark leases handled.\n")
	b.WriteString("# TYPE numan_worker_ingest_leases_total counter\n")
	_, _ = fmt.Fprintf(b, "numan_worker_ingest_leases_total{outcome=\"allocated\"} %d\n", leasesAllocated)
	_, _ = fmt.Fprintf(b, "numan_worker_ingest_leases_total{outcome=\"idempotent_hit\"} %d\n", leaseCacheHits)

	b.WriteString("# HELP numan_worker_ingest_resolve_total Total canonical watermark resolutions handled.\n")
	b.WriteString("# TYPE numan_worker_ingest_resolve_total counter\n")
	_, _ = fmt.Fprintf(b, "numan_worker_ingest_resolve_total{outcome=\"created\"} %d\n", resolveCreated)
	_, _ = fmt.Fprintf(b, "numan_worker_ingest_resolve_total{outcome=\"existing\"} %d\n", resolveExisting)

	b.WriteString("# HELP numan_worker_ingest_render_events_total Total post-render telemetry events handled.\n")
	b.WriteString("# TYPE numan_worker_ingest_render_events_total counter\n")
	_, _ = fmt.Fprintf(b, "numan_worker_ingest_render_events_total{outcome=\"enqueued\"} %d\n", renderEnqueued)
	_, _ = fmt.Fprintf(b, "numan_worker_ingest_render_events_total{outcome=\"duplicate\"} %d\n", renderDuplicates)
}
