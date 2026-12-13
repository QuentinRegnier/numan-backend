package vision_models

import (
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// MediaVisualIndexPayload représente l'état d'indexation visuelle d'un blob physique (content.media_visual_index).
type MediaVisualIndexPayload struct {
	BlobID            int64  `json:"blob_id"`
	SHA256            string `json:"sha256"`
	PDQHash           []byte `json:"pdq_hash,omitempty"`
	PDQQuality        int16  `json:"pdq_quality"`
	AlgoVersion       string `json:"algo_version"`
	IndexStatus       int16  `json:"index_status"`
	ORBKeypointsCount int    `json:"orb_keypoints_count"`
	ORBFeaturePath    string `json:"orb_feature_path,omitempty"`
	RetryCount        int16  `json:"retry_count"`
	LastError         string `json:"last_error,omitempty"`
	IndexedAt         int64  `json:"indexed_at,omitempty"`
	UpdatedAt         int64  `json:"updated_at"`
}

// Validate vérifie les invariants métier d'un MediaVisualIndexPayload.
func (p *MediaVisualIndexPayload) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload d'index visuel est nul.", nil)
	}
	if p.BlobID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant blob_id doit être strictement positif.", nil)
	}
	normSHA := strings.ToLower(strings.TrimSpace(p.SHA256))
	if !media_models.IsValidSHA256Hex(normSHA) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'empreinte SHA-256 de l'index visuel est invalide.", nil)
	}
	p.SHA256 = normSHA

	if len(p.PDQHash) != 0 && len(p.PDQHash) != 32 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'empreinte PDQ doit contenir exactement 32 octets (256 bits).", nil)
	}
	if p.PDQQuality < 0 || p.PDQQuality > 100 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La qualité PDQ doit être comprise entre 0 et 100.", nil)
	}
	if strings.TrimSpace(p.AlgoVersion) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La version d'algorithme algo_version est obligatoire.", nil)
	}
	switch p.IndexStatus {
	case variables.VisualIndexStatusPending,
		variables.VisualIndexStatusIndexed,
		variables.VisualIndexStatusFailed,
		variables.VisualIndexStatusQuarantined:
	default:
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le statut d'indexation visuelle est invalide.", nil)
	}
	if p.ORBKeypointsCount < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le nombre de keypoints ORB ne peut pas être négatif.", nil)
	}
	if p.RetryCount < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le compteur de tentatives ne peut pas être négatif.", nil)
	}
	return nil
}

// LegacyMediaBackfillItem représente un média historique sans blob_id à migrer par media.compute_sha256.
type LegacyMediaBackfillItem struct {
	ID          int64
	OwnerID     int64
	StoragePath string
	Visibility  int16
	CreatedAt   int64
}

// PendingPDQBlobItem représente un blob physique actif en attente de calcul PDQ.
type PendingPDQBlobItem struct {
	BlobID      int64
	SHA256      string
	StoragePath string
	Format      string
	RetryCount  int16
	CreatedAt   int64
}

// PendingORBBlobItem représente un blob physique actif en attente d'extraction ORB OpenCV.
type PendingORBBlobItem struct {
	BlobID      int64
	SHA256      string
	StoragePath string
	Format      string
	RetryCount  int16
	CreatedAt   int64
}

// RebuildVisualIndexItem représente un blob actif à inclure lors d'une reconstruction/compaction de l'index NVMe.
type RebuildVisualIndexItem struct {
	BlobID            int64  `json:"blob_id"`
	SHA256            string `json:"sha256"`
	StoragePath       string `json:"storage_path"`
	ORBFeaturePath    string `json:"orb_feature_path,omitempty"`
	ORBKeypointsCount int    `json:"orb_keypoints_count"`
}

// VisionIngestResultInput représente le payload remonté par le worker C++ isolé vers :8081 (/internal/vision/v1/ingest-result).
type VisionIngestResultInput struct {
	BlobID            int64  `json:"blob_id"`
	SHA256            string `json:"sha256"`
	PDQHashHex        string `json:"pdq_hash_hex,omitempty"`
	PDQQuality        int16  `json:"pdq_quality,omitempty"`
	ORBKeypointsCount int    `json:"orb_keypoints_count,omitempty"`
	ORBFeaturePath    string `json:"orb_feature_path,omitempty"`
	AlgoVersion       string `json:"algo_version"`
	Status            string `json:"status"` // "ok" | "error"
	Error             string `json:"error,omitempty"`
}

