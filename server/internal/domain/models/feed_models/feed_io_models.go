package feed_models

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// GetFeedInput valide la requête de scroll ou de refresh
type GetFeedInput struct {
	Force         bool `json:"force" form:"force"` // Détecté via le suffixe /force, query param ?force=true, ou champ JSON
	LastSeenIndex int  `json:"last_seen_index" form:"last_seen_index,default=0"`
	Lang          int  `json:"lang,omitempty" form:"lang"` // Code langue optionnel (0=fr, 1=en, ... ; -1 ou omis => défaut plateforme)
}

// Validate vérifie la validité de l'index de pagination et de la langue du fil d'actualité.
func (p *GetFeedInput) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Les paramètres de récupération du fil d'actualité sont nuls.", nil)
	}
	if p.LastSeenIndex < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'index de pagination (last_seen_index) doit être positif ou nul.", nil)
	}
	if p.Lang != variables.LangLegacyUnknown && !variables.IsSupportedLanguage(p.Lang) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La langue demandée est invalide.", nil)
	}
	return nil
}

// FeedItem structure chaque élément du Feed en deux blocs distincts :
// la publication originale hydratée (`post`) et son contexte de republication agrégé (`repost_context`).
type FeedItem struct {
	Post          post_models.GetPostOutput    `json:"post"`
	RepostContext *repost_models.RepostContext `json:"repost_context,omitempty"`
}

// GetFeedOutput est la réponse riche renvoyée au client mobile
type GetFeedOutput struct {
	Status        string     `json:"status"`          // Message de confirmation
	ActiveFeed    string     `json:"active_feed"`     // Indique "A", "B", ou "C"
	LastSeenIndex int        `json:"last_seen_index"` // Le nouveau curseur du client
	Posts         []FeedItem `json:"posts"`           // La donnée riche (Hydratée, signée, filtrée, avec repost_context)
}
