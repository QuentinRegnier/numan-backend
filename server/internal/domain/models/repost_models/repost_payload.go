package repost_models

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// RepostPayload représente un alias léger de republication (zéro duplication du contenu original).
// Correspond au schéma PostgreSQL content.reposts et MongoDB content.reposts.
type RepostPayload struct {
	ID             int64  `bson:"id" json:"id" msgpack:"id"`
	UserID         int64  `bson:"user_id" json:"user_id" msgpack:"user_id"`
	OriginalPostID int64  `bson:"original_post_id" json:"original_post_id" msgpack:"original_post_id"`
	CreatedAt      int64  `bson:"created_at" json:"created_at" msgpack:"created_at"`
	DeletedAt      *int64 `bson:"deleted_at,omitempty" json:"deleted_at,omitempty" msgpack:"deleted_at,omitempty"`
}

// Validate vérifie les invariants métier d'un RepostPayload.
func (p *RepostPayload) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload de republication est nul.", nil)
	}
	if p.ID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de la republication doit être strictement positif.", nil)
	}
	if p.UserID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'utilisateur doit être strictement positif.", nil)
	}
	if p.OriginalPostID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de la publication originale doit être strictement positif.", nil)
	}
	if p.CreatedAt < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La date de création de la republication est invalide.", nil)
	}
	if p.DeletedAt != nil && *p.DeletedAt <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La date de suppression de la republication est invalide.", nil)
	}
	return nil
}

// RepostContext porte l'attribution de republication agrégée pour un élément du Feed.
type RepostContext struct {
	RepostID          int64   `json:"repost_id" msgpack:"repost_id"`
	RepostedByUserIDs []int64 `json:"reposted_by_user_ids" msgpack:"reposted_by_user_ids"`
	RepostedAt        int64   `json:"reposted_at" msgpack:"reposted_at"`
}

// Validate vérifie la cohérence d'un RepostContext.
func (c *RepostContext) Validate() error {
	if c == nil {
		return nil
	}
	if c.RepostID < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de republication est invalide.", nil)
	}
	if len(c.RepostedByUserIDs) == 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le contexte de republication doit contenir au moins un acteur.", nil)
	}
	for _, uid := range c.RepostedByUserIDs {
		if uid <= 0 {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Tous les identifiants d'acteurs doivent être strictement positifs.", nil)
		}
	}
	if c.RepostedAt < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'horodatage de republication est invalide.", nil)
	}
	return nil
}

// RepostIndexEntry représente une entrée légère stockée dans user_reposts_index (L1 ZSET).
type RepostIndexEntry struct {
	RepostID       int64 `json:"repost_id"`
	OriginalPostID int64 `json:"original_post_id"`
	CreatedAt      int64 `json:"created_at"`
}
