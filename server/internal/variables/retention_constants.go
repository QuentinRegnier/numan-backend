package variables

import "time"

// ============================================================================
// PARAMÈTRES DYNAMIQUES : RÉTENTION, HARD DELETE & CONFORMITÉ RGPD/LCEN/DSA
// ============================================================================
// Toutes les variables ci-dessous sont enregistrées dans le registre dynamique
// (catégorie "retention") et modifiables à chaud via PATCH /admin/variables/update
// sans redémarrage serveur.
//
// Règle absolue : une durée à 0 (0s) signifie « suppression physique immédiate
// dès le prochain passage du cron / worker, sans délai d'attente ».

var (
	// --- Base active : Purge des Soft Deletes (>= 0, 0 = immédiat au prochain cron) ---
	PostSoftDeleteRetention      = 30 * 24 * time.Hour
	CommentSoftDeleteRetention   = 30 * 24 * time.Hour
	MessageSoftDeleteRetention   = 30 * 24 * time.Hour
	POISoftDeleteRetention       = 30 * 24 * time.Hour
	POIReviewSoftDeleteRetention = 30 * 24 * time.Hour
	ArticleSoftDeleteRetention   = 30 * 24 * time.Hour
	MediaSoftDeleteRetention     = 48 * time.Hour
	MediaRejectedRetention       = 0 * time.Second
	MediaPendingUploadRetention  = 6 * time.Hour
	ArticlePendingMediaRetention = 24 * time.Hour
	AbortedMultipartRetention    = 24 * time.Hour
	ExpiredSessionRetention      = 7 * 24 * time.Hour
	SyncLedgerRetention          = 30 * 24 * time.Hour
	OrphanConversationRetention  = 7 * 24 * time.Hour

	// --- Suppression de compte & RGPD Art. 17 ---
	AccountDeletionGracePeriod         = 14 * 24 * time.Hour
	AccountErasureBatchSize            = 500
	DMPrivateMediaPurgeOnAccountDelete = true
	S3EnablePrefixSweepOnAccountDelete = false

	// --- Archivage Intermédiaire & Obligations Légales (LCEN / DSA / Sécurité) ---
	LCENActivityLogRetention            = 365 * 24 * time.Hour
	LCENAccountMetaRetention            = 365 * 24 * time.Hour
	LCENCivilIdentityRetention          = 5 * 365 * 24 * time.Hour
	DSAModerationActiveRetention        = 180 * 24 * time.Hour
	ModerationProbativeArchiveRetention = 3 * 365 * 24 * time.Hour
	IllicitContentVaultRetention        = 180 * 24 * time.Hour
	VaultAccessAuditRetention           = 365 * 24 * time.Hour
	SteganoBanRetention                 = 3 * 365 * 24 * time.Hour

	// --- Résilience Protocole 2-Phase S3 (Media & Blobs physiques) ---
	MediaHardDeleteLeaseDuration     = 15 * time.Minute
	MediaHardDeleteBatchSize         = 200
	MediaBlobGracePeriod             = 24 * time.Hour
	MediaBlobHardDeleteLeaseDuration = 15 * time.Minute
	MediaBlobHardDeleteBatchSize     = 200
)

// CutoffMillis calcule le timestamp Unix ms de coupure pour une durée de rétention donnée.
// Une rétention <= 0 renvoie nowMs afin que les comparaisons `<= cutoff` déclenchent une purge immédiate.
func CutoffMillis(nowMs int64, retention time.Duration) int64 {
	if retention <= 0 {
		return nowMs
	}
	return nowMs - retention.Milliseconds()
}
