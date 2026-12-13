package vision_models

import (
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// Niveaux de confiance explicites retournés au panel administrateur.
const (
	ConfidenceStrongMatch    = "strong_match"
	ConfidenceProbableMatch  = "probable_match"
	ConfidenceReviewRequired = "review_required"
)

// Types de correspondance / filtres supportés sur /expand.
const (
	MatchFilterExact           = "exact"
	MatchFilterPerceptual      = "perceptual"
	MatchFilterLocal           = "local"
	MatchFilterGeometricStrong = "geometric_strong"
	MatchFilterReviewRequired  = "review_required"
)

// Actions de modération groupées autorisées (aucune suppression physique automatique).
const (
	BulkModerationActionQuarantine = "quarantine"  // visibility = 2
	BulkModerationActionReject     = "reject"      // visibility = -2
	BulkModerationActionSoftDelete = "soft_delete" // visibility = -1
)

// VisualSearchSession représente une session de recherche visuelle persistée (L1 Redis + L3 PostgreSQL).
type VisualSearchSession struct {
	SearchID             int64  `json:"search_id"`
	AdminUserID          int64  `json:"admin_user_id"`
	SourceMediaID        int64  `json:"source_media_id,omitempty"`
	SourceBlobID         int64  `json:"source_blob_id,omitempty"`
	SourceStoragePath    string `json:"source_storage_path"`
	SourceSHA256         string `json:"source_sha256"`
	SourcePDQHash        []byte `json:"source_pdq_hash,omitempty"`
	SourceORBFeaturePath string `json:"source_orb_feature_path,omitempty"`
	CurrentLimit         int    `json:"current_limit"`
	Status               int16  `json:"status"`
	CreatedAt            int64  `json:"created_at"`
	UpdatedAt            int64  `json:"updated_at"`
	ExpiresAt            int64  `json:"expires_at"`
}

// StartVisualSearchInput est le payload JSON de POST /admin/media/visual-search.
type StartVisualSearchInput struct {
	MediaID     int64    `json:"media_id,omitempty"`
	BlobID      int64    `json:"blob_id,omitempty"`
	StoragePath string   `json:"storage_path,omitempty"`
	Limit       int      `json:"limit,omitempty"`
	Filters     []string `json:"filters,omitempty"`
	RunRANSAC   bool     `json:"run_ransac,omitempty"`
}

// Validate vérifie qu'une source valide est fournie et que les bornes sont respectées.
func (in *StartVisualSearchInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload de recherche visuelle est nul.", nil)
	}
	in.StoragePath = strings.TrimSpace(in.StoragePath)
	if in.MediaID <= 0 && in.BlobID <= 0 && in.StoragePath == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Au moins media_id, blob_id ou storage_path doit être renseigné.", nil)
	}
	if strings.Contains(in.StoragePath, "..") {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Chemin storage_path invalide.", nil)
	}
	if in.Limit <= 0 {
		in.Limit = 100
	}
	if in.Limit > 2000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La limite de résultats ne peut pas dépasser 2000.", nil)
	}
	return validateSearchFilters(in.Filters)
}

// ExpandVisualSearchInput est le payload JSON de POST /admin/media/visual-search/:search_id/expand.
type ExpandVisualSearchInput struct {
	Limit     int      `json:"limit,omitempty"`
	Filters   []string `json:"filters,omitempty"`
	RunRANSAC bool     `json:"run_ransac,omitempty"`
}

// Validate vérifie les bornes d'élargissement de recherche (100 -> 500 -> 1000+).
func (in *ExpandVisualSearchInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload d'élargissement est nul.", nil)
	}
	if in.Limit <= 0 {
		in.Limit = 500
	}
	if in.Limit > 5000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La limite d'élargissement ne peut pas dépasser 5000.", nil)
	}
	return validateSearchFilters(in.Filters)
}

func validateSearchFilters(filters []string) error {
	for i, f := range filters {
		norm := strings.ToLower(strings.TrimSpace(f))
		switch norm {
		case MatchFilterExact, MatchFilterPerceptual, MatchFilterLocal, MatchFilterGeometricStrong, MatchFilterReviewRequired:
			filters[i] = norm
		default:
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Filtre de recherche visuelle inconnu.", nil)
		}
	}
	return nil
}

