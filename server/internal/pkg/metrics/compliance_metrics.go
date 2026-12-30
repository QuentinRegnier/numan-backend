package metrics

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

var erasureSagaDurationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 15, 30, 60}

type hardDeleteKey struct {
	entity string
	layer  string
	status string
}

type erasureSagaKey struct {
	stage  string
	status string
}

type complianceMetricsState struct {
	mu               sync.RWMutex
	hardDeletes      map[hardDeleteKey]uint64
	s3PurgeFailures  map[string]uint64
	erasureSagaRuns  map[erasureSagaKey]uint64
	sagaBucketCounts []uint64
	sagaDurSum       float64
	sagaDurCount     uint64
	lcenLogsIngested map[string]uint64
	vaultExpirations map[string]uint64

	activeLegalHolds atomic.Int64
}

func newComplianceMetricsState() *complianceMetricsState {
	return &complianceMetricsState{
		hardDeletes:      make(map[hardDeleteKey]uint64),
		s3PurgeFailures:  make(map[string]uint64),
		erasureSagaRuns:  make(map[erasureSagaKey]uint64),
		sagaBucketCounts: make([]uint64, len(erasureSagaDurationBuckets)+1),
		lcenLogsIngested: make(map[string]uint64),
		vaultExpirations: make(map[string]uint64),
	}
}

// RecordHardDelete increments numan_hard_delete_total{entity, layer, status}.
func (r *Registry) RecordHardDelete(entity, layer, status string, delta uint64) {
	if r == nil || r.compliance == nil || delta == 0 {
		return
	}
	if entity == "" {
		entity = "unknown"
	}
	if layer == "" {
		layer = "unknown"
	}
	if status == "" {
		status = "ok"
	}
	k := hardDeleteKey{entity: entity, layer: layer, status: status}
	r.compliance.mu.Lock()
	r.compliance.hardDeletes[k] += delta
	r.compliance.mu.Unlock()
}

// RecordS3PurgeFailure increments numan_s3_purge_failures_total{pool}.
func (r *Registry) RecordS3PurgeFailure(pool string, delta uint64) {
	if r == nil || r.compliance == nil || delta == 0 {
		return
	}
	if pool == "" {
		pool = "hot"
	}
	r.compliance.mu.Lock()
	r.compliance.s3PurgeFailures[pool] += delta
	r.compliance.mu.Unlock()
}

// RecordErasureSagaRun increments numan_erasure_saga_runs_total{stage, status}.
func (r *Registry) RecordErasureSagaRun(stage, status string) {
	if r == nil || r.compliance == nil {
		return
	}
	if stage == "" {
		stage = "UNKNOWN"
	}
	if status == "" {
		status = "ok"
	}
	k := erasureSagaKey{stage: stage, status: status}
	r.compliance.mu.Lock()
	r.compliance.erasureSagaRuns[k]++
	r.compliance.mu.Unlock()
}

// RecordErasureSagaDuration observes a duration (seconds) into numan_erasure_saga_duration_seconds.
func (r *Registry) RecordErasureSagaDuration(durationSec float64) {
	if r == nil || r.compliance == nil || durationSec < 0 || math.IsNaN(durationSec) || math.IsInf(durationSec, 0) {
		return
	}
	r.compliance.mu.Lock()
	for i, bound := range erasureSagaDurationBuckets {
		if durationSec <= bound {
			r.compliance.sagaBucketCounts[i]++
		}
	}
	r.compliance.sagaBucketCounts[len(erasureSagaDurationBuckets)]++
	r.compliance.sagaDurSum += durationSec
	r.compliance.sagaDurCount++
	r.compliance.mu.Unlock()
}

// RecordLCENLogIngested increments numan_lcen_logs_ingested_total{action}.
func (r *Registry) RecordLCENLogIngested(action string, delta uint64) {
	if r == nil || r.compliance == nil || delta == 0 {
		return
	}
	if action == "" {
		action = "unknown"
	}
	r.compliance.mu.Lock()
	r.compliance.lcenLogsIngested[action] += delta
	r.compliance.mu.Unlock()
}

