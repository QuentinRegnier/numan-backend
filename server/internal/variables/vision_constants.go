package variables

// ============================================================================
// ÉTATS D'INDEXATION VISUELLE (content.media_visual_index — ÉNUMÉRATIONS IMMUABLES)
// ============================================================================

const (
	VisualIndexStatusPending     int16 = 0 // En attente d'extraction d'empreintes
	VisualIndexStatusIndexed     int16 = 1 // Indexé (PDQ / ORB)
	VisualIndexStatusFailed      int16 = 2 // Échec transitoire (réessayable < VisionIndexMaxRetries)
	VisualIndexStatusQuarantined int16 = 3 // Quarantaine permanente après dépassement du plafond de retries
)

// ============================================================================
// PARAMÈTRES DYNAMIQUES DU MOTEUR VISION (CALIBRATION EMPIRIQUE & SCHEDULER)
// ============================================================================

var (
	// Version logique de l'algorithme d'indexation (extensible Niveau 5 embeddings futurs)
	VisionAlgoVersion = "pdq-v1"

	// Plafonds d'exécution des jobs d'indexation et de rattrapage
	VisionIndexMaxRetries    = 5
	VisionBackfillBatchSize  = 100
	VisionPDQBatchSize       = 100
	VisionORBBatchSize       = 50
	VisionRebuildBatchSize   = 200
	VisionIntegrityBatchSize = 100

	// Seuils configurables pour la calibration empirique du benchmark (Phases 2-5)
	VisionPDQStrongThreshold          = 31   // Distance de Hamming <= 31 (correspondance perceptuelle forte)
	VisionPDQProbableThreshold        = 63   // Distance de Hamming <= 63 (candidat probable / à vérifier)
	VisionORBMaxKeypoints             = 1000 // Plafond de keypoints ORB extraits par image
	VisionORBLoweRatio                = 0.75 // Ratio de Lowe pour le filtrage des descripteurs ORB
	VisionORBMinMatchedPointsProbable = 30   // Points ORB matchés minimum pour correspondance probable
	VisionORBMinMatchedPointsReview   = 10   // Points ORB matchés minimum pour correspondance à examiner
	VisionRANSACMinInliersStrong      = 25   // Inliers RANSAC minimum pour correspondance forte
	VisionRANSACMinInliersProbable    = 12   // Inliers RANSAC minimum pour correspondance probable
	VisionRANSACReprojThreshold       = 5.0  // Seuil de reprojection RANSAC en pixels
	VisionRANSACMaxCandidates         = 50   // Plafond de top candidats vérifiés géométriquement par recherche
)
