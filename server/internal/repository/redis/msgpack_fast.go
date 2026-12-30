package redis

import (
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
)

// UserIdentityFast contient les 3 champs d'identité publique extraits directement
// depuis une entrée MsgPack UsersLite/UsersAuth sans réflexion ni allocation de champs inutilisés.
type UserIdentityFast struct {
	ID               int64
	Username         string
	ProfilePictureID int64
}

// DecodeMessagePayloadFast décode un message_models.MessagePayload depuis une chaîne MsgPack
// sans réflexion ni copie de Content (sous-tranche de la chaîne immuable raw).
// Si Attachments est non-nil ou si le format filaire diffère du cas standard, bascule
// automatiquement vers UnmarshalMsgPackString (100 % lossless).
func DecodeMessagePayloadFast(raw string, dst *message_models.MessagePayload) error {
	*dst = message_models.MessagePayload{}
	if len(raw) == 0 {
		return UnmarshalMsgPackString(raw, dst)
	}

	pos := 0
	mapLen, ok := mpReadMapLen(raw, &pos)
	if !ok {
		*dst = message_models.MessagePayload{}
		return UnmarshalMsgPackString(raw, dst)
	}

	for i := 0; i < mapLen; i++ {
		key, ok := mpReadString(raw, &pos)
		if !ok {
			*dst = message_models.MessagePayload{}
			return UnmarshalMsgPackString(raw, dst)
		}

		switch key {
		case "ID", "id":
			v, ok := mpReadInt64(raw, &pos)
			if !ok {
				*dst = message_models.MessagePayload{}
				return UnmarshalMsgPackString(raw, dst)
			}
			dst.ID = v
		case "ConversationID", "conversation_id":
			v, ok := mpReadInt64(raw, &pos)
			if !ok {
				*dst = message_models.MessagePayload{}
				return UnmarshalMsgPackString(raw, dst)
			}
			dst.ConversationID = v
		case "SenderID", "sender_id":
			v, ok := mpReadInt64(raw, &pos)
			if !ok {
				*dst = message_models.MessagePayload{}
				return UnmarshalMsgPackString(raw, dst)
			}
			dst.SenderID = v
		case "MessageType", "message_type":
			v, ok := mpReadInt64(raw, &pos)
			if !ok {
				*dst = message_models.MessagePayload{}
				return UnmarshalMsgPackString(raw, dst)
			}
			dst.MessageType = int(v)
		case "CreatedAt", "created_at":
			v, ok := mpReadInt64(raw, &pos)
			if !ok {
				*dst = message_models.MessagePayload{}
				return UnmarshalMsgPackString(raw, dst)
			}
			dst.CreatedAt = v
		case "UpdatedAt", "updated_at":
			v, ok := mpReadInt64(raw, &pos)
			if !ok {
				*dst = message_models.MessagePayload{}
				return UnmarshalMsgPackString(raw, dst)
			}
			dst.UpdatedAt = v
		case "Visibility", "visibility":
			v, ok := mpReadBool(raw, &pos)
			if !ok {
				*dst = message_models.MessagePayload{}
				return UnmarshalMsgPackString(raw, dst)
			}
			dst.Visibility = v
		case "AllowNewReactions", "allow_new_reactions":
			v, ok := mpReadBool(raw, &pos)
			if !ok {
				*dst = message_models.MessagePayload{}
				return UnmarshalMsgPackString(raw, dst)
			}
			dst.AllowNewReactions = v
		case "Content", "content":
			if pos < len(raw) && raw[pos] == 0xc0 {
				pos++
				dst.Content = ""
			} else {
				v, ok := mpReadString(raw, &pos)
				if !ok {
					*dst = message_models.MessagePayload{}
					return UnmarshalMsgPackString(raw, dst)
				}
				dst.Content = v
			}
		case "Attachments", "attachments":
			if pos < len(raw) && raw[pos] == 0xc0 {
				pos++
				dst.Attachments = nil
			} else {
				// Pièces jointes polymorphes (map[string]any) : repli exact vers msgpack/v5.
				*dst = message_models.MessagePayload{}
				return UnmarshalMsgPackString(raw, dst)
			}
		default:
			if !mpSkipValue(raw, &pos, 0) {
				*dst = message_models.MessagePayload{}
				return UnmarshalMsgPackString(raw, dst)
			}
		}
	}

	return nil
}

