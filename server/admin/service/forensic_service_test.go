package service

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/watermarkcodec"
	"github.com/gen2brain/avif"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractAndResolveForensicData_V2BCH5WithDBEnrichment(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 128, 128))
	for y := 0; y < 128; y++ {
		for x := 0; x < 128; x++ {
			src.SetRGBA(x, y, color.RGBA{
				R: uint8(60 + (x % 20)),
				G: uint8(130 + (y % 20)),
				B: uint8(200 - ((x + y) % 15)),
				A: 255,
			})
		}
	}

	const canonicalID = int64(9876543210123456)
	wmImg, err := watermarkcodec.EmbedWatermarkID(src, canonicalID)
	require.NoError(t, err)

	var avifBuf bytes.Buffer
	require.NoError(t, avif.Encode(&avifBuf, wmImg, avif.Options{Quality: 70, Speed: 6}))

	lookup := func(_ context.Context, wid int64) (watermark_models.WatermarkDeliveryRecord, error) {
		assert.Equal(t, canonicalID, wid)
		return watermark_models.WatermarkDeliveryRecord{
			WatermarkID:        wid,
			MediaID:            5001,
			MediaVersionOrETag: "v1:1760000000000",
			AuthorID:           42,
			RecipientID:        105,
			ContextType:        watermark_models.ContextTypePost,
			ContextID:          8899,
			IssuedAtMs:         1760000000000,
			RenderedAtMs:       1760000005000,
			Status:             watermark_models.DeliveryStatusRendered,
			DatacenterID:       "fr-par",
		}, nil
	}

	report, err := ExtractAndResolveForensicData(context.Background(), avifBuf.Bytes(), lookup)
	require.NoError(t, err)
	assert.Equal(t, 2, report.FormatVersion)
	assert.False(t, report.Legacy)
	assert.Equal(t, canonicalID, report.WatermarkID)
	assert.Equal(t, int64(5001), report.MediaID)
	assert.Equal(t, "42", report.OriginalAuthorID)
	assert.Equal(t, "8899", report.PostID)
	assert.Equal(t, "105", report.CulpritID)
	assert.Equal(t, "fr-par", report.DatacenterID)
}

func TestParseLegacyWatermark_V1MigrationCompatibility(t *testing.T) {
	report, err := parseLegacyWatermark("A:42|P:8899|R:105|T:1715152800")
	require.NoError(t, err)
	assert.Equal(t, "42", report.OriginalAuthorID)
	assert.Equal(t, "8899", report.PostID)
	assert.Equal(t, "105", report.CulpritID)
	assert.Equal(t, int64(1715152800), report.LeakTimestamp.Unix())
}
