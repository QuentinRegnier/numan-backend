package sync_models

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// DomainRevisionsSnapshot transporte les révisions logiques par domaine entre le client et le serveur (NL-11).
// Structure par valeur stricte (zéro pointeur manuel `*sync`).
type DomainRevisionsSnapshot struct {
	ProfileRev      int64 `json:"profile_rev"`
	SettingsRev     int64 `json:"settings_rev"`
	PermissionsRev  int64 `json:"permissions_rev"`
	InteractionsRev int64 `json:"interactions_rev"`
	Provided        bool  `json:"provided,omitempty"`
}

type SyncIdentityInput struct {
	ProfileUpdatedAt  int64                   `json:"profile_updated_at"`
	SettingsUpdatedAt int64                   `json:"settings_updated_at"`
	Revisions         DomainRevisionsSnapshot `json:"revisions"`
}

// Validate vérifie les horodatages et révisions client pour la synchronisation d'identité.
func (p *SyncIdentityInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload de synchronisation d'identité est nul.", nil)
	}
	if p.ProfileUpdatedAt < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'horodatage de profil ne peut pas être négatif.", nil)
	}
	if p.SettingsUpdatedAt < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'horodatage des paramètres ne peut pas être négatif.", nil)
	}
	if p.Revisions.ProfileRev < 0 || p.Revisions.SettingsRev < 0 || p.Revisions.PermissionsRev < 0 || p.Revisions.InteractionsRev < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Les numéros de révision ne peuvent pas être négatifs.", nil)
	}
	return nil
}

type SyncIdentityOutput struct {
	ProfileUpdated      bool                                     `json:"profile_updated"`
	Profile             auth_models.UserProfileView              `json:"profile"`
	Avatar              media_models.MediaView                   `json:"avatar"`
	SettingsUpdated     bool                                     `json:"settings_updated"`
	Settings            user_settings_models.UserSettingsPayload `json:"settings"`
	PermissionsUpdated  bool                                     `json:"permissions_updated"`
	InteractionsUpdated bool                                     `json:"interactions_updated"`
	Revisions           DomainRevisionsSnapshot                  `json:"revisions"`
}