// RecordComplianceVaultExpiration increments numan_compliance_vault_expirations_total{vault_table}.
func (r *Registry) RecordComplianceVaultExpiration(vaultTable string, delta uint64) {
	if r == nil || r.compliance == nil || delta == 0 {
		return
	}
	if vaultTable == "" {
		vaultTable = "unknown"
	}
	r.compliance.mu.Lock()
	r.compliance.vaultExpirations[vaultTable] += delta
	r.compliance.mu.Unlock()
}

// SetActiveLegalHolds sets the numan_legal_holds_active gauge directly.
func (r *Registry) SetActiveLegalHolds(count int64) {
	if r == nil || r.compliance == nil {
		return
	}
	if count < 0 {
		count = 0
	}
	r.compliance.activeLegalHolds.Store(count)
}

// AddActiveLegalHolds adjusts the numan_legal_holds_active gauge (clamped at >= 0).
func (r *Registry) AddActiveLegalHolds(delta int64) {
	if r == nil || r.compliance == nil || delta == 0 {
		return
	}
	for {
		cur := r.compliance.activeLegalHolds.Load()
		next := max(cur+delta, 0)
		if r.compliance.activeLegalHolds.CompareAndSwap(cur, next) {
			return
		}
	}
}

func (r *Registry) renderComplianceMetrics(b *strings.Builder) {
	if r == nil || r.compliance == nil {
		return
	}

	r.compliance.mu.RLock()
	hdKeys := make([]hardDeleteKey, 0, len(r.compliance.hardDeletes))
	for k := range r.compliance.hardDeletes {
		hdKeys = append(hdKeys, k)
	}
	sort.Slice(hdKeys, func(i, j int) bool {
		if hdKeys[i].entity != hdKeys[j].entity {
			return hdKeys[i].entity < hdKeys[j].entity
		}
		if hdKeys[i].layer != hdKeys[j].layer {
			return hdKeys[i].layer < hdKeys[j].layer
		}
		return hdKeys[i].status < hdKeys[j].status
	})
	hdVals := make([]uint64, len(hdKeys))
	for i, k := range hdKeys {
		hdVals[i] = r.compliance.hardDeletes[k]
	}

	s3Pools := make([]string, 0, len(r.compliance.s3PurgeFailures))
	for p := range r.compliance.s3PurgeFailures {
		s3Pools = append(s3Pools, p)
	}
	sort.Strings(s3Pools)
	s3Vals := make([]uint64, len(s3Pools))
	for i, p := range s3Pools {
		s3Vals[i] = r.compliance.s3PurgeFailures[p]
	}

	sagaKeys := make([]erasureSagaKey, 0, len(r.compliance.erasureSagaRuns))
	for k := range r.compliance.erasureSagaRuns {
		sagaKeys = append(sagaKeys, k)
	}
	sort.Slice(sagaKeys, func(i, j int) bool {
		if sagaKeys[i].stage != sagaKeys[j].stage {
			return sagaKeys[i].stage < sagaKeys[j].stage
		}
		return sagaKeys[i].status < sagaKeys[j].status
	})
	sagaVals := make([]uint64, len(sagaKeys))
	for i, k := range sagaKeys {
		sagaVals[i] = r.compliance.erasureSagaRuns[k]
	}

	bucketCounts := make([]uint64, len(r.compliance.sagaBucketCounts))
	copy(bucketCounts, r.compliance.sagaBucketCounts)
	durSum := r.compliance.sagaDurSum
	durCount := r.compliance.sagaDurCount

	lcenActions := make([]string, 0, len(r.compliance.lcenLogsIngested))
	for a := range r.compliance.lcenLogsIngested {
		lcenActions = append(lcenActions, a)
	}
	sort.Strings(lcenActions)
	lcenVals := make([]uint64, len(lcenActions))
	for i, a := range lcenActions {
		lcenVals[i] = r.compliance.lcenLogsIngested[a]
	}

	vaultTables := make([]string, 0, len(r.compliance.vaultExpirations))
	for vt := range r.compliance.vaultExpirations {
		vaultTables = append(vaultTables, vt)
	}
	sort.Strings(vaultTables)
	vaultVals := make([]uint64, len(vaultTables))
	for i, vt := range vaultTables {
		vaultVals[i] = r.compliance.vaultExpirations[vt]
	}
	r.compliance.mu.RUnlock()

	if len(hdKeys) > 0 {
		b.WriteString("# HELP numan_hard_delete_total Total hard-delete operations by entity, storage layer, and status.\n")
		b.WriteString("# TYPE numan_hard_delete_total counter\n")
		for i, k := range hdKeys {
			_, _ = fmt.Fprintf(b, "numan_hard_delete_total{entity=%q,layer=%q,status=%q} %d\n", k.entity, k.layer, k.status, hdVals[i])
		}
	}

	if len(s3Pools) > 0 {
		b.WriteString("# HELP numan_s3_purge_failures_total Total physical S3/MinIO deletion failures by pool.\n")
		b.WriteString("# TYPE numan_s3_purge_failures_total counter\n")
		for i, p := range s3Pools {
			_, _ = fmt.Fprintf(b, "numan_s3_purge_failures_total{pool=%q} %d\n", p, s3Vals[i])
		}
	}

	if len(sagaKeys) > 0 {
		b.WriteString("# HELP numan_erasure_saga_runs_total Total GDPR Account Erasure Saga stage transitions by stage and status.\n")
		b.WriteString("# TYPE numan_erasure_saga_runs_total counter\n")
		for i, k := range sagaKeys {
			_, _ = fmt.Fprintf(b, "numan_erasure_saga_runs_total{stage=%q,status=%q} %d\n", k.stage, k.status, sagaVals[i])
		}
	}

	if durCount > 0 {
		b.WriteString("# HELP numan_erasure_saga_duration_seconds Execution duration of GDPR Account Erasure Saga runs in seconds.\n")
		b.WriteString("# TYPE numan_erasure_saga_duration_seconds histogram\n")
		for i, bound := range erasureSagaDurationBuckets {
			_, _ = fmt.Fprintf(b, "numan_erasure_saga_duration_seconds_bucket{le=\"%g\"} %d\n", bound, bucketCounts[i])
		}
		_, _ = fmt.Fprintf(b, "numan_erasure_saga_duration_seconds_bucket{le=\"+Inf\"} %d\n", bucketCounts[len(erasureSagaDurationBuckets)])
		_, _ = fmt.Fprintf(b, "numan_erasure_saga_duration_seconds_sum %.6f\n", durSum)
		_, _ = fmt.Fprintf(b, "numan_erasure_saga_duration_seconds_count %d\n", durCount)
	}

	if len(lcenActions) > 0 {
		b.WriteString("# HELP numan_lcen_logs_ingested_total Total LCEN technical activity logs queued/ingested by action.\n")
		b.WriteString("# TYPE numan_lcen_logs_ingested_total counter\n")
		for i, a := range lcenActions {
			_, _ = fmt.Fprintf(b, "numan_lcen_logs_ingested_total{action=%q} %d\n", a, lcenVals[i])
		}
	}

	if len(vaultTables) > 0 {
		b.WriteString("# HELP numan_compliance_vault_expirations_total Total expired compliance vault records purged by vault table.\n")
		b.WriteString("# TYPE numan_compliance_vault_expirations_total counter\n")
		for i, vt := range vaultTables {
			_, _ = fmt.Fprintf(b, "numan_compliance_vault_expirations_total{vault_table=%q} %d\n", vt, vaultVals[i])
		}
	}

	b.WriteString("# HELP numan_legal_holds_active Current number of active judicial legal holds.\n")
	b.WriteString("# TYPE numan_legal_holds_active gauge\n")
	_, _ = fmt.Fprintf(b, "numan_legal_holds_active %d\n", r.compliance.activeLegalHolds.Load())
}
