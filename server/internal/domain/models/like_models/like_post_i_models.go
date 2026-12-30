package like_models

import "github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"

// LikePostInput centralise toute la donnée de l'action.
type LikePostInput struct {
	PostID           int64  `json:"post_id" binding:"required"`
	Action           string `json:"action" binding:"required,oneof=like unlike"`
	ViaRepostID      *int64 `json:"via_repost_id,omitempty"`
	ClientMutationID string `json:"client_mutation_id,omitempty"`
}

// Validate vérifie l'identifiant du post, l'action demandée et l'éventuel via_repost_id.
func (p *LikePostInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload de like de publication est nul.", nil)
	}
	if p.PostID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de la publication doit être strictement positif.", nil)
	}
	if p.Action != "like" && p.Action != "unlike" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'action doit valoir 'like' ou 'unlike'.", nil)
	}
	if p.ViaRepostID != nil && *p.ViaRepostID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de republication (via_repost_id) doit être strictement positif.", nil)
	}
	return nil
}