// Validate vérifie les invariants métier du callback d'ingestion du worker vision C++.
func (in *VisionIngestResultInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload d'ingestion vision est nul.", nil)
	}
	if in.BlobID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant blob_id doit être strictement positif.", nil)
	}
	normSHA := strings.ToLower(strings.TrimSpace(in.SHA256))
	if !media_models.IsValidSHA256Hex(normSHA) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'empreinte SHA-256 fournie par le worker vision est invalide.", nil)
	}
	in.SHA256 = normSHA
	in.AlgoVersion = strings.TrimSpace(in.AlgoVersion)
	if in.AlgoVersion == "" {
		in.AlgoVersion = "orb-v1"
	}
	in.Status = strings.ToLower(strings.TrimSpace(in.Status))
	if in.Status != "ok" && in.Status != "error" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le statut d'ingestion vision doit être 'ok' ou 'error'.", nil)
	}
	if in.Status == "error" {
		in.Error = strings.TrimSpace(in.Error)
		if in.Error == "" {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Un message d'erreur est obligatoire lorsque status='error'.", nil)
		}
		if len(in.Error) > 1024 {
			in.Error = in.Error[:1024]
		}
		return nil
	}
	// Status == "ok": au moins PDQ ou ORB doit être présent.
	in.PDQHashHex = strings.ToLower(strings.TrimSpace(in.PDQHashHex))
	in.ORBFeaturePath = strings.TrimSpace(in.ORBFeaturePath)
	if in.PDQHashHex == "" && in.ORBFeaturePath == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Au moins pdq_hash_hex ou orb_feature_path doit être renseigné.", nil)
	}
	if in.PDQHashHex != "" {
		if !media_models.IsValidSHA256Hex(in.PDQHashHex) {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "pdq_hash_hex doit être une chaîne hexadécimale de 64 caractères (32 octets).", nil)
		}
		if in.PDQQuality < 0 || in.PDQQuality > 100 {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "pdq_quality doit être compris entre 0 et 100.", nil)
		}
	}
	if in.ORBKeypointsCount < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "orb_keypoints_count ne peut pas être négatif.", nil)
	}
	if strings.Contains(in.ORBFeaturePath, "..") {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "orb_feature_path contient une séquence de chemin interdite.", nil)
	}
	return nil
}

// VisionIngestResultAck est la réponse JSON retournée au worker C++ par :8081.
type VisionIngestResultAck struct {
	BlobID      int64  `json:"blob_id"`
	Status      string `json:"status"`
	IndexStatus int16  `json:"index_status"`
}

// BlobIntegrityItem représente un blob physique actif à auditer contre S3 par media.verify_blob_integrity.
type BlobIntegrityItem struct {
	ID          int64
	SHA256      string
	StoragePath string
	SizeBytes   int64
}

// VisionFamilyDebt mesure séparément la dette d'une famille d'indexation (sha256, pdq, orb)
// en volume de tâches en attente ET en âge du backlog (ms / secondes).
type VisionFamilyDebt struct {
	BacklogCount int64 `json:"backlog_count"`
	OldestAgeMs  int64 `json:"oldest_age_ms"`
}

// VisionIndexingDebtSnapshot agrège la dette d'indexation visuelle exposée à Prometheus et `/admin/telemetry/overview`.
type VisionIndexingDebtSnapshot struct {
	SHA256           VisionFamilyDebt `json:"sha256"`
	PDQ              VisionFamilyDebt `json:"pdq"`
	ORB              VisionFamilyDebt `json:"orb"`
	QuarantinedCount int64            `json:"quarantined_count"`
	IndexedPDQCount  int64            `json:"indexed_pdq_count"`
	IndexedORBCount  int64            `json:"indexed_orb_count"`
	ObservedAtMs     int64            `json:"observed_at_ms"`
}
