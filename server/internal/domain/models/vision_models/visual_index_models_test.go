package vision_models_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/require"
)

func TestMediaVisualIndexPayload_Validate(t *testing.T) {
	validSHA := strings.Repeat("a0", 32)
	validPDQ := bytes.Repeat([]byte{0x5a}, 32)
	valid := func() vision_models.MediaVisualIndexPayload {
		return vision_models.MediaVisualIndexPayload{
			BlobID:            101,
			SHA256:            validSHA,
			PDQHash:           validPDQ,
			PDQQuality:        92,
			AlgoVersion:       "pdq-v1",
			IndexStatus:       variables.VisualIndexStatusIndexed,
			ORBKeypointsCount: 512,
			RetryCount:        0,
			UpdatedAt:         1700000000000,
		}
	}

	p := valid()
	require.NoError(t, p.Validate())

	var nilPtr *vision_models.MediaVisualIndexPayload
	require.Error(t, nilPtr.Validate())

	cases := []struct {
		name   string
		mutate func(*vision_models.MediaVisualIndexPayload)
	}{
		{"zero_blob_id", func(m *vision_models.MediaVisualIndexPayload) { m.BlobID = 0 }},
		{"bad_sha256", func(m *vision_models.MediaVisualIndexPayload) { m.SHA256 = "short" }},
		{"bad_pdq_length", func(m *vision_models.MediaVisualIndexPayload) { m.PDQHash = []byte{1, 2, 3} }},
		{"pdq_quality_negative", func(m *vision_models.MediaVisualIndexPayload) { m.PDQQuality = -1 }},
		{"pdq_quality_over_100", func(m *vision_models.MediaVisualIndexPayload) { m.PDQQuality = 101 }},
		{"empty_algo_version", func(m *vision_models.MediaVisualIndexPayload) { m.AlgoVersion = "  " }},
		{"invalid_status", func(m *vision_models.MediaVisualIndexPayload) { m.IndexStatus = 99 }},
		{"negative_orb_keypoints", func(m *vision_models.MediaVisualIndexPayload) { m.ORBKeypointsCount = -5 }},
		{"negative_retry_count", func(m *vision_models.MediaVisualIndexPayload) { m.RetryCount = -1 }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := valid()
			tc.mutate(&m)
			require.Error(t, m.Validate())
		})
	}
}
