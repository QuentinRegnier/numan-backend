package processor

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"sync"

	"github.com/disintegration/imaging"
	"github.com/gen2brain/avif"
	_ "golang.org/x/image/webp"
)

var (
	// ErrInvalidImage is returned when the input stream cannot be decoded as a supported image.
	ErrInvalidImage = errors.New("invalid or unsupported image")
	// ErrPayloadTooLarge is returned when the image pixel count exceeds MaxPixels.
	ErrPayloadTooLarge = errors.New("image resolution exceeds maximum allowed pixels")
)

const maxPooledAvifBufferCap = 2 * 1024 * 1024

var avifBufferPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 32*1024))
	},
}

// Options configures lossless validation, resizing, and AVIF encoding parameters.
type Options struct {
	MaxPixels   int
	MaxWidth    int
	AvifQuality int
	AvifSpeed   int
}

// ProcessedImage holds the transcoded AVIF payload and its content-addressed metadata.
type ProcessedImage struct {
	Bytes       []byte
	SHA256      string
	StoragePath string
	Format      string
	Width       int
	Height      int
	buf         *bytes.Buffer
}

// Release returns the underlying pooled buffer once the caller is done reading Bytes.
func (p *ProcessedImage) Release() {
	if p != nil && p.buf != nil {
		if p.buf.Cap() <= maxPooledAvifBufferCap {
			p.buf.Reset()
			avifBufferPool.Put(p.buf)
		}
		p.buf = nil
		p.Bytes = nil
	}
}

// ProcessAndEncodeAVIF validates pixel bounds, decodes, resizes (Lanczos) if needed,
// encodes to AVIF (using native libavif when available), and computes its SHA-256 blob path.
func ProcessAndEncodeAVIF(fileStream io.ReadSeeker, opts Options) (*ProcessedImage, error) {
	if fileStream == nil {
		return nil, ErrInvalidImage
	}

	cfg, _, err := image.DecodeConfig(fileStream)
	if err != nil {
		return nil, ErrInvalidImage
	}
	if opts.MaxPixels > 0 && cfg.Width*cfg.Height > opts.MaxPixels {
		return nil, ErrPayloadTooLarge
	}

	if _, err := fileStream.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	decoded, _, err := image.Decode(fileStream)
	if err != nil {
		return nil, ErrInvalidImage
	}

	if opts.MaxWidth > 0 && decoded.Bounds().Dx() > opts.MaxWidth {
		decoded = imaging.Resize(decoded, opts.MaxWidth, 0, imaging.Lanczos)
	}

	buf := avifBufferPool.Get().(*bytes.Buffer)
	buf.Reset()

	if err := avif.Encode(buf, decoded, avif.Options{
		Quality: opts.AvifQuality,
		Speed:   opts.AvifSpeed,
	}); err != nil {
		if buf.Cap() <= maxPooledAvifBufferCap {
			buf.Reset()
			avifBufferPool.Put(buf)
		}
		return nil, err
	}

	finalBytes := buf.Bytes()
	sum := sha256.Sum256(finalBytes)
	shaHex := hex.EncodeToString(sum[:])
	storagePath := "blobs/v1/" + shaHex[0:2] + "/" + shaHex[2:4] + "/" + shaHex + ".avif"

	bounds := decoded.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 {
		w = cfg.Width
	}
	if h <= 0 {
		h = cfg.Height
	}

	return &ProcessedImage{
		Bytes:       finalBytes,
		SHA256:      shaHex,
		StoragePath: storagePath,
		Format:      "avif",
		Width:       w,
		Height:      h,
		buf:         buf,
	}, nil
}
