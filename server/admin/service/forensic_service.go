package service

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/watermark_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/watermarkcodec"
	"github.com/gen2brain/avif"
)

// WatermarkReport représente les données forensiques extraites d'une image suspecte.
// Supporte simultanément :
//   - Format v2 (BCH5 61-bit canonical watermark_id, résolu en PostgreSQL content.watermark_deliveries)
//   - Format v1 legacy (chaîne DCT "A:<author>|P:<context>|R:<reader>|T:<timestamp>") pour la période de transition.
type WatermarkReport struct {
	FormatVersion      int
	Legacy             bool
	WatermarkID        int64
	CorrectedBits      int
	MediaID            int64
	MediaVersionOrETag string
	ContextType        int16
	ContextID          int64
	DatacenterID       string
	IssuedAt           time.Time
	RenderedAt         time.Time

	// Champs historiques conservés pour rétrocompatibilité CLI & format v1
	OriginalAuthorID string
	PostID           string
	CulpritID        string
	LeakTimestamp    time.Time
}

// DeliveryLookupFn résout un watermark_id 61 bits vers l'enregistrement PostgreSQL autoritaire.
type DeliveryLookupFn func(ctx context.Context, watermarkID int64) (watermark_models.WatermarkDeliveryRecord, error)

// ExtractForensicData analyse une image en RAM et extrait le tatouage DCT :
//  1. Tente d'abord le format v2 BCH(127, 92, t=5) 61 bits.
//  2. En cas d'échec, bascule automatiquement sur le décodeur v1 legacy (A|P|R|T) pour assurer
//     la traçabilité forensique des médias tatoués avant la migration.
func ExtractForensicData(imageBuffer []byte) (*WatermarkReport, error) {
	return ExtractAndResolveForensicData(context.Background(), imageBuffer, nil)
}

// ExtractAndResolveForensicData extrait le tatouage (v2 BCH5 prioritaire, fallback v1 legacy)
// et enrichit optionnellement les métadonnées depuis PostgreSQL via lookupFn.
func ExtractAndResolveForensicData(ctx context.Context, imageBuffer []byte, lookupFn DeliveryLookupFn) (*WatermarkReport, error) {
	img, err := decodeForensicImage(imageBuffer)
	if err != nil {
		return nil, err
	}

	// 1. Tentative prioritaire : Format v2 BCH(127, 92, t=5) 61-bit canonical ID
	if decoded, errV2 := watermarkcodec.ExtractWatermarkID(img); errV2 == nil && decoded != nil {
		report := &WatermarkReport{
			FormatVersion: int(decoded.Version),
			Legacy:        false,
			WatermarkID:   decoded.WatermarkID,
			CorrectedBits: decoded.CorrectedBits,
		}
		if lookupFn != nil {
			if rec, errLookup := lookupFn(ctx, decoded.WatermarkID); errLookup == nil {
				report.MediaID = rec.MediaID
				report.MediaVersionOrETag = rec.MediaVersionOrETag
				report.ContextType = rec.ContextType
				report.ContextID = rec.ContextID
				report.DatacenterID = rec.DatacenterID
				report.OriginalAuthorID = strconv.FormatInt(rec.AuthorID, 10)
				report.PostID = strconv.FormatInt(rec.ContextID, 10)
				report.CulpritID = strconv.FormatInt(rec.RecipientID, 10)
				if rec.IssuedAtMs > 0 {
					report.IssuedAt = domain.MillisToTime(rec.IssuedAtMs)
					report.LeakTimestamp = report.IssuedAt
				}
				if rec.RenderedAtMs > 0 {
					report.RenderedAt = domain.MillisToTime(rec.RenderedAtMs)
					report.LeakTimestamp = report.RenderedAt
				}
			}
		}
		return report, nil
	}

	// 2. Fallback rétrocompatible : Format v1 legacy ("A:<author>|P:<post>|R:<reader>|T:<ts>")
	extractedBits := extractLegacyBitsFromDCT(img)
	payload := bitsToString(extractedBits)
	report, errLegacy := parseLegacyWatermark(payload)
	if errLegacy != nil {
		return nil, numan_error.NewBadRequest(
			numan_error.CodeInvalidWatermarkFormat,
			"Aucun tatouage valide détecté (ni v2 BCH5 61 bits, ni v1 legacy).",
			errLegacy,
		)
	}
	report.FormatVersion = 1
	report.Legacy = true
	return report, nil
}

