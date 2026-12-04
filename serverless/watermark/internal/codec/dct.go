package codec

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
)

const (
	// Koch-Zhao mid-frequency DCT coefficients (4,5) vs (5,4) in 8x8 luminance blocks.
	dctDelta  = 18.0
	dctMargin = 12.0
	dctU1     = 4
	dctV1     = 5
	dctU2     = 5
	dctV2     = 4
	maxTiles  = 16
)

var cosTable [8][8]float64
var alphaTable [8]float64

func init() {
	for i := 0; i < 8; i++ {
		if i == 0 {
			alphaTable[i] = 1.0 / math.Sqrt(2)
		} else {
			alphaTable[i] = 1.0
		}
		for u := 0; u < 8; u++ {
			cosTable[i][u] = math.Cos((float64(2*i+1) * float64(u) * math.Pi) / 16.0)
		}
	}
}

// EmbedWatermarkID embeds a 61-bit BCH(127, 92, t=5) watermark frame into the image's
// luminance channel via Koch-Zhao 8x8 DCT blocks while preserving original RGB chrominance.
// The 128-bit frame is tiled across up to maxTiles full 128-block regions for compression resilience.
func EmbedWatermarkID(src image.Image, watermarkID int64) (image.Image, error) {
	if src == nil {
		return nil, errors.New("source image is nil")
	}
	frameBits, err := EncodeFrameBits(watermarkID)
	if err != nil {
		return nil, err
	}

	bounds := src.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	blocksX := width / 8
	blocksY := height / 8
	totalBlocks := blocksX * blocksY
	if totalBlocks < FrameBits {
		return nil, fmt.Errorf("image %dx%d has %d 8x8 blocks; minimum %d blocks required for BCH5 watermark", width, height, totalBlocks, FrameBits)
	}

	tiles := totalBlocks / FrameBits
	if tiles > maxTiles {
		tiles = maxTiles
	}
	totalEmbedBits := tiles * FrameBits

	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(dst, dst.Bounds(), src, bounds.Min, draw.Src)

	blockIdx := 0
	for by := 0; by < blocksY && blockIdx < totalEmbedBits; by++ {
		for bx := 0; bx < blocksX && blockIdx < totalEmbedBits; bx++ {
			bit := int(frameBits[blockIdx%FrameBits])
			injectBitInBlock(dst, bx*8, by*8, bit)
			blockIdx++
		}
	}

	return dst, nil
}

// ExtractWatermarkID extracts a 61-bit BCH(127, 92, t=5) watermark frame from an image using
// soft-margin majority voting across redundant tiles followed by algebraic BCH5 decoding.
func ExtractWatermarkID(img image.Image) (*DecodedFrame, error) {
	if img == nil {
		return nil, errors.New("image is nil")
	}
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	blocksX := width / 8
	blocksY := height / 8
	totalBlocks := blocksX * blocksY
	if totalBlocks < FrameBits {
		return nil, fmt.Errorf("image %dx%d too small for BCH5 watermark extraction", width, height)
	}

	tiles := totalBlocks / FrameBits
	if tiles > maxTiles {
		tiles = maxTiles
	}
	totalReadBlocks := tiles * FrameBits

	var softScores [FrameBits]float64
	var tileBits [][FrameBits]uint8
	tileBits = make([][FrameBits]uint8, tiles)

	blockIdx := 0
	for by := 0; by < blocksY && blockIdx < totalReadBlocks; by++ {
		for bx := 0; bx < blocksX && blockIdx < totalReadBlocks; bx++ {
			diff := readDiffFromBlock(img, bounds.Min.X+bx*8, bounds.Min.Y+by*8)
			pos := blockIdx % FrameBits
			tileIdx := blockIdx / FrameBits
			softScores[pos] += diff
			if diff > 0 {
				tileBits[tileIdx][pos] = 1
			} else {
				tileBits[tileIdx][pos] = 0
			}
			blockIdx++
		}
	}

	// 1. First attempt: soft-combined majority decision across all embedded tiles.
	var combined [FrameBits]uint8
	for i := 0; i < FrameBits; i++ {
		if softScores[i] > 0 {
			combined[i] = 1
		}
	}
	if decoded, err := DecodeFrameBits(combined); err == nil {
		return decoded, nil
	}

	// 2. Fallback: try each individual tile (handles partial image occlusion/cropping).
	for t := 0; t < tiles; t++ {
		if decoded, err := DecodeFrameBits(tileBits[t]); err == nil {
			return decoded, nil
		}
	}

	return nil, errors.New("unable to decode valid BCH5 v2 watermark from image")
}

func clampUint8(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func injectBitInBlock(img *image.RGBA, startX, startY, bit int) {
	var f [8][8]float64
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			c := img.RGBAAt(startX+x, startY+y)
			f[x][y] = 0.299*float64(c.R) + 0.587*float64(c.G) + 0.114*float64(c.B)
		}
	}

	F := dct2D(f)
	if bit == 1 {
		if F[dctU1][dctV1] <= F[dctU2][dctV2]+dctMargin {
			F[dctU1][dctV1] = F[dctU2][dctV2] + dctDelta
		}
	} else {
		if F[dctU2][dctV2] <= F[dctU1][dctV1]+dctMargin {
			F[dctU2][dctV2] = F[dctU1][dctV1] + dctDelta
		}
	}

	fNew := idct2D(F)
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			c := img.RGBAAt(startX+x, startY+y)
			diff := fNew[x][y] - f[x][y]
			img.SetRGBA(startX+x, startY+y, color.RGBA{
				R: clampUint8(float64(c.R) + diff),
				G: clampUint8(float64(c.G) + diff),
				B: clampUint8(float64(c.B) + diff),
				A: c.A,
			})
		}
	}
}

func readDiffFromBlock(img image.Image, startX, startY int) float64 {
	var f [8][8]float64
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			r, g, b, _ := img.At(startX+x, startY+y).RGBA()
			f[x][y] = (0.299*float64(r) + 0.587*float64(g) + 0.114*float64(b)) / 257.0
		}
	}
	c1 := computeDCTCoeff(f, dctU1, dctV1)
	c2 := computeDCTCoeff(f, dctU2, dctV2)
	return c1 - c2
}

func computeDCTCoeff(f [8][8]float64, u, v int) float64 {
	sum := 0.0
	for x := 0; x < 8; x++ {
		cx := cosTable[x][u]
		for y := 0; y < 8; y++ {
			sum += f[x][y] * cx * cosTable[y][v]
		}
	}
	return 0.25 * alphaTable[u] * alphaTable[v] * sum
}

func dct2D(f [8][8]float64) [8][8]float64 {
	var F [8][8]float64
	for u := 0; u < 8; u++ {
		for v := 0; v < 8; v++ {
			F[u][v] = computeDCTCoeff(f, u, v)
		}
	}
	return F
}

func idct2D(F [8][8]float64) [8][8]float64 {
	var f [8][8]float64
	for x := 0; x < 8; x++ {
		for y := 0; y < 8; y++ {
			sum := 0.0
			for u := 0; u < 8; u++ {
				au := alphaTable[u] * cosTable[x][u]
				for v := 0; v < 8; v++ {
					sum += au * alphaTable[v] * F[u][v] * cosTable[y][v]
				}
			}
			f[x][y] = 0.25 * sum
		}
	}
	return f
}
