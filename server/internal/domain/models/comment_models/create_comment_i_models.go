package comment_models

import (
	"strings"
	"unicode/utf8"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

type CreateCommentInput struct {
	PostID      int64  `json:"post_id" binding:"required"`
	Content     string `json:"content" binding:"required,max=2200"`
	ViaRepostID *int64 `json:"via_repost_id,omitempty"`
}

// Validate vérifie les contraintes métier de création d'un commentaire.
func (p *CreateCommentInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload de création de commentaire est nul.", nil)
	}
	if p.PostID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de la publication doit être strictement positif.", nil)
	}
	trimmed := strings.TrimSpace(p.Content)
	if trimmed == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le commentaire ne peut pas être vide.", nil)
	}
	if utf8.RuneCountInString(trimmed) > 2200 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le commentaire ne peut pas dépasser 2200 caractères.", nil)
	}
	if p.ViaRepostID != nil && *p.ViaRepostID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de republication (via_repost_id) doit être strictement positif.", nil)
	}
	return nil
}