// VisualMatchEvidence détaille les preuves techniques du rapprochement visuel.
type VisualMatchEvidence struct {
	ExactSHA256Match   bool    `json:"exact_sha256_match"`
	PDQHammingDistance int     `json:"pdq_hamming_distance"` // -1 si non évalué
	ORBMatchedPoints   int     `json:"orb_matched_points"`
	RANSACInliers      int     `json:"ransac_inliers"`
	RANSACInlierRatio  float64 `json:"ransac_inlier_ratio"`
	HomographyScore    float64 `json:"homography_score"`
	HomographyValid    bool    `json:"homography_valid"`
}

// VisualSearchMatchItem représente une occurrence média retournée au panel administrateur.
type VisualSearchMatchItem struct {
	ThumbnailURL    string              `json:"thumbnail_url,omitempty"`
	MediaID         int64               `json:"media_id"`
	BlobID          int64               `json:"blob_id"`
	OwnerID         int64               `json:"owner_id"`
	PostIDs         []int64             `json:"post_ids"`
	ConversationIDs []int64             `json:"conversation_ids"`
	CreatedAt       int64               `json:"created_at"`
	Visibility      int16               `json:"visibility"`
	ConfidenceTier  string              `json:"confidence_tier"` // strong_match | probable_match | review_required
	LineageScore    float64             `json:"lineage_score"`   // Score normalisé 0.0..1.0 combinant SHA-256 + PDQ + ORB + RANSAC
	MatchTypes      []string            `json:"match_types"`
	Evidence        VisualMatchEvidence `json:"evidence"`
}

// VisualSearchOutput est la réponse JSON de /visual-search et /visual-search/:search_id/expand.
type VisualSearchOutput struct {
	SearchID          int64                   `json:"search_id"`
	SourceMediaID     int64                   `json:"source_media_id,omitempty"`
	SourceBlobID      int64                   `json:"source_blob_id,omitempty"`
	SourceSHA256      string                  `json:"source_sha256"`
	Limit             int                     `json:"limit"`
	TotalMatches      int                     `json:"total_matches"`
	StrongCount       int                     `json:"strong_count"`
	ProbableCount     int                     `json:"probable_count"`
	ReviewCount       int                     `json:"review_count"`
	Results           []VisualSearchMatchItem `json:"results"`
	VisualLineageNote string                  `json:"visual_lineage_note"`
}

// BulkModerateVisualMatchesInput est le payload JSON de POST /admin/media/visual-search/:search_id/moderate.
// Aucune suppression physique automatique n'est autorisée.
type BulkModerateVisualMatchesInput struct {
	MediaIDs      []int64 `json:"media_ids"`
	Action        string  `json:"action"` // quarantine | reject | soft_delete
	Reason        string  `json:"reason"`
	LegalBasisRef string  `json:"legal_basis_ref,omitempty"`
}

// Validate vérifie les invariants de l'action de modération groupée.
func (in *BulkModerateVisualMatchesInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload de modération groupée est nul.", nil)
	}
	if len(in.MediaIDs) == 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Au moins un media_id doit être sélectionné après vérification humaine.", nil)
	}
	if len(in.MediaIDs) > 500 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Un lot de modération groupée est limité à 500 médias maximum.", nil)
	}
	for _, id := range in.MediaIDs {
		if id <= 0 {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Tous les media_id doivent être strictement positifs.", nil)
		}
	}
	in.Action = strings.ToLower(strings.TrimSpace(in.Action))
	switch in.Action {
	case BulkModerationActionQuarantine, BulkModerationActionReject, BulkModerationActionSoftDelete:
	default:
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Action de modération invalide (autorisées : quarantine, reject, soft_delete).", nil)
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if len(in.Reason) < 3 || len(in.Reason) > 1000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Un motif de modération (3 à 1000 caractères) est obligatoire.", nil)
	}
	in.LegalBasisRef = strings.TrimSpace(in.LegalBasisRef)
	return nil
}

