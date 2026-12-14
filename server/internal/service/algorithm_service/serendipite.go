package algorithm_service

import "math"

// ############################################################################
// # LA VAGUE DE DOPAMINE (Gradient Modulé Mathématiquement)
// ############################################################################

// DopamineWave modélise le gradient de dopamine (exigence d'affinité à la position x).
// Retourne une valeur comprise entre 0.01 et 1.0 :
// - Proche de 1 (Hook initial #0..#9 et Pics de Dirac) : exige un "Banger" très pertinent.
// - Zone plateau (~0.40-0.60) : ouvre la porte à l'exploration et à la découverte.
func DopamineWave(indexScroll float64) float64 {
	return dopamineWave(indexScroll)
}

func dopamineWave(indexScroll float64) float64 {
	if indexScroll < 0 {
		return 0.0
	}

	// TABLE DE MIXAGE DES FRÉQUENCES
	const (
		BasePlateau          = 0.42 // S_plat : Seuil de stabilisation de la pertinence sur le plateau
		DecaySpeed           = 0.06 // lambda : Descente douce après le Hook initial (#0..#9 très haut)
		InitialAmplitude     = 0.12 // A_debut : Faible bruit au tout début pour préserver le Hook à 88-100%
		ResidualAmplitude    = 0.18 // A_plat : Oscillation organique sur le plateau (~0.24 à ~0.60)
		NervousnessDecay     = 0.05 // nu : Transition entre amplitude initiale et amplitude plateau
		JackpotPower         = 0.55 // P_jackpot : Pics de Dirac ramenant l'affinité vers ~0.90-1.00
		JackpotFrequency     = 18.0 // K : Demi-période moyenne des pics de Dirac (visibles dès la page 1)
		TimeDistortionGamma  = 2.2  // gamma : Distorsion de phase (pics a-périodiques imprévisibles)
		PhaseDistortionDelta = 12.0 // delta : Vitesse de variation de la distorsion de phase
		SpikeSharpness       = 30.0 // p : Finesse de l'aiguille de Dirac (doit être pair)
		FloorSafety          = 0.01 // epsilon : Plancher de sécurité infrastructurel
	)

	// 1. Enveloppe de Base E(x) (L'attraction vers le plateau de 35% de pertinence)
	baseEnvelope := BasePlateau + (1.0-BasePlateau)*math.Exp(-DecaySpeed*indexScroll)

	// 2. Onde Complexe Psi(x) (Combinaison de sinus sur des nombres irrationnels pour éviter les patterns)
	complexWave := (math.Sin(math.Sqrt2*indexScroll) + math.Sin(math.Pi*indexScroll) + math.Sin(math.E*indexScroll)) / 3.0

	// 3. Chaos Modulé Omega(x) (L'amplitude du chaos diminue doucement avec le scroll)
	modulatedChaos := (ResidualAmplitude + (InitialAmplitude-ResidualAmplitude)*math.Exp(-NervousnessDecay*indexScroll)) * complexWave

	// 4. Distorsion de Phase Phi(x) (La distance entre les jackpots n'est jamais la même)
	phaseDistortion := TimeDistortionGamma * math.Sin((indexScroll*math.Sqrt2)/PhaseDistortionDelta)

	// 5. Pics de Jackpot J(x) (L'injection massive et brutale d'un contenu excellent)
	cosValue := math.Cos((indexScroll*math.Pi)/JackpotFrequency + phaseDistortion)
	var jackpotSpike = 0.0
	if cosValue > 0 {
		jackpotSpike = JackpotPower * math.Pow(cosValue, SpikeSharpness)
	}

	// 6. Assemblage Final
	finalWaveValue := baseEnvelope + modulatedChaos + jackpotSpike

	// Clamping final (Sécurité Mathématique)
	if finalWaveValue < FloorSafety {
		return FloorSafety
	}
	if finalWaveValue > 1.0 {
		return 1.0
	}

	return finalWaveValue
}
