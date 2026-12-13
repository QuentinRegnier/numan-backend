package vision_service

import (
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ComputeLineageScore calcule un score normalisé [0.0 .. 1.0] de filiation visuelle
// combinant SHA-256 exact, distance de Hamming PDQ, descripteurs ORB et vérification géométrique RANSAC.
// Il pénalise explicitement une homographie dégénérée/invalide pour limiter les faux positifs sémantiques.
func ComputeLineageScore(ev vision_models.VisualMatchEvidence) float64 {
	if ev.ExactSHA256Match {
		return 1.0
	}

	var pdqScore float64
	if ev.PDQHammingDistance >= 0 && ev.PDQHammingDistance <= 256 {
		// Distance 0 -> 1.0, distance 31 -> ~0.82, distance 63 -> ~0.55, distance >= 128 -> 0.0
		pdqScore = math.Max(0.0, 1.0-float64(ev.PDQHammingDistance)/128.0)
	}

	var orbScore float64
	if ev.ORBMatchedPoints > 0 {
		// Saturation douce autour de 80 points ORB matchés
		orbScore = math.Min(1.0, float64(ev.ORBMatchedPoints)/80.0)
	}

	var ransacScore float64
	if ev.HomographyValid && ev.RANSACInliers > 0 {
		strongMin := float64(max(variables.VisionRANSACMinInliersStrong, 1))
		inlierFactor := math.Min(1.0, float64(ev.RANSACInliers)/strongMin)
		geomScore := ev.HomographyScore
		if geomScore <= 0 {
			geomScore = 0.5*inlierFactor + 0.5*math.Min(1.0, ev.RANSACInlierRatio)
		}
		ransacScore = math.Min(1.0, 0.5*inlierFactor+0.5*geomScore)
	}

	// Fusion pondérée : une preuve géométrique RANSAC valide ou un PDQ très proche domine.
	combined := math.Max(pdqScore*0.92, ransacScore*0.95)
	if pdqScore > 0 && ransacScore > 0 {
		combined = math.Min(0.99, 0.45*pdqScore+0.55*ransacScore)
	} else if combined == 0 && orbScore > 0 {
		// ORB seul sans validation RANSAC est plafonné à 0.65 (jamais auto-strong sans géométrie)
		combined = orbScore * 0.65
	}

	// Arrondi propre à 4 décimales
	return math.Round(combined*10000) / 10000
}

// ApplyVisionThresholdsFromEnv applique les surcharges optionnelles de calibration empirique
// depuis les variables d'environnement (utile pour le benchmark et le déploiement K8s).
func ApplyVisionThresholdsFromEnv() {
	if v, ok := parseEnvInt("VISION_PDQ_STRONG_THRESHOLD"); ok && v >= 0 && v <= 256 {
		variables.VisionPDQStrongThreshold = v
	}
	if v, ok := parseEnvInt("VISION_PDQ_PROBABLE_THRESHOLD"); ok && v >= 0 && v <= 256 {
		variables.VisionPDQProbableThreshold = v
	}
	if v, ok := parseEnvInt("VISION_ORB_MAX_KEYPOINTS"); ok && v >= 100 && v <= 5000 {
		variables.VisionORBMaxKeypoints = v
	}
	if v, ok := parseEnvFloat("VISION_ORB_LOWE_RATIO"); ok && v > 0 && v < 1 {
		variables.VisionORBLoweRatio = v
	}
	if v, ok := parseEnvInt("VISION_ORB_MIN_MATCHED_PROBABLE"); ok && v > 0 {
		variables.VisionORBMinMatchedPointsProbable = v
	}
	if v, ok := parseEnvInt("VISION_ORB_MIN_MATCHED_REVIEW"); ok && v > 0 {
		variables.VisionORBMinMatchedPointsReview = v
	}
	if v, ok := parseEnvInt("VISION_RANSAC_MIN_INLIERS_STRONG"); ok && v > 0 {
		variables.VisionRANSACMinInliersStrong = v
	}
	if v, ok := parseEnvInt("VISION_RANSAC_MIN_INLIERS_PROBABLE"); ok && v > 0 {
		variables.VisionRANSACMinInliersProbable = v
	}
	if v, ok := parseEnvFloat("VISION_RANSAC_REPROJ_THRESHOLD"); ok && v > 0 {
		variables.VisionRANSACReprojThreshold = v
	}
	if v, ok := parseEnvInt("VISION_RANSAC_MAX_CANDIDATES"); ok && v > 0 {
		variables.VisionRANSACMaxCandidates = v
	}
}

func parseEnvInt(name string) (int, bool) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.Atoi(raw)
	return v, err == nil
}

func parseEnvFloat(name string) (float64, bool) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	return v, err == nil
}