// BulkModerationItemResult résume le changement d'état d'un média dans un lot.
type BulkModerationItemResult struct {
	MediaID       int64 `json:"media_id"`
	OldVisibility int16 `json:"old_visibility"`
	NewVisibility int16 `json:"new_visibility"`
}

// BulkModerateVisualMatchesOutput est la réponse JSON de /visual-search/:search_id/moderate.
type BulkModerateVisualMatchesOutput struct {
	SearchID    int64                      `json:"search_id"`
	OperationID int64                      `json:"operation_id"`
	Action      string                     `json:"action"`
	Updated     int                        `json:"updated"`
	Items       []BulkModerationItemResult `json:"items"`
	AuditedAtMs int64                      `json:"audited_at_ms"`
}

// PDQIndexRow est un enregistrement léger de content.media_visual_index pour le scan Hamming PDQ.
type PDQIndexRow struct {
	BlobID            int64
	SHA256            string
	PDQHash           []byte
	PDQQuality        int16
	ORBFeaturePath    string
	ORBKeypointsCount int
}

// MediaOccurrenceRow représente une occurrence média associée à un blob_id (incluant -1, -2, 2).
type MediaOccurrenceRow struct {
	MediaID         int64
	BlobID          int64
	OwnerID         int64
	StoragePath     string
	Visibility      int16
	CreatedAt       int64
	PostIDs         []int64
	ConversationIDs []int64
}

// PreserveVisualMatchesInput est le payload JSON de POST /admin/media/visual-search/:search_id/preserve.
// Étape (3) strictement séparée de (1) découverte et (2) modération : scelle les preuves dans minio-legal-vault.
type PreserveVisualMatchesInput struct {
	MediaIDs        []int64 `json:"media_ids"`
	Reason          string  `json:"reason"`
	CaseRef         string  `json:"case_ref"`
	ExpiresAt       int64   `json:"expires_at,omitempty"`
	IncludeLCENLogs bool    `json:"include_lcen_logs,omitempty"`
}

// Validate vérifie les invariants d'une conservation judiciaire (Legal Hold + Legal Vault).
func (in *PreserveVisualMatchesInput) Validate() error {
	if in == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload de conservation judiciaire est nul.", nil)
	}
	if len(in.MediaIDs) == 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Au moins un media_id doit être sélectionné pour la conservation judiciaire.", nil)
	}
	if len(in.MediaIDs) > 200 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Une conservation judiciaire par lot est limitée à 200 médias maximum.", nil)
	}
	for _, id := range in.MediaIDs {
		if id <= 0 {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Tous les media_id doivent être strictement positifs.", nil)
		}
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if len(in.Reason) < 5 || len(in.Reason) > 1000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Un motif judiciaire (5 à 1000 caractères) est obligatoire.", nil)
	}
	in.CaseRef = strings.TrimSpace(in.CaseRef)
	if len(in.CaseRef) < 3 || len(in.CaseRef) > 200 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Une référence de dossier/réquisition (case_ref) est obligatoire.", nil)
	}
	return nil
}

// PreservedMediaEvidence résume un média scellé dans minio-legal-vault.
type PreservedMediaEvidence struct {
	MediaID       int64  `json:"media_id"`
	BlobID        int64  `json:"blob_id,omitempty"`
	SHA256        string `json:"sha256,omitempty"`
	OwnerID       int64  `json:"owner_id"`
	VaultPath     string `json:"vault_path,omitempty"`
	LCENLogsCount int    `json:"lcen_logs_count"`
}

// PreserveVisualMatchesOutput est la réponse JSON de /visual-search/:search_id/preserve.
type PreserveVisualMatchesOutput struct {
	SearchID        int64                    `json:"search_id"`
	LegalHoldID     int64                    `json:"legal_hold_id"`
	CaseRef         string                   `json:"case_ref"`
	VaultMediaPaths []string                 `json:"vault_media_paths"`
	Items           []PreservedMediaEvidence `json:"items"`
	PreservedAtMs   int64                    `json:"preserved_at_ms"`
	EvidentiaryNote string                   `json:"evidentiary_note"`
}