// DecodeUserIdentityFast extrait uniquement (ID, Username, ProfilePictureID) depuis un objet
// UserLiteRequest / UserPayload encodé en MsgPack sans réflexion et en sautant tous les autres champs.
func DecodeUserIdentityFast(raw string, dst *UserIdentityFast) error {
	*dst = UserIdentityFast{}
	if len(raw) == 0 {
		return UnmarshalMsgPackString(raw, dst)
	}

	pos := 0
	mapLen, ok := mpReadMapLen(raw, &pos)
	if !ok {
		*dst = UserIdentityFast{}
		return UnmarshalMsgPackString(raw, dst)
	}

	for i := 0; i < mapLen; i++ {
		key, ok := mpReadString(raw, &pos)
		if !ok {
			*dst = UserIdentityFast{}
			return UnmarshalMsgPackString(raw, dst)
		}

		switch key {
		case "ID", "id":
			v, ok := mpReadInt64(raw, &pos)
			if !ok {
				*dst = UserIdentityFast{}
				return UnmarshalMsgPackString(raw, dst)
			}
			dst.ID = v
		case "Username", "username":
			if pos < len(raw) && raw[pos] == 0xc0 {
				pos++
				dst.Username = ""
			} else {
				v, ok := mpReadString(raw, &pos)
				if !ok {
					*dst = UserIdentityFast{}
					return UnmarshalMsgPackString(raw, dst)
				}
				dst.Username = v
			}
		case "ProfilePictureID", "profile_picture_id":
			if pos < len(raw) && raw[pos] == 0xc0 {
				pos++
				dst.ProfilePictureID = 0
			} else {
				v, ok := mpReadInt64(raw, &pos)
				if !ok {
					*dst = UserIdentityFast{}
					return UnmarshalMsgPackString(raw, dst)
				}
				dst.ProfilePictureID = v
			}
		default:
			if !mpSkipValue(raw, &pos, 0) {
				*dst = UserIdentityFast{}
				return UnmarshalMsgPackString(raw, dst)
			}
		}
	}

	return nil
}

func mpReadMapLen(s string, pos *int) (int, bool) {
	p := *pos
	if p >= len(s) {
		return 0, false
	}
	b := s[p]
	if b >= 0x80 && b <= 0x8f {
		*pos = p + 1
		return int(b & 0x0f), true
	}
	if b == 0xde {
		if p+3 > len(s) {
			return 0, false
		}
		*pos = p + 3
		return int(uint16(s[p+1])<<8 | uint16(s[p+2])), true
	}
	if b == 0xdf {
		if p+5 > len(s) {
			return 0, false
		}
		n := uint32(s[p+1])<<24 | uint32(s[p+2])<<16 | uint32(s[p+3])<<8 | uint32(s[p+4])
		if int(n) < 0 {
			return 0, false
		}
		*pos = p + 5
		return int(n), true
	}
	return 0, false
}

func mpReadString(s string, pos *int) (string, bool) {
	p := *pos
	if p >= len(s) {
		return "", false
	}
	b := s[p]
	var n int
	var start int
	switch {
	case b >= 0xa0 && b <= 0xbf:
		n = int(b & 0x1f)
		start = p + 1
	case b == 0xd9 || b == 0xc4:
		if p+2 > len(s) {
			return "", false
		}
		n = int(s[p+1])
		start = p + 2
	case b == 0xda || b == 0xc5:
		if p+3 > len(s) {
			return "", false
		}
		n = int(uint16(s[p+1])<<8 | uint16(s[p+2]))
		start = p + 3
	case b == 0xdb || b == 0xc6:
		if p+5 > len(s) {
			return "", false
		}
		u := uint32(s[p+1])<<24 | uint32(s[p+2])<<16 | uint32(s[p+3])<<8 | uint32(s[p+4])
		n = int(u)
		if n < 0 {
			return "", false
		}
		start = p + 5
	default:
		return "", false
	}
	end := start + n
	if end < start || end > len(s) {
		return "", false
	}
	*pos = end
	return s[start:end], true
}

