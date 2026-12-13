package repost_models

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// DeleteRepostInput représente la requête JSON d'annulation/suppression d'une republication.
// PostID peut correspondre soit au post original, soit à l'identifiant du repost (résolu sur la racine).
type DeleteRepostInput struct {
	PostID int64 `json:"post_id" binding:"required"`
}

// Validate vérifie les invariants de la requête de suppression de republication.
func (p *DeleteRepostInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La requête de suppression de republication est nulle.", nil)
	}
	if p.PostID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de la publication doit être strictement positif.", nil)
	}
	return nil
}
