package codec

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

// Cross-module golden vectors verified identically in server/internal/pkg/watermarkcodec/codec_test.go.
var goldenVectors = []struct {
	watermarkID int64
	expectedHex string
}{
	{1, "4e57200000000000000013d89a6c3ffb"},
	{42, "4e572000000000000002aec74483c509"},
	{1024, "4e57200000000000004006e88519f2a5"},
	{9876543210123456, "4e572002316a9e9a5f0c00d4312951ed"},
	{MaxWatermarkID, "4e5721fffffffffffffffe0694a2eb3a"},
}

func TestBCH5_GoldenVectors(t *testing.T) {
	for _, tc := range goldenVectors {
		frame, err := EncodeFrame(tc.watermarkID)
		require.NoError(t, err)
		assert.Equal(t, tc.expectedHex, hex.EncodeToString(frame[:]), "golden vector mismatch for wid=%d", tc.watermarkID)

		decoded, err := DecodeFrame(frame)
		require.NoError(t, err)
		assert.Equal(t, FrameVersionV2, decoded.Version)
		assert.Equal(t, tc.watermarkID, decoded.WatermarkID)
		assert.Equal(t, 0, decoded.CorrectedBits)
	}
}

func TestBCH5_CorrectsUpTo5BitErrorsAndRejectsBounds(t *testing.T) {
	_, errZero := EncodeFrame(0)
	assert.Error(t, errZero)
	_, errNeg := EncodeFrame(-5)
	assert.Error(t, errNeg)
	_, errOverflow := EncodeFrame(MaxWatermarkID + 1)
	assert.Error(t, errOverflow)

	wid := int64(9876543210123456)
	bits, err := EncodeFrameBits(wid)
	require.NoError(t, err)

	// Flip 1..5 bits across header, payload, CRC, and parity regions.
	errorSets := [][]int{
		{0},
		{5, 64},
		{12, 55, 110},
		{2, 27, 83, 120},
		{1, 23, 60, 88, 126},
	}
	for _, flips := range errorSets {
		corrupted := bits
		for _, pos := range flips {
			corrupted[pos] ^= 1
		}
		decoded, errDec := DecodeFrameBits(corrupted)
		require.NoError(t, errDec, "must correct %d bit errors: %v", len(flips), flips)
		assert.Equal(t, wid, decoded.WatermarkID)
		assert.Equal(t, len(flips), decoded.CorrectedBits)
	}
}

func TestDCT_EmbedExtractAVIFRoundtripAndRGBPreservation(t *testing.T) {
	// 128x128 colored image = 256 8x8 blocks = 2 redundant BCH5 tiles.
	src := image.NewRGBA(image.Rect(0, 0, 128, 128))
	for y := 0; y < 128; y++ {
		for x := 0; x < 128; x++ {
			src.SetRGBA(x, y, color.RGBA{
				R: uint8(190 + (x%20)),
				G: uint8(60 + (y%20)),
				B: uint8(35 + ((x + y) % 15)),
				A: 255,
			})
		}
	}

	targetID := int64(9876543210123456)
	wmImg, err := EmbedWatermarkID(src, targetID)
	require.NoError(t, err)

	// Verify RGB chrominance preservation (never collapses to grayscale).
	rgbaOut, ok := wmImg.(*image.RGBA)
	require.True(t, ok)
	c := rgbaOut.RGBAAt(16, 16)
	assert.Greater(t, int(c.R), int(c.G)+80)
	assert.Greater(t, int(c.G), int(c.B))

	// Re-encode through lossy AVIF and extract canonical 61-bit ID.
	var avifBuf bytes.Buffer
	require.NoError(t, avif.Encode(&avifBuf, wmImg, avif.Options{Quality: 70, Speed: 6}))
	decodedImg, err := avif.Decode(bytes.NewReader(avifBuf.Bytes()))
	require.NoError(t, err)

	decoded, err := ExtractWatermarkID(decodedImg)
	require.NoError(t, err)
	assert.Equal(t, targetID, decoded.WatermarkID)
	assert.Equal(t, FrameVersionV2, decoded.Version)
}
