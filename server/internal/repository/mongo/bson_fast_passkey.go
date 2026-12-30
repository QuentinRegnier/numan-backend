package mongo

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
)

var emptyBSONBytes = []byte{}

func internBSONAttestationType(typ bsontype.Type, val []byte) (string, bool) {
	switch typ {
	case bson.TypeString:
		if len(val) <= 5 {
			return "", true
		}
		raw := val[4 : len(val)-1]
		switch string(raw) {
		case "none":
			return "none", true
		case "packed":
			return "packed", true
		case "direct":
			return "direct", true
		case "indirect":
			return "indirect", true
		case "enterprise":
			return "enterprise", true
		default:
			return string(raw), true
		}
	case bson.TypeNull:
		return "", true
	default:
		return "", false
	}
}

func internBSONTransport(typ bsontype.Type, val []byte) (string, bool) {
	switch typ {
	case bson.TypeString:
		if len(val) <= 5 {
			return "", true
		}
		raw := val[4 : len(val)-1]
		switch string(raw) {
		case "internal":
			return "internal", true
		case "usb":
			return "usb", true
		case "nfc":
			return "nfc", true
		case "ble":
			return "ble", true
		case "hybrid":
			return "hybrid", true
		case "smart-card":
			return "smart-card", true
		default:
			return string(raw), true
		}
	case bson.TypeNull:
		return "", true
	default:
		return "", false
	}
}

func decodeBSONBinaryArena(typ bsontype.Type, val []byte, arena *[]byte) ([]byte, bool) {
	if typ == bson.TypeNull {
		return nil, true
	}
	if typ != bson.TypeBinary || len(val) < 5 {
		return nil, false
	}
	payload := val[5:]
	if len(payload) == 0 {
		return emptyBSONBytes, true
	}
	if arena != nil {
		start := len(*arena)
		*arena = append(*arena, payload...)
		end := len(*arena)
		return (*arena)[start:end:end], true
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)
	return cp, true
}

func decodeBSONPasskeyTransports(typ bsontype.Type, val []byte, strArena *[]string) ([]string, bool) {
	if typ == bson.TypeNull {
		return nil, true
	}
	if typ != bson.TypeArray {
		return nil, false
	}
	if len(val) == 5 {
		return emptyBSONStrings, true
	}
	if strArena != nil {
		start := len(*strArena)
		ok := walkBSONRaw(val, func(et bsontype.Type, _ []byte, ev []byte) bool {
			s, ok := internBSONTransport(et, ev)
			if !ok {
				return false
			}
			*strArena = append(*strArena, s)
			return true
		})
		if !ok {
			*strArena = (*strArena)[:start]
			return nil, false
		}
		end := len(*strArena)
		return (*strArena)[start:end:end], true
	}
	out := make([]string, 0, 2)
	ok := walkBSONRaw(val, func(et bsontype.Type, _ []byte, ev []byte) bool {
		s, ok := internBSONTransport(et, ev)
		if !ok {
			return false
		}
		out = append(out, s)
		return true
	})
	if !ok {
		return nil, false
	}
	return out, true
}

// decodePasskeyPayloadFast décode un document BSON brut vers PasskeyPayload sans map[string]any,
// pkg.ToStruct ni réflexion StructCodec, avec repli transparent vers bson.Unmarshal sur type inattendu.
func decodePasskeyPayloadFast(raw bson.Raw, out *two_factor_models.PasskeyPayload, byteArena *[]byte, strArena *[]string) error {
	*out = two_factor_models.PasskeyPayload{}
	ok := walkBSONRaw(raw, func(typ bsontype.Type, key []byte, val []byte) bool {
		switch string(key) {
		case "id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.ID = v
			return ok
		case "user_id":
			v, ok := decodeBSONInt64Val(typ, val)
			out.UserID = v
			return ok
		case "credential_id":
			s, ok := decodeBSONStringVal(typ, val)
			out.CredentialID = s
			return ok
		case "public_key":
			b, ok := decodeBSONBinaryArena(typ, val, byteArena)
			out.PublicKey = b
			return ok
		case "attestation_type":
			s, ok := internBSONAttestationType(typ, val)
			out.AttestationType = s
			return ok
		case "aaguid":
			b, ok := decodeBSONBinaryArena(typ, val, byteArena)
			out.AAGUID = b
			return ok
		case "sign_count":
			v, ok := decodeBSONInt64Val(typ, val)
			out.SignCount = v
			return ok
		case "device_name":
			s, ok := decodeBSONStringVal(typ, val)
			out.DeviceName = s
			return ok
		case "transports":
			ts, ok := decodeBSONPasskeyTransports(typ, val, strArena)
			out.Transports = ts
			return ok
		case "created_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.CreatedAt = v
			return ok
		case "updated_at":
			v, ok := decodeBSONInt64Val(typ, val)
			out.UpdatedAt = v
			return ok
		}
		return true
	})
	if ok {
		return nil
	}
	*out = two_factor_models.PasskeyPayload{}
	return bson.Unmarshal(raw, out)
}
