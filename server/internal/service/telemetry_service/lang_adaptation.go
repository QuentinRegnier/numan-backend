package telemetry_service

import (
	"math"
	"sort"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # MULTI-LANGUES ADAPTATIF — MOTEUR D'APPRENTISSAGE DE LA JAUGE LINGUISTIQUE
// ############################################################################

// InitDefaultLangWeights initialise la jauge linguistique au Cold Start :
// - MultiLangPrimaryDefaultWeight (90%) sur la langue principale choisie par l'utilisateur
// - Les 10% restants répartis équitablement sur TOUTES les autres langues supportées par la plateforme.
func InitDefaultLangWeights(primaryLang int) map[int]float64 {
	return user_settings_models.DefaultLangWeights(primaryLang)
}

// NormalizeLangWeights filtre les langues invalides ou éteintes (< 0.5%) et renormalise la somme à 1.0.
// Toutes les langues actives restent conservées dans le profil télémétrique pour permettre l'apprentissage EMA ;
// le plafonnement à MultiLangMaxActiveLanguages (3) s'applique à la lecture Redis dans algorithm_service.
func NormalizeLangWeights(weights map[int]float64, primaryLang int) map[int]float64 {
	normPrimary := variables.NormalizeLangForCache(primaryLang)
	if len(weights) == 0 {
		return InitDefaultLangWeights(normPrimary)
	}

	type langEntry struct {
		lang   int
		weight float64
	}
	entries := make([]langEntry, 0, len(weights))
	for lang, w := range weights {
		if !variables.IsSupportedLanguage(lang) || math.IsNaN(w) || math.IsInf(w, 0) || w <= 0 {
			continue
		}
		if lang != normPrimary && w < 0.005 {
			continue
		}
		entries = append(entries, langEntry{lang: lang, weight: w})
	}

	if len(entries) == 0 {
		return map[int]float64{normPrimary: 1.0}
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].weight == entries[j].weight {
			return entries[i].lang < entries[j].lang
		}
		return entries[i].weight > entries[j].weight
	})

	var total float64
	for _, e := range entries {
		total += e.weight
	}
	if total <= 1e-12 {
		return map[int]float64{normPrimary: 1.0}
	}

	normalized := make(map[int]float64, len(entries))
	for _, e := range entries {
		normalized[e.lang] = e.weight / total
	}
	return normalized
}

// UpdateLangWeightsFromEvent ajuste la jauge linguistique en réponse à un signal télémétrique :
// - Lecture cognitive (>= 1500ms ou clic/deep_scroll/profile_visit) : EMA +alpha vers postLang
// - Ghost scroll (< 500ms sans interaction) sur une langue secondaire : malus -beta transféré vers primaryLang.
func UpdateLangWeightsFromEvent(
	current map[int]float64,
	primaryLang int,
	postLang int,
	isCognitive bool,
	isGhostSkip bool,
) map[int]float64 {
	normPrimary := variables.NormalizeLangForCache(primaryLang)
	updated := make(map[int]float64, len(current)+1)
	if len(current) == 0 {
		for k, v := range InitDefaultLangWeights(normPrimary) {
			updated[k] = v
		}
	} else {
		for k, v := range current {
			if variables.IsSupportedLanguage(k) && v > 0 {
				updated[k] = v
			}
		}
	}

	if !variables.IsSupportedLanguage(postLang) {
		return NormalizeLangWeights(updated, normPrimary)
	}

	if isCognitive {
		alpha := variables.MultiLangLearningAlpha
		//noinspection GoBoolExpressions
		if alpha <= 0 || alpha >= 1.0 {
			alpha = 0.01
		}
		for lang := range updated {
			updated[lang] *= (1.0 - alpha)
		}
		updated[postLang] += alpha
	} else if isGhostSkip && postLang != normPrimary {
		beta := variables.MultiLangSkipPenaltyBeta
		//noinspection GoBoolExpressions
		if beta <= 0 || beta >= 1.0 {
			beta = 0.005
		}
		if cur, exists := updated[postLang]; exists && cur > 0 {
			delta := math.Min(cur, beta)
			updated[postLang] = cur - delta
			updated[normPrimary] += delta
		}
	}

	return NormalizeLangWeights(updated, normPrimary)
}
