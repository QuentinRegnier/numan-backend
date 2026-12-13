package repost_models

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// CreateRepostInput représente la requête JSON de création d'une republication.
// PostID peut correspondre soit au post original, soit à un repost existant (résolution racine anti-chaîne).
type CreateRepostInput struct {
	PostID int64 `json:"post_id" binding:"required"`
}

// Validate vérifie les invariants de la requête de création de republication.
func (p *CreateRepostInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La requête de republication est nulle.", nil)
	}
	if p.PostID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de la publication à republier doit être strictement positif.", nil)
	}
	return nil
}

// CreateRepostOutput représente la réponse légère renvoyée au client après création d'une republication.
type CreateRepostOutput struct {
	RepostID       int64 `json:"repost_id"`
	OriginalPostID int64 `json:"original_post_id"`
	CreatedAt      int64 `json:"created_at"`
}

// Validate vérifie la validité de la réponse de création de republication.
func (p *CreateRepostOutput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La réponse de republication est nulle.", nil)
	}
	if p.RepostID <= 0 || p.OriginalPostID <= 0 || p.CreatedAt <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La réponse de republication contient des identifiants invalides.", nil)
	}
	return nil
}
