package worker

import (
	"context"
)

// Exports dédiés à l'Activity-Aware Job Scheduler (internal/service/scheduler_service)
// permettant d'exécuter les anciens crons périodiques sous contrôle du régime d'activité DC
// (préemption coopérative + verrouillage LocalDC / GlobalSQL) au lieu de tickers aveugles.

// RunHashtagCanonicalizationCycle exécute une passe de canonicalisation Levenshtein des hashtags.
func RunHashtagCanonicalizationCycle(ctx context.Context) {
	processHashtagCanonicalization(ctx)
}

// RunFeedWarmupCycle exécute une passe de pré-chauffage de flux pour les utilisateurs programmés.
func RunFeedWarmupCycle(ctx context.Context) {
	processScheduledWarmups(ctx)
}

// RunMediaCleanupCycle exécute une passe de purge des médias orphelins (L3 -> S3/MinIO).
func RunMediaCleanupCycle(ctx context.Context) {
	processMediaCleanup(ctx)
}

// RunMediaBlobCleanupCycle exécute une passe du GC 2-phase des blobs physiques dédupliqués (L3 -> S3/MinIO -> L1/L2).
func RunMediaBlobCleanupCycle(ctx context.Context) {
	processMediaBlobCleanup(ctx)
}

// RunLikeCleanupCycle exécute une passe de purge des likes orphelins (L3 -> L2).
func RunLikeCleanupCycle(ctx context.Context) {
	processLikeCleanup(ctx)
}

// RunReactionCleanupCycle exécute une passe de purge des réactions orphelines (L3 -> L2).
func RunReactionCleanupCycle(ctx context.Context) {
	processReactionCleanup(ctx)
}

// RunSavedCleanupCycle exécute une passe de purge des favoris/sauvegardes orphelins (L3 -> L2).
func RunSavedCleanupCycle(ctx context.Context) {
	processSavedCleanup(ctx)
}

// RunRepostCleanupCycle exécute une passe de purge asynchrone des republications orphelines (L3 -> L2 -> L1 + tags VIP).
func RunRepostCleanupCycle(ctx context.Context) {
	processRepostCleanup(ctx)
}

// RunRedisOrphanCleanupCycle exécute un cycle complet du Redis Orphan Cleaner (SCAN + L3 Postgres + UNLINK)
// piloté par l'Activity-Aware Job Scheduler (respecte le mode Dry-Run dynamique et la préemption trickle).
func RunRedisOrphanCleanupCycle(ctx context.Context, onProgress func(keysScanned int64) error) (RedisOrphanCleanupSummary, error) {
	cfg := DefaultRedisOrphanCleanupConfig()
	cfg.OnProgress = onProgress
	return processRedisOrphanCleanup(ctx, cfg)
}
