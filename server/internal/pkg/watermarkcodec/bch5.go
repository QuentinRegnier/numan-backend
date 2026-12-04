package watermarkcodec

import (
	"fmt"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// Watermark v2 BCH(127, 92, t=5) frame layout (128 bits = 16 bytes), bit-exact counterpart
// to serverless/watermark/internal/codec/bch5.go:
//
//	Bits   0..15  (16 bits): Magic sync header 0x4E57 ("NW")
//	Bits  16..19  ( 4 bits): Format Version 0x2
//	Bits  20..22  ( 3 bits): Flags (reserved, must be 0)
//	Bits  23..83  (61 bits): Canonical unsigned watermark_id (0 < id < 2^61)
//	Bits  84..91  ( 8 bits): CRC-8 (poly 0x07) over bits 0..83
//	Bits  92..126 (35 bits): Systematic BCH(127, 92, t=5) parity bits over GF(2^7), p(x)=x^7+x^3+1
//	Bit      127  ( 1 bit ): Overall even parity bit
const (
	FrameMagic     = uint16(0x4E57) // "NW"
	FrameVersionV2 = uint8(0x2)
	FrameBits      = 128
	FrameBytes     = 16
	MaxWatermarkID = int64((1 << 61) - 1) // 2^61 - 1 = 2305843009213693951

	bchM          = 7
	bchN          = 127
	bchK          = 92
	bchParityBits = 35
	bchT          = 5
	bchPrimPoly   = 0x89
	bchGenPolyLow = uint64(0x4a76024d7)
	crc8Poly      = uint8(0x07)
)

var (
	gfExp [2 * bchN]uint8
	gfLog [bchN + 1]int
)

func init() {
	x := uint8(1)
	gfLog[0] = -1
	for i := 0; i < bchN; i++ {
		gfExp[i] = x
		gfExp[i+bchN] = x
		gfLog[x] = i
		next := uint16(x) << 1
		if next&(1<<bchM) != 0 {
			next ^= bchPrimPoly
		}
		x = uint8(next)
	}
}

func gfMul(a, b uint8) uint8 {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[gfLog[a]+gfLog[b]]
}

func gfInv(a uint8) uint8 {
	return gfExp[bchN-gfLog[a]]
}

// DecodedFrame represents a successfully verified v2 BCH5 watermark payload.
type DecodedFrame struct {
	Version       uint8
	Flags         uint8
	WatermarkID   int64
	CorrectedBits int
}

// EncodeFrame packs a 61-bit canonical watermark ID into a 16-byte BCH(127, 92, t=5) frame.
func EncodeFrame(watermarkID int64) ([FrameBytes]byte, error) {
	var out [FrameBytes]byte
	bits, err := EncodeFrameBits(watermarkID)
	if err != nil {
		return out, err
	}
	for i := 0; i < FrameBits; i++ {
		if bits[i] != 0 {
			out[i>>3] |= 1 << uint(7-(i&7))
		}
	}
	return out, nil
}

// EncodeFrameBits packs a 61-bit canonical watermark ID into 128 bits.
func EncodeFrameBits(watermarkID int64) ([FrameBits]uint8, error) {
	var frame [FrameBits]uint8
	if watermarkID <= 0 || watermarkID > MaxWatermarkID {
		return frame, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			fmt.Sprintf("watermark_id %d hors plage 61 bits", watermarkID),
			nil,
		)
	}

	var data [bchK]uint8
	header := (uint32(FrameMagic) << 7) | (uint32(FrameVersionV2) << 3) | 0
	for i := 0; i < 23; i++ {
		data[i] = uint8((header >> uint(22-i)) & 1)
	}
	uid := uint64(watermarkID)
	for i := 0; i < 61; i++ {
		data[23+i] = uint8((uid >> uint(60-i)) & 1)
	}

	crc := computeCRC8Bits(data[:84])
	for i := 0; i < 8; i++ {
		data[84+i] = (crc >> uint(7-i)) & 1
	}

	cw := bchEncode(data)
	paritySum := uint8(0)
	for i := 0; i < bchN; i++ {
		frame[i] = cw[i]
		paritySum ^= cw[i]
	}
	frame[bchN] = paritySum
	return frame, nil
}

// DecodeFrame decodes and verifies a 16-byte BCH(127, 92, t=5) frame.
func DecodeFrame(raw [FrameBytes]byte) (*DecodedFrame, error) {
	var bits [FrameBits]uint8
	for i := 0; i < FrameBits; i++ {
		bits[i] = (raw[i>>3] >> uint(7-(i&7))) & 1
	}
	return DecodeFrameBits(bits)
}

