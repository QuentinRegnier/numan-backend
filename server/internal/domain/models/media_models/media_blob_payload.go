package media_models

import (
	"fmt"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// MediaBlobPayload représente un blob physique dédupliqué sur S3/MinIO (content.media_blobs).
// Plusieurs MediaPayload logiques (utilisateurs différents) peuvent pointer vers un même BlobID.
type MediaBlobPayload struct {
	ID             int64  `json:"id" bson:"id" msgpack:"id"`
	SHA256         string `json:"sha256" bson:"sha256" msgpack:"sha256"`
	StoragePath    string `json:"storage_path" bson:"storage_path" msgpack:"storage_path"`
	SizeBytes      int64  `json:"size_bytes" bson:"size_bytes" msgpack:"size_bytes"`
	Format         string `json:"format" bson:"format" msgpack:"format"`
	Width          int    `json:"width" bson:"width" msgpack:"width"`
	Height         int    `json:"height" bson:"height" msgpack:"height"`
	StorageStatus  int16  `json:"storage_status" bson:"storage_status" msgpack:"storage_status"`
	RefCount       int64  `json:"ref_count" bson:"ref_count" msgpack:"ref_count"`
	GraceUntil     int64  `json:"grace_until,omitempty" bson:"grace_until,omitempty" msgpack:"grace_until,omitempty"`
	PurgeClaimedAt int64  `json:"purge_claimed_at,omitempty" bson:"purge_claimed_at,omitempty" msgpack:"purge_claimed_at,omitempty"`
	CreatedAt      int64  `json:"created_at" bson:"created_at" msgpack:"created_at"`
	UpdatedAt      int64  `json:"updated_at" bson:"updated_at" msgpack:"updated_at"`
}

// IsValidSHA256Hex vérifie qu'une empreinte SHA-256 est exactement composée de 64 caractères hexadécimaux minuscules.
func IsValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// BuildBlobStoragePath construit le chemin S3 déterministe `blobs/v1/<aa>/<bb>/<sha256>.<format>`.
func BuildBlobStoragePath(sha256Hex, format string) (string, error) {
	normSHA := strings.ToLower(strings.TrimSpace(sha256Hex))
	if !IsValidSHA256Hex(normSHA) {
		return "", numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"L'empreinte SHA-256 du blob est invalide (64 caractères hexadécimaux attendus).",
			nil,
		)
	}
	normFmt := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))
	switch normFmt {
	case "avif", "webp", "jpg", "jpeg", "png", "gif":
	default:
		return "", numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Le format du blob média est invalide.",
			nil,
		)
	}
	return fmt.Sprintf("%s%s/%s/%s.%s", variables.MediaBlobsStoragePrefix, normSHA[0:2], normSHA[2:4], normSHA, normFmt), nil
}

// Validate vérifie l'intégrité métier d'un MediaBlobPayload avant mise en cache ou persistance.
func (b *MediaBlobPayload) Validate() error {
	if b == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload blob média est nul.", nil)
	}
	if b.ID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant du blob média doit être strictement positif.", nil)
	}
	normSHA := strings.ToLower(strings.TrimSpace(b.SHA256))
	if !IsValidSHA256Hex(normSHA) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'empreinte SHA-256 du blob média est invalide.", nil)
	}
	b.SHA256 = normSHA

	normPath := strings.TrimSpace(b.StoragePath)
	if normPath == "" || strings.Contains(normPath, "..") || strings.Contains(normPath, "\\") {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le chemin de stockage du blob média est invalide.", nil)
	}
	if b.SizeBytes <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La taille du blob média doit être strictement positive.", nil)
	}
	normFmt := strings.ToLower(strings.TrimSpace(b.Format))
	if normFmt == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le format du blob média est obligatoire.", nil)
	}
	b.Format = normFmt

	if b.Width <= 0 || b.Height <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Les dimensions du blob média doivent être strictement positives.", nil)
	}
	switch b.StorageStatus {
	case variables.MediaBlobStatusActive,
		variables.MediaBlobStatusPendingDelete,
		variables.MediaBlobStatusPurging,
		variables.MediaBlobStatusArchived:
	default:
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le statut de stockage du blob média est invalide.", nil)
	}
	if b.RefCount < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le compteur de références du blob média ne peut pas être négatif.", nil)
	}
	if b.GraceUntil < 0 || b.PurgeClaimedAt < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Les horodatages de purge du blob média ne peuvent pas être négatifs.", nil)
	}
	return nil
}
