package watermarkcodec

import (
	"bytes"
	"encoding/hex"
	"image"
	"image/color"
	"testing"

	"github.com/gen2brain/avif"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Exact same cross-module golden vectors tested in serverless/watermark/internal/codec/codec_test.go.
var crossModuleGoldenVectors = []struct {
	watermarkID int64
	expectedHex string
}{
	{1, "4e57200000000000000013d89a6c3ffb"},
	{42, "4e572000000000000002aec74483c509"},
	{1024, "4e57200000000000004006e88519f2a5"},
	{9876543210123456, "4e572002316a9e9a5f0c00d4312951ed"},
	{MaxWatermarkID, "4e5721fffffffffffffffe0694a2eb3a"},
}

func TestWatermarkCodec_CrossModuleGoldenVectors(t *testing.T) {
	for _, tc := range crossModuleGoldenVectors {
		frame, err := EncodeFrame(tc.watermarkID)
		require.NoError(t, err)
		assert.Equal(t, tc.expectedHex, hex.EncodeToString(frame[:]), "cross-module golden mismatch for wid=%d", tc.watermarkID)

		decoded, err := DecodeFrame(frame)
		require.NoError(t, err)
		assert.Equal(t, tc.watermarkID, decoded.WatermarkID)
		assert.Equal(t, FrameVersionV2, decoded.Version)
		assert.Equal(t, 0, decoded.CorrectedBits)
	}
}

func TestWatermarkCodec_BCH5ErrorCorrectionAndAVIFRoundtrip(t *testing.T) {
	wid := int64(9876543210123456)
	bits, err := EncodeFrameBits(wid)
	require.NoError(t, err)

	// Correct 5 bit errors simultaneously
	corrupted := bits
	for _, pos := range []int{0, 24, 61, 90, 125} {
		corrupted[pos] ^= 1
	}
	decoded, err := DecodeFrameBits(corrupted)
	require.NoError(t, err)
	assert.Equal(t, wid, decoded.WatermarkID)
	assert.Equal(t, 5, decoded.CorrectedBits)

	// AVIF embed/extract roundtrip
	src := image.NewRGBA(image.Rect(0, 0, 128, 128))
	for y := 0; y < 128; y++ {
		for x := 0; x < 128; x++ {
			src.SetRGBA(x, y, color.RGBA{
				R: uint8(170 + (x % 20)),
				G: uint8(80 + (y % 20)),
				B: uint8(50 + ((x + y) % 15)),
				A: 255,
			})
		}
	}
	wmImg, err := EmbedWatermarkID(src, wid)
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, avif.Encode(&buf, wmImg, avif.Options{Quality: 70, Speed: 6}))
	decImg, err := avif.Decode(bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)

	extracted, err := ExtractWatermarkID(decImg)
	require.NoError(t, err)
	assert.Equal(t, wid, extracted.WatermarkID)
}