func decodeForensicImage(imageBuffer []byte) (image.Image, error) {
	img, err := avif.Decode(bytes.NewReader(imageBuffer))
	if err != nil {
		img, _, err = image.Decode(bytes.NewReader(imageBuffer))
		if err != nil {
			return nil, numan_error.NewBadRequest(
				"IMAGE_DECODE_FAILED",
				"Impossible de décoder l'image fuitée (formats supportés: AVIF, JPEG, PNG).",
				err,
			)
		}
	}
	return img, nil
}

// extractLegacyBitsFromDCT conserve l'extraction historique pour les médias tatoués au format v1.
func extractLegacyBitsFromDCT(img image.Image) []int {
	bounds := img.Bounds()
	width, height := bounds.Max.X, bounds.Max.Y
	var bits []int
	for y := 0; y < height-8; y += 8 {
		for x := 0; x < width-8; x += 8 {
			bit := readLegacyBitFromKochZhaoBlock(img, x, y)
			bits = append(bits, bit)
			if len(bits) >= 256 {
				return bits
			}
		}
	}
	return bits
}

func readLegacyBitFromKochZhaoBlock(img image.Image, startX, startY int) int {
	var f [8][8]float64
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			r, g, b, _ := img.At(startX+x, startY+y).RGBA()
			lum := 0.299*float64(r) + 0.587*float64(g) + 0.114*float64(b)
			f[x][y] = lum / 257.0
		}
	}
	coeff1 := computeLegacyDCTCoeff(f, 4, 5)
	coeff2 := computeLegacyDCTCoeff(f, 5, 4)
	if coeff1 > coeff2 {
		return 1
	}
	return 0
}

func computeLegacyDCTCoeff(f [8][8]float64, u, v int) float64 {
	sum := 0.0
	for x := 0; x < 8; x++ {
		for y := 0; y < 8; y++ {
			cosX := math.Cos((float64(2*x+1) * float64(u) * math.Pi) / 16.0)
			cosY := math.Cos((float64(2*y+1) * float64(v) * math.Pi) / 16.0)
			sum += f[x][y] * cosX * cosY
		}
	}
	cu, cv := 1.0, 1.0
	if u == 0 {
		cu = 1.0 / math.Sqrt(2)
	}
	if v == 0 {
		cv = 1.0 / math.Sqrt(2)
	}
	return 0.25 * cu * cv * sum
}

func bitsToString(bits []int) string {
	var sb strings.Builder
	for i := 0; i < len(bits)-7; i += 8 {
		var charCode byte
		for j := 0; j < 8; j++ {
			charCode = (charCode << 1) | byte(bits[i+j])
		}
		if charCode == 0 {
			break
		}
		sb.WriteByte(charCode)
	}
	return strings.Map(func(r rune) rune {
		if r >= 32 && r <= 126 {
			return r
		}
		return -1
	}, sb.String())
}

func parseLegacyWatermark(payload string) (*WatermarkReport, error) {
	parts := strings.Split(payload, "|")
	if len(parts) != 4 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidWatermarkFormat, "Format de tatouage corrompu ou inexistant.", nil)
	}

	report := &WatermarkReport{}
	found := 0
	for _, p := range parts {
		kv := strings.Split(p, ":")
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "A":
			report.OriginalAuthorID = kv[1]
			found++
		case "P":
			report.PostID = kv[1]
			found++
		case "R":
			report.CulpritID = kv[1]
			found++
		case "T":
			var sec int64
			if _, sscanf := fmt.Sscanf(kv[1], "%d", &sec); sscanf != nil {
				return nil, sscanf
			}
			report.LeakTimestamp = time.Unix(sec, 0)
			found++
		}
	}
	if found != 4 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidWatermarkFormat, "Champs de tatouage legacy incomplets.", nil)
	}
	return report, nil
}
