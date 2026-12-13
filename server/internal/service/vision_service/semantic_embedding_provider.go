package vision_service

import "context"

// SemanticEmbeddingHit représente un candidat remonté par le Niveau 5 optionnel
// (DINOv2 / SigLIP via ONNX Runtime + pgvector).
// RÈGLE NON NÉGOCIABLE : un embedding sémantique ne doit JAMAIS servir seul à conclure une copie ou une filiation ;
// il sert uniquement à élargir le rappel de candidats avant vérification géométrique RANSAC ou revue humaine.
type SemanticEmbeddingHit struct {
	BlobID           int64
	CosineSimilarity float64
	ModelVersion     string
}

// SemanticEmbeddingProvider définit l'interface d'extensibilité Niveau 5
// (hors scope v1, activable après calibration benchmark).
type SemanticEmbeddingProvider interface {
	ModelVersion() string
	SearchSemanticCandidates(
		ctx context.Context,
		blobID int64,
		storagePath string,
		topK int,
	) ([]SemanticEmbeddingHit, error)
}
