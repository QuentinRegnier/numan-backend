package telemetry_service

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
)

func TestLangAdaptation_InitNormalizeAndUpdate(t *testing.T) {
	// 1. Initialisation Cold Start : 90% FR + 10% répartis équitablement sur TOUTES les autres langues supportées
	w := InitDefaultLangWeights(variables.LangFR)
	assert.Len(t, w, len(variables.SupportedLanguageCodes))
	assert.InDelta(t, 0.90, w[variables.LangFR], 1e-6)
	expectedOther := 0.10 / float64(len(variables.SupportedLanguageCodes)-1)
	var sumInit float64
	for code, val := range w {
		sumInit += val
		if code != variables.LangFR {
			assert.InDelta(t, expectedOther, val, 1e-6)
		}
	}
	assert.InDelta(t, 1.0, sumInit, 1e-6)

	// 2. Lecture cognitive EN (+alpha) fait monter EN et baisser FR tout en gardant sum == 1.0
	wAfterEN := UpdateLangWeightsFromEvent(w, variables.LangFR, variables.LangEN, true, false)
	assert.Greater(t, wAfterEN[variables.LangEN], w[variables.LangEN])
	assert.Less(t, wAfterEN[variables.LangFR], w[variables.LangFR])
	var sumAfterEN float64
	for _, val := range wAfterEN {
		sumAfterEN += val
	}
	assert.InDelta(t, 1.0, sumAfterEN, 1e-6)

	// 3. Ghost-scroll sur une langue secondaire transfère -beta vers la langue principale
	wAfterSkip := UpdateLangWeightsFromEvent(wAfterEN, variables.LangFR, variables.LangEN, false, true)
	assert.Less(t, wAfterSkip[variables.LangEN], wAfterEN[variables.LangEN])
	assert.Greater(t, wAfterSkip[variables.LangFR], wAfterEN[variables.LangFR])

	// 4. Normalisation conserve toutes les langues >= 0.5% et garantit sum == 1.0
	raw := map[int]float64{
		variables.LangFR: 0.45,
		variables.LangES: 0.25,
		variables.LangEN: 0.20,
		variables.LangDE: 0.10,
	}
	norm := NormalizeLangWeights(raw, variables.LangFR)
	assert.Len(t, norm, 4)
	var sum float64
	for _, v := range norm {
		sum += v
	}
	assert.InDelta(t, 1.0, sum, 1e-6)
}
