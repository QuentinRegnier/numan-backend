package metrics

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
)

type visionJobMetricKey struct {
	job     string
	outcome string
}

type visionMetricsState struct {
	mu       sync.RWMutex
	hasDebt  bool
	debt     vision_models.VisionIndexingDebtSnapshot
	counters map[visionJobMetricKey]*atomic.Uint64
}

func newVisionMetricsState() *visionMetricsState {
	return &visionMetricsState{
		counters: make(map[visionJobMetricKey]*atomic.Uint64),
	}
}

// UpdateVisionIndexingDebt met à jour les gauges de dette d'indexation visuelle (sha256, pdq, orb) en volume et âge.
func (r *Registry) UpdateVisionIndexingDebt(snap vision_models.VisionIndexingDebtSnapshot) {
	r.vision.mu.Lock()
	r.vision.debt = snap
	r.vision.hasDebt = true
	r.vision.mu.Unlock()
}

// VisionIndexingDebtSnapshot retourne une copie du dernier snapshot de dette
// d'indexation visuelle, ou nil si non observé.
func (r *Registry) VisionIndexingDebtSnapshot() *vision_models.VisionIndexingDebtSnapshot {
	r.vision.mu.RLock()
	defer r.vision.mu.RUnlock()
	if !r.vision.hasDebt {
		return nil
	}
	cp := r.vision.debt
	return &cp
}

// RecordVisionJobItems incrémente le compteur d'éléments traités par les jobs vision
// (compute_sha256, compute_pdq, extract_orb, verify_blob_integrity, etc.).
func (r *Registry) RecordVisionJobItems(job, outcome string, n uint64) {
	if n == 0 || job == "" || outcome == "" {
		return
	}
	key := visionJobMetricKey{job: job, outcome: outcome}
	r.vision.mu.RLock()
	c, ok := r.vision.counters[key]
	r.vision.mu.RUnlock()
	if ok {
		c.Add(n)
		return
	}
	r.vision.mu.Lock()
	if c, ok = r.vision.counters[key]; !ok {
		c = &atomic.Uint64{}
		r.vision.counters[key] = c
	}
	r.vision.mu.Unlock()
	c.Add(n)
}

func (r *Registry) renderVisionMetrics(b *strings.Builder) {
	r.vision.mu.RLock()
	hasDebt := r.vision.hasDebt
	debt := r.vision.debt
	type jobCount struct {
		key visionJobMetricKey
		val uint64
	}
	counts := make([]jobCount, 0, len(r.vision.counters))
	for k, c := range r.vision.counters {
		counts = append(counts, jobCount{key: k, val: c.Load()})
	}
	r.vision.mu.RUnlock()

	if hasDebt {
		b.WriteString("# HELP numan_vision_indexing_backlog_tasks Pending visual indexing tasks by family.\n")
		b.WriteString("# TYPE numan_vision_indexing_backlog_tasks gauge\n")
		_, _ = fmt.Fprintf(b, "numan_vision_indexing_backlog_tasks{family=\"sha256\"} %d\n", debt.SHA256.BacklogCount)
		_, _ = fmt.Fprintf(b, "numan_vision_indexing_backlog_tasks{family=\"pdq\"} %d\n", debt.PDQ.BacklogCount)
		_, _ = fmt.Fprintf(b, "numan_vision_indexing_backlog_tasks{family=\"orb\"} %d\n", debt.ORB.BacklogCount)

		b.WriteString(
			"# HELP numan_vision_indexing_backlog_oldest_age_seconds " +
				"Age in seconds of the oldest pending visual indexing task by family.\n",
		)
		b.WriteString("# TYPE numan_vision_indexing_backlog_oldest_age_seconds gauge\n")
		_, _ = fmt.Fprintf(
			b,
			"numan_vision_indexing_backlog_oldest_age_seconds{family=\"sha256\"} %.3f\n",
			float64(debt.SHA256.OldestAgeMs)/1000.0,
		)
		_, _ = fmt.Fprintf(
			b,
			"numan_vision_indexing_backlog_oldest_age_seconds{family=\"pdq\"} %.3f\n",
			float64(debt.PDQ.OldestAgeMs)/1000.0,
		)
		_, _ = fmt.Fprintf(
			b,
			"numan_vision_indexing_backlog_oldest_age_seconds{family=\"orb\"} %.3f\n",
			float64(debt.ORB.OldestAgeMs)/1000.0,
		)

		b.WriteString(
			"# HELP numan_vision_indexing_quarantined_blobs " +
				"Number of blobs quarantined after repeated visual indexing failures.\n",
		)
		b.WriteString("# TYPE numan_vision_indexing_quarantined_blobs gauge\n")
		_, _ = fmt.Fprintf(b, "numan_vision_indexing_quarantined_blobs %d\n", debt.QuarantinedCount)

		b.WriteString(
			"# HELP numan_vision_indexing_indexed_blobs " +
				"Number of indexed physical blobs by fingerprint family.\n",
		)
		b.WriteString("# TYPE numan_vision_indexing_indexed_blobs gauge\n")
		_, _ = fmt.Fprintf(b, "numan_vision_indexing_indexed_blobs{family=\"pdq\"} %d\n", debt.IndexedPDQCount)
		_, _ = fmt.Fprintf(b, "numan_vision_indexing_indexed_blobs{family=\"orb\"} %d\n", debt.IndexedORBCount)
	}

	if len(counts) > 0 {
		b.WriteString(
			"# HELP numan_vision_jobs_processed_total " +
				"Total items processed by vision indexing and integrity jobs.\n",
		)
		b.WriteString("# TYPE numan_vision_jobs_processed_total counter\n")
		for _, item := range counts {
			_, _ = fmt.Fprintf(
				b,
				"numan_vision_jobs_processed_total{job=%q,outcome=%q} %d\n",
				item.key.job,
				item.key.outcome,
				item.val,
			)
		}
	}
}
