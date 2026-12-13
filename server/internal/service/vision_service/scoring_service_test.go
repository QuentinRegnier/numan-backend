package vision_service_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
)

func TestComputeLineageScore_OrderingAndBounds(t *testing.T) {
	exact := vision_service.ComputeLineageScore(vision_models.VisualMatchEvidence{
		ExactSHA256Match:   true,
		PDQHammingDistance: 0,
	})
	assert.Equal(t, 1.0, exact)

	strongRANSAC := vision_service.ComputeLineageScore(vision_models.VisualMatchEvidence{
		PDQHammingDistance: -1,
		ORBMatchedPoints:   55,
		RANSACInliers:      35,
		RANSACInlierRatio:  0.70,
		HomographyScore:    0.85,
		HomographyValid:    true,
	})
	orbOnlyNoRANSAC := vision_service.ComputeLineageScore(vision_models.VisualMatchEvidence{
		PDQHammingDistance: -1,
		ORBMatchedPoints:   80,
		HomographyValid:    false,
	})
	weakNoise := vision_service.ComputeLineageScore(vision_models.VisualMatchEvidence{
		PDQHammingDistance: -1,
		ORBMatchedPoints:   8,
		HomographyValid:    false,
	})

	assert.Greater(t, strongRANSAC, orbOnlyNoRANSAC)
	assert.LessOrEqual(t, orbOnlyNoRANSAC, 0.65)
	assert.Greater(t, orbOnlyNoRANSAC, weakNoise)
	assert.Greater(t, weakNoise, 0.0)
}

func TestApplyVisionThresholdsFromEnv(t *testing.T) {
	origPDQ := variables.VisionPDQStrongThreshold
	origRANSAC := variables.VisionRANSACReprojThreshold
	defer func() {
		variables.VisionPDQStrongThreshold = origPDQ
		variables.VisionRANSACReprojThreshold = origRANSAC
	}()

	t.Setenv("VISION_PDQ_STRONG_THRESHOLD", "28")
	t.Setenv("VISION_RANSAC_REPROJ_THRESHOLD", "4.5")
	vision_service.ApplyVisionThresholdsFromEnv()

	assert.Equal(t, 28, variables.VisionPDQStrongThreshold)
	assert.Equal(t, 4.5, variables.VisionRANSACReprojThreshold)
}
