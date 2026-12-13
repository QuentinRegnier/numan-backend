package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadCorpusDataset_NamingConventionAndEvaluation(t *testing.T) {
	tmp := t.TempDir()
	files := []string{
		"00_originals/img_001.jpg",
		"05_screen_capture_and_photo/img_001__photo_ecran.jpg",
		"06_blur_noise_glare_moire/img_001__flou.jpg",
		"99_hard_negatives/neg_001__same_scene.jpg",
	}
	for _, f := range files {
		full := filepath.Join(tmp, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte("stub"), 0o644))
	}

	ds, err := LoadCorpusDataset(tmp, "")
	require.NoError(t, err)
	assert.Len(t, ds.Images, 4)
	assert.Len(t, ds.Originals, 1)
	assert.Len(t, ds.ByGroup["img_001"], 3) // originale + photo_ecran + flou liées dans le même groupe

	origID := ds.Originals[0].ID
	var photoEcranID, flouID, negID int64
	for _, img := range ds.Images {
		switch img.Family {
		case "05_screen_capture_and_photo":
			photoEcranID = img.ID
		case "06_blur_noise_glare_moire":
			flouID = img.ID
		case "99_hard_negatives":
			negID = img.ID
		}
	}

	pairs := []PairEvaluation{
		// Photo d'écran : PDQ échoue (distance 92), ORB + RANSAC réussissent
		{
			QueryID:  origID,
			TargetID: photoEcranID,
			Evidence: vision_models.VisualMatchEvidence{
				PDQHammingDistance: 92,
				ORBMatchedPoints:   48,
				RANSACInliers:      28,
				RANSACInlierRatio:  0.65,
				HomographyValid:    true,
			},
		},
		// Flou : PDQ proche (20) + ORB/RANSAC ok
		{
			QueryID:  origID,
			TargetID: flouID,
			Evidence: vision_models.VisualMatchEvidence{
				PDQHammingDistance: 20,
				ORBMatchedPoints:   40,
				RANSACInliers:      22,
				RANSACInlierRatio:  0.60,
				HomographyValid:    true,
			},
		},
		// Hard negative : faux positif ORB brut (35 points), mais rejeté par RANSAC (homographie invalide)
		{
			QueryID:  origID,
			TargetID: negID,
			Evidence: vision_models.VisualMatchEvidence{
				PDQHammingDistance: 85,
				ORBMatchedPoints:   35,
				RANSACInliers:      4,
				RANSACInlierRatio:  0.11,
				HomographyValid:    false,
			},
		},
	}

	mPDQ := EvaluatePipeline(PipelinePDQOnly, ds, pairs, []float64{2.0}, 32, 12.0)
	assert.Equal(t, 0.5, mPDQ.Recall) // Rate la photo d'écran
	assert.Equal(t, 0, mPDQ.FalsePositives)

	mORB := EvaluatePipeline(PipelineORBOnly, ds, pairs, []float64{5.0}, 52000, 12.0)
	assert.Equal(t, 1.0, mORB.Recall)
	assert.Equal(t, 1, mORB.HardNegativeFP) // Faux positif sur le hard negative sans RANSAC

	mFull := EvaluatePipeline(PipelinePDQORBRANSAC, ds, pairs, []float64{8.5}, 52032, 12.0)
	assert.Equal(t, 1.0, mFull.Recall)
	assert.Equal(t, 1.0, mFull.Precision)
	assert.Equal(t, 0, mFull.HardNegativeFP) // RANSAC rejette le hard negative !

	md := RenderMarkdownReport(BenchmarkReport{
		CorpusImagesCount:  len(ds.Images),
		OriginalsCount:     len(ds.Originals),
		HardNegativesCount: 1,
		Pipelines:          []PipelineMetrics{mPDQ, mORB, mFull},
	})
	assert.Contains(t, md, "pdq_orb_ransac")
	assert.Contains(t, md, "05_screen_capture_and_photo")
}
