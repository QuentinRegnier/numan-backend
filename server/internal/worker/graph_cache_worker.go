package worker

import (
	"context"
	json "github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # WORKER : GRAPH CACHE (ÉMERGENCE COLLECTIVE & SÉMANTIQUE)
// ############################################################################

// handleGraphUpdate intercepte les événements asynchrones de création de posts
// pour tisser le graphe relationnel de tags (Co-occurrences) basé sur la chaîne de Markov.
func handleGraphUpdate(ctx context.Context, events []redis.AsyncEvent) {
	for _, evt := range events {

		// ── ÉTAPE 1 : FILTRAGE DES ÉVÉNEMENTS (UNIQUEMENT LES CRÉATIONS) ────────
		if evt.Type == redis.EntityPost && evt.Action == redis.ActionCreate {

			// Sérialisation inverse du payload générique vers le modèle Post
			jsonBytes, errMarshal := json.Marshal(evt.Payload)
			if errMarshal != nil {
				numan_log.Error(ctx).Err(errMarshal).Worker("graph_cache").PostID(evt.ID).Msg("graph_post_payload_marshal_failed")
				continue
			}

			var post post_models.PostPayload
			if errUnmarshal := json.Unmarshal(jsonBytes, &post); errUnmarshal != nil {
				numan_log.Error(ctx).Err(errUnmarshal).Worker("graph_cache").PostID(evt.ID).Msg("graph_post_payload_unmarshal_failed")
				continue
			}
			if post.Visibility != variables.PostVisibilityAll {
				continue // P0 Isolation : Seuls les posts strictement publics (visibility == 0) alimentent le graphe sémantique public
			}

			// ── ÉTAPE 2 : FUSION DES TAGS DIRECTS ET INDIRECTS ──────────────────
			// On combine les hashtags écrits par l'auteur et ceux ajoutés par la communauté
			// dans les commentaires pour créer un contexte sémantique riche.
			allTags := append(post.Hashtags, post.IndirectHashtags...)

			// Il faut au moins 2 tags pour créer un segment (une arête) dans le graphe
			if len(allTags) > 1 {

				// ── ÉTAPE 3 : FILTRAGE SÉMANTIQUE DU BRUIT ──────────────────────
				semanticTags := filterSemanticTags(allTags)

				// ── ÉTAPE 4 : MISE À JOUR DU GRAPHE DE CO-OCCURRENCES (L1) ──────
				if len(semanticTags) > 1 {
					cache_service.UpdateTagCooccurrences(ctx, semanticTags, post.CreatedAt, post.Lang)
				}
			}
		}
	}
}

// filterSemanticTags nettoie la liste des tags pour ne conserver que la matière
// sémantique utile au graphe de Markov. Elle exclut notamment les auto-tags d'utilisateurs.
func filterSemanticTags(tags []string) []string {
	semantic := make([]string, 0, len(tags))

	for _, t := range tags {
		// Exclusion des tags trop courts ou des tags d'identification d'utilisateurs
		if len(t) > variables.GraphTagMinLength && t[:len(variables.GraphUserTagPrefix)] == variables.GraphUserTagPrefix {
			continue
		}
		semantic = append(semantic, t)
	}

	return semantic
}