// DecodeFrameBits decodes 128 bits using BCH(127, 92, t=5) algebraic error correction and CRC-8 validation.
func DecodeFrameBits(bits [FrameBits]uint8) (*DecodedFrame, error) {
	var recv [bchN]uint8
	for i := 0; i < bchN; i++ {
		recv[i] = bits[i] & 1
	}

	data, corrected, err := bchDecode(recv)
	if err != nil {
		return nil, err
	}

	expectedCRC := computeCRC8Bits(data[:84])
	var gotCRC uint8
	for i := 0; i < 8; i++ {
		gotCRC = (gotCRC << 1) | data[84+i]
	}
	if gotCRC != expectedCRC {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidWatermarkFormat, "CRC-8 watermark v2 invalide.", nil)
	}

	var header uint32
	for i := 0; i < 23; i++ {
		header = (header << 1) | uint32(data[i])
	}
	magic := uint16(header >> 7)
	version := uint8((header >> 3) & 0x0F)
	flags := uint8(header & 0x07)

	if magic != FrameMagic || version != FrameVersionV2 || flags != 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidWatermarkFormat, "En-tête watermark v2 invalide.", nil)
	}

	var uid uint64
	for i := 0; i < 61; i++ {
		uid = (uid << 1) | uint64(data[23+i])
	}
	wid := int64(uid)
	if wid <= 0 || wid > MaxWatermarkID {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidWatermarkFormat, "Identifiant watermark 61 bits hors bornes.", nil)
	}

	return &DecodedFrame{
		Version:       version,
		Flags:         flags,
		WatermarkID:   wid,
		CorrectedBits: corrected,
	}, nil
}

func computeCRC8Bits(bits []uint8) uint8 {
	var crc uint8
	for _, b := range bits {
		fb := ((crc >> 7) & 1) ^ (b & 1)
		crc <<= 1
		if fb != 0 {
			crc ^= crc8Poly
		}
	}
	return crc
}

func bchEncode(data [bchK]uint8) [bchN]uint8 {
	var rem uint64
	const mask35 = (uint64(1) << bchParityBits) - 1
	for i := 0; i < bchK; i++ {
		fb := ((rem >> (bchParityBits - 1)) & 1) ^ uint64(data[i]&1)
		rem = (rem << 1) & mask35
		if fb != 0 {
			rem ^= bchGenPolyLow
		}
	}
	var cw [bchN]uint8
	copy(cw[:bchK], data[:])
	for i := 0; i < bchParityBits; i++ {
		cw[bchK+i] = uint8((rem >> uint(bchParityBits-1-i)) & 1)
	}
	return cw
}

func bchDecode(recv [bchN]uint8) ([bchK]uint8, int, error) {
	var out [bchK]uint8
	var syndromes [2*bchT + 1]uint8
	hasErr := false

	for j := 1; j <= 2*bchT; j++ {
		var s uint8
		for idx := 0; idx < bchN; idx++ {
			if recv[idx] != 0 {
				power := ((bchN - 1 - idx) * j) % bchN
				s ^= gfExp[power]
			}
		}
		syndromes[j] = s
		if s != 0 {
			hasErr = true
		}
	}

	if !hasErr {
		copy(out[:], recv[:bchK])
		return out, 0, nil
	}

	var C [2*bchT + 1]uint8
	var B [2*bchT + 1]uint8
	C[0] = 1
	B[0] = 1
	L := 0
	m := 1
	bVal := uint8(1)

	for n := 1; n <= 2*bchT; n++ {
		d := syndromes[n]
		for i := 1; i <= L; i++ {
			d ^= gfMul(C[i], syndromes[n-i])
		}
		if d == 0 {
			m++
			continue
		}
		var T [2*bchT + 1]uint8
		copy(T[:], C[:])
		coef := gfMul(d, gfInv(bVal))
		for i := 0; i < len(B); i++ {
			if i+m < len(C) && B[i] != 0 {
				C[i+m] ^= gfMul(coef, B[i])
			}
		}
		if 2*L <= n-1 {
			L = n - L
			B = T
			bVal = d
			m = 1
		} else {
			m++
		}
	}

	if L > bchT {
		return out, 0, numan_error.NewBadRequest(numan_error.CodeInvalidWatermarkFormat, "Erreurs BCH5 non corrigibles (>5 bits).", nil)
	}

	errPositions := make([]int, 0, L)
	for p := 0; p < bchN; p++ {
		xVal := gfExp[(bchN-p)%bchN]
		var eval uint8
		xp := uint8(1)
		for i := 0; i <= L; i++ {
			if C[i] != 0 {
				eval ^= gfMul(C[i], xp)
			}
			xp = gfMul(xp, xVal)
		}
		if eval == 0 {
			errPositions = append(errPositions, bchN-1-p)
		}
	}

	if len(errPositions) != L {
		return out, 0, numan_error.NewBadRequest(numan_error.CodeInvalidWatermarkFormat, "Échec recherche Chien BCH5.", nil)
	}

	corrected := recv
	for _, pos := range errPositions {
		corrected[pos] ^= 1
	}

	for j := 1; j <= 2*bchT; j++ {
		var s uint8
		for idx := 0; idx < bchN; idx++ {
			if corrected[idx] != 0 {
				power := ((bchN - 1 - idx) * j) % bchN
				s ^= gfExp[power]
			}
		}
		if s != 0 {
			return out, 0, numan_error.NewBadRequest(numan_error.CodeInvalidWatermarkFormat, "Vérification syndrome BCH5 échouée.", nil)
		}
	}

	copy(out[:], corrected[:bchK])
	return out, L, nil
}
