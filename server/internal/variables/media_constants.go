package variables

// ============================================================================
// ÉTATS DE VISIBILITÉ DES MÉDIAS (ÉNUMÉRATIONS BDD IMMUABLES)
// ============================================================================

const (
	// Note : la valeur -3 est réservée côté SQL (content.func_claim_media_for_hard_delete) pour le bail 2-phase S3.
	MediaVisibilityRejected    = -2 // Contenu illicite rejeté par un modérateur (purgé par GC)
	MediaVisibilitySoftDeleted = -1 // Média rattaché à un post/message supprimé (purgé après MediaSoftDeleteRetention)
	MediaVisibilityPending     = 0  // Coquille uploadée sur S3 en attente d'attachement (purgée après MediaPendingUploadRetention)
	MediaVisibilityPublic      = 1  // Média actif, validé et chargeable via URL signée HMAC
	MediaVisibilityQuarantine  = 2  // Média uploadé sur S3 mais bloqué en quarantaine (attente modérateur)
)

// ============================================================================
// ÉTATS DES BLOBS PHYSIQUES (content.media_blobs — ÉNUMÉRATIONS IMMUABLES)
// ============================================================================

const (
	MediaBlobStatusActive        int16 = 1 // Blob actif et disponible sur S3 Hot
	MediaBlobStatusPendingDelete int16 = 2 // Candidat à la suppression (période de grâce grace_until)
	MediaBlobStatusPurging       int16 = 3 // En cours de purge S3 (bail 2-phase purge_claimed_at)
	MediaBlobStatusArchived      int16 = 4 // Archivé hors Hot (Cold / archive)

	MediaBlobsStoragePrefix = "blobs/v1/"
)

// ============================================================================
// PARAMÈTRES DYNAMIQUES DU DOMAINE MÉDIA
// ============================================================================

var (
	// Limites de résolution pour les uploads d'images
	MediaMaxPixels = 2000 * 2000 // Limite de surface (4 Mégapixels)
	MediaMaxWidth  = 1920        // Largeur maximale avant redimensionnement (Lanczos)

	// Paramètres d'encodage AVIF
	MediaAvifQuality = 65 // Qualité de compression (1-100)
	MediaAvifSpeed   = 5  // Vitesse d'encodage (0-10)
)