func mpReadInt64(s string, pos *int) (int64, bool) {
	p := *pos
	if p >= len(s) {
		return 0, false
	}
	b := s[p]
	if b <= 0x7f {
		*pos = p + 1
		return int64(b), true
	}
	if b >= 0xe0 {
		*pos = p + 1
		return int64(int8(b)), true
	}
	switch b {
	case 0xcc: // uint8
		if p+2 > len(s) {
			return 0, false
		}
		*pos = p + 2
		return int64(s[p+1]), true
	case 0xcd: // uint16
		if p+3 > len(s) {
			return 0, false
		}
		*pos = p + 3
		return int64(uint16(s[p+1])<<8 | uint16(s[p+2])), true
	case 0xce: // uint32
		if p+5 > len(s) {
			return 0, false
		}
		*pos = p + 5
		return int64(uint32(s[p+1])<<24 | uint32(s[p+2])<<16 | uint32(s[p+3])<<8 | uint32(s[p+4])), true
	case 0xcf: // uint64
		if p+9 > len(s) {
			return 0, false
		}
		*pos = p + 9
		u := uint64(s[p+1])<<56 | uint64(s[p+2])<<48 | uint64(s[p+3])<<40 | uint64(s[p+4])<<32 |
			uint64(s[p+5])<<24 | uint64(s[p+6])<<16 | uint64(s[p+7])<<8 | uint64(s[p+8])
		return int64(u), true
	case 0xd0: // int8
		if p+2 > len(s) {
			return 0, false
		}
		*pos = p + 2
		return int64(int8(s[p+1])), true
	case 0xd1: // int16
		if p+3 > len(s) {
			return 0, false
		}
		*pos = p + 3
		return int64(int16(uint16(s[p+1])<<8 | uint16(s[p+2]))), true
	case 0xd2: // int32
		if p+5 > len(s) {
			return 0, false
		}
		*pos = p + 5
		return int64(int32(uint32(s[p+1])<<24 | uint32(s[p+2])<<16 | uint32(s[p+3])<<8 | uint32(s[p+4]))), true
	case 0xd3: // int64
		if p+9 > len(s) {
			return 0, false
		}
		*pos = p + 9
		u := uint64(s[p+1])<<56 | uint64(s[p+2])<<48 | uint64(s[p+3])<<40 | uint64(s[p+4])<<32 |
			uint64(s[p+5])<<24 | uint64(s[p+6])<<16 | uint64(s[p+7])<<8 | uint64(s[p+8])
		return int64(u), true
	default:
		return 0, false
	}
}

func mpReadBool(s string, pos *int) (bool, bool) {
	p := *pos
	if p >= len(s) {
		return false, false
	}
	switch s[p] {
	case 0xc2:
		*pos = p + 1
		return false, true
	case 0xc3:
		*pos = p + 1
		return true, true
	default:
		return false, false
	}
}

const mpMaxSkipDepth = 16

