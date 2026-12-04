package imageproc

import (
	"bytes"
	"errors"
	"fmt"
	stdimage "image"

	"github.com/gen2brain/avif"
)

const (
	MaxImageWidth  = 16384
	MaxImageHeight = 16384
	MaxImagePixels = 64_000_000 // ~256 MiB RGBA ceiling in RAM
)

// DecodeAVIF decodes raw AVIF bytes entirely in memory without writing temporary files to disk.
func DecodeAVIF(raw []byte) (stdimage.Image, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty AVIF payload")
	}

	cfg, err := avif.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("invalid AVIF header: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > MaxImageWidth || cfg.Height > MaxImageHeight {
		return nil, fmt.Errorf("AVIF dimensions %dx%d exceed allowed bounds", cfg.Width, cfg.Height)
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxImagePixels {
		return nil, fmt.Errorf("AVIF pixel count %dx%d exceeds memory safety ceiling", cfg.Width, cfg.Height)
	}

	img, err := avif.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("AVIF decode failed: %w", err)
	}
	return img, nil
}

// EncodeAVIF encodes a watermarked image to AVIF bytes entirely in memory.
func EncodeAVIF(img stdimage.Image, quality, speed int) ([]byte, error) {
	if img == nil {
		return nil, errors.New("nil image")
	}
	var buf bytes.Buffer
	if err := avif.Encode(&buf, img, avif.Options{
		Quality: quality,
		Speed:   speed,
	}); err != nil {
		return nil, fmt.Errorf("AVIF encode failed: %w", err)
	}
	return buf.Bytes(), nil
}
