package processor

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			img.Set(x, y, color.RGBA{R: 60, G: 180, B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func TestProcessAndEncodeAVIF_SuccessAndResize(t *testing.T) {
	raw := makeTestPNG(t, 16, 8)
	res, err := ProcessAndEncodeAVIF(bytes.NewReader(raw), Options{
		MaxPixels:   1000,
		MaxWidth:    8,
		AvifQuality: 65,
		AvifSpeed:   5,
	})
	require.NoError(t, err)
	defer res.Release()

	assert.Equal(t, "avif", res.Format)
	assert.Equal(t, 8, res.Width)
	assert.Equal(t, 4, res.Height)
	assert.NotEmpty(t, res.Bytes)
	assert.Len(t, res.SHA256, 64)
	assert.True(t, strings.HasPrefix(res.StoragePath, "blobs/v1/"))
	assert.True(t, strings.HasSuffix(res.StoragePath, ".avif"))
}

func TestProcessAndEncodeAVIF_RejectsTooManyPixels(t *testing.T) {
	raw := makeTestPNG(t, 16, 16)
	_, err := ProcessAndEncodeAVIF(bytes.NewReader(raw), Options{
		MaxPixels:   100,
		MaxWidth:    1920,
		AvifQuality: 65,
		AvifSpeed:   5,
	})
	assert.ErrorIs(t, err, ErrPayloadTooLarge)
}

func TestProcessAndEncodeAVIF_RejectsInvalidData(t *testing.T) {
	_, err := ProcessAndEncodeAVIF(bytes.NewReader([]byte("not-an-image")), Options{
		MaxPixels: 1000,
	})
	assert.ErrorIs(t, err, ErrInvalidImage)
}