func mpSkipValue(s string, pos *int, depth int) bool {
	if depth > mpMaxSkipDepth {
		return false
	}
	p := *pos
	if p >= len(s) {
		return false
	}
	b := s[p]
	switch {
	case b <= 0x7f || b >= 0xe0 || b == 0xc0 || b == 0xc2 || b == 0xc3:
		*pos = p + 1
		return true
	case b >= 0xa0 && b <= 0xbf:
		end := p + 1 + int(b&0x1f)
		if end > len(s) {
			return false
		}
		*pos = end
		return true
	case b >= 0x90 && b <= 0x9f:
		n := int(b & 0x0f)
		*pos = p + 1
		for i := 0; i < n; i++ {
			if !mpSkipValue(s, pos, depth+1) {
				return false
			}
		}
		return true
	case b >= 0x80 && b <= 0x8f:
		n := int(b & 0x0f)
		*pos = p + 1
		for i := 0; i < n*2; i++ {
			if !mpSkipValue(s, pos, depth+1) {
				return false
			}
		}
		return true
	case b == 0xcc || b == 0xd0:
		if p+2 > len(s) {
			return false
		}
		*pos = p + 2
		return true
	case b == 0xcd || b == 0xd1 || b == 0xd4:
		if p+3 > len(s) {
			return false
		}
		*pos = p + 3
		return true
	case b == 0xd5:
		if p+4 > len(s) {
			return false
		}
		*pos = p + 4
		return true
	case b == 0xca || b == 0xce || b == 0xd2:
		if p+5 > len(s) {
			return false
		}
		*pos = p + 5
		return true
	case b == 0xd6:
		if p+6 > len(s) {
			return false
		}
		*pos = p + 6
		return true
	case b == 0xcb || b == 0xcf || b == 0xd3:
		if p+9 > len(s) {
			return false
		}
		*pos = p + 9
		return true
	case b == 0xd7:
		if p+10 > len(s) {
			return false
		}
		*pos = p + 10
		return true
	case b == 0xd8:
		if p+18 > len(s) {
			return false
		}
		*pos = p + 18
		return true
	case b == 0xd9 || b == 0xc4:
		if p+2 > len(s) {
			return false
		}
		end := p + 2 + int(s[p+1])
		if end > len(s) {
			return false
		}
		*pos = end
		return true
	case b == 0xda || b == 0xc5:
		if p+3 > len(s) {
			return false
		}
		end := p + 3 + int(uint16(s[p+1])<<8|uint16(s[p+2]))
		if end > len(s) {
			return false
		}
		*pos = end
		return true
	case b == 0xdb || b == 0xc6:
		if p+5 > len(s) {
			return false
		}
		n := int(uint32(s[p+1])<<24 | uint32(s[p+2])<<16 | uint32(s[p+3])<<8 | uint32(s[p+4]))
		if n < 0 || p+5+n > len(s) {
			return false
		}
		*pos = p + 5 + n
		return true
	case b == 0xc7:
		if p+2 > len(s) {
			return false
		}
		end := p + 3 + int(s[p+1])
		if end > len(s) {
			return false
		}
		*pos = end
		return true
	case b == 0xc8:
		if p+3 > len(s) {
			return false
		}
		end := p + 4 + int(uint16(s[p+1])<<8|uint16(s[p+2]))
		if end > len(s) {
			return false
		}
		*pos = end
		return true
	case b == 0xc9:
		if p+5 > len(s) {
			return false
		}
		n := int(uint32(s[p+1])<<24 | uint32(s[p+2])<<16 | uint32(s[p+3])<<8 | uint32(s[p+4]))
		if n < 0 || p+6+n > len(s) {
			return false
		}
		*pos = p + 6 + n
		return true
	case b == 0xdc:
		if p+3 > len(s) {
			return false
		}
		n := int(uint16(s[p+1])<<8 | uint16(s[p+2]))
		*pos = p + 3
		for i := 0; i < n; i++ {
			if !mpSkipValue(s, pos, depth+1) {
				return false
			}
		}
		return true
	case b == 0xdd:
		if p+5 > len(s) {
			return false
		}
		n := int(uint32(s[p+1])<<24 | uint32(s[p+2])<<16 | uint32(s[p+3])<<8 | uint32(s[p+4]))
		if n < 0 {
			return false
		}
		*pos = p + 5
		for i := 0; i < n; i++ {
			if !mpSkipValue(s, pos, depth+1) {
				return false
			}
		}
		return true
	case b == 0xde:
		if p+3 > len(s) {
			return false
		}
		n := int(uint16(s[p+1])<<8 | uint16(s[p+2]))
		*pos = p + 3
		for i := 0; i < n*2; i++ {
			if !mpSkipValue(s, pos, depth+1) {
				return false
			}
		}
		return true
	case b == 0xdf:
		if p+5 > len(s) {
			return false
		}
		n := int(uint32(s[p+1])<<24 | uint32(s[p+2])<<16 | uint32(s[p+3])<<8 | uint32(s[p+4]))
		if n < 0 {
			return false
		}
		*pos = p + 5
		for i := 0; i < n*2; i++ {
			if !mpSkipValue(s, pos, depth+1) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
