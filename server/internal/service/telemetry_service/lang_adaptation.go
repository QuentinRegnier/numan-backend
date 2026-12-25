package telemetry_service

import (
	"math"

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

// normalizeLangWeightsInPlace filtre les langues invalides ou éteintes (< 0.5%) et renormalise la somme à 1.0 en place.
func normalizeLangWeightsInPlace(weights map[int]float64, normPrimary int) map[int]float64 {
	if len(weights) == 0 {
		return InitDefaultLangWeights(normPrimary)
	}

	var total float64
	for lang, w := range weights {
		if !variables.IsSupportedLanguage(lang) || math.IsNaN(w) || math.IsInf(w, 0) || w <= 0 || (lang != normPrimary && w < 0.005) {
			delete(weights, lang)
			continue
		}
		total += w
	}

	if len(weights) == 0 || total <= 1e-12 {
		clear(weights)
		weights[normPrimary] = 1.0
		return weights
	}

	invTotal := 1.0 / total
	for lang, w := range weights {
		weights[lang] = w * invTotal
	}
	return weights
}

// applyLangWeightEventInPlace applique un signal télémétrique sur une map de travail existante sans réallouer.
func applyLangWeightEventInPlace(
	updated map[int]float64,
	normPrimary int,
	postLang int,
	isCognitive bool,
	isGhostSkip bool,
) map[int]float64 {
	if len(updated) == 0 {
		updated = InitDefaultLangWeights(normPrimary)
	} else {
		for k, v := range updated {
			if !variables.IsSupportedLanguage(k) || v <= 0 {
				delete(updated, k)
			}
		}
	}

	if !variables.IsSupportedLanguage(postLang) {
		return normalizeLangWeightsInPlace(updated, normPrimary)
	}

	if isCognitive {
		alpha := variables.MultiLangLearningAlpha
		//noinspection GoBoolExpressions
		if alpha <= 0 || alpha >= 1.0 {
			alpha = 0.01
		}
		scale := 1.0 - alpha
		for lang := range updated {
			updated[lang] *= scale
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

	return normalizeLangWeightsInPlace(updated, normPrimary)
}

// NormalizeLangWeights filtre les langues invalides ou éteintes (< 0.5%) et renormalise la somme à 1.0.
// Toutes les langues actives restent conservées dans le profil télémétrique pour permettre l'apprentissage EMA ;
// le plafonnement à MultiLangMaxActiveLanguages (3) s'applique à la lecture Redis dans algorithm_service.
func NormalizeLangWeights(weights map[int]float64, primaryLang int) map[int]float64 {
	normPrimary := variables.NormalizeLangForCache(primaryLang)
	if len(weights) == 0 {
		return InitDefaultLangWeights(normPrimary)
	}

	normalized := make(map[int]float64, len(weights))
	for lang, w := range weights {
		if !variables.IsSupportedLanguage(lang) || math.IsNaN(w) || math.IsInf(w, 0) || w <= 0 {
			continue
		}
		if lang != normPrimary && w < 0.005 {
			continue
		}
		normalized[lang] = w
	}

	return normalizeLangWeightsInPlace(normalized, normPrimary)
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
	var updated map[int]float64
	if len(current) == 0 {
		updated = InitDefaultLangWeights(normPrimary)
	} else {
		updated = make(map[int]float64, len(current)+1)
		for k, v := range current {
			if variables.IsSupportedLanguage(k) && v > 0 {
				updated[k] = v
			}
		}
	}

	return applyLangWeightEventInPlace(updated, normPrimary, postLang, isCognitive, isGhostSkip)
}
