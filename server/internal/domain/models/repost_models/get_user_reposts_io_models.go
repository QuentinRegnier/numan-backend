package repost_models

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// GetUserRepostsInput représente la requête JSON paginée pour l'onglet Reposts d'un profil.
type GetUserRepostsInput struct {
	TargetUserID int64 `json:"user_id" binding:"required"`
	Limit        int64 `json:"limit"`
	Offset       int64 `json:"offset"`
	Force        bool  `json:"force"`
}

// Validate vérifie les bornes de pagination et l'identifiant de l'utilisateur cible.
func (p *GetUserRepostsInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La requête de lecture des republications est nulle.", nil)
	}
	if p.TargetUserID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'utilisateur cible doit être strictement positif.", nil)
	}
	if p.Limit < 0 || p.Limit > 100 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La limite (limit) doit être comprise entre 0 et 100.", nil)
	}
	if p.Offset < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le décalage (offset) doit être positif ou nul.", nil)
	}
	return nil
}

// ProfileRepostItem associe les métadonnées d'une republication au post original hydraté.
type ProfileRepostItem struct {
	RepostID       int64                     `json:"repost_id"`
	OriginalPostID int64                     `json:"original_post_id"`
	RepostedAt     int64                     `json:"reposted_at"`
	Post           post_models.GetPostOutput `json:"post"`
}

// GetUserRepostsOutput représente la réponse paginée de l'onglet Reposts d'un profil.
type GetUserRepostsOutput struct {
	Items []ProfileRepostItem `json:"items"`
}

// Validate vérifie la cohérence de la réponse paginée.
func (p *GetUserRepostsOutput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La réponse de lecture des republications est nulle.", nil)
	}
	return nil
}
