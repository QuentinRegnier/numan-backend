package lite_models

import (
	"encoding/binary"
	"math"
	"unsafe"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

type MemberSettingsLite struct {
	IsMuted           int   `bson:"is_muted" json:"is_muted" msgpack:"is_muted"`
	MuteExpireAt      int64 `bson:"mute_expire_at" json:"mute_expire_at" msgpack:"mute_expire_at"`
	Pinned            int   `bson:"pinned" json:"pinned" msgpack:"pinned"`
	MediaAutoDownload bool  `bson:"media_auto_download" json:"media_auto_download" msgpack:"media_auto_download"`
	RestrictedUntil   int64 `json:"restricted_until" bson:"restricted_until" msgpack:"restricted_until"`
}

// Validate vérifie les invariants métier des paramètres allégés d'un membre.
func (p *MemberSettingsLite) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Les paramètres allégés du membre sont nuls.", nil)
	}
	if p.IsMuted < 0 || p.IsMuted > 2 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le mode silencieux doit être compris entre 0 et 2.", nil)
	}
	if p.MuteExpireAt < -1 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La date d'expiration du mode silencieux est invalide.", nil)
	}
	if p.Pinned < -1 || p.Pinned >= variables.MaxPinConversation {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'index d'épinglage est invalide.", nil)
	}
	if p.RestrictedUntil < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La durée de restriction ne peut pas être négative.", nil)
	}
	return nil
}

type MemberLiteRequest struct {
	ConversationID    int64              `bson:"conversation_id" json:"conversation_id" msgpack:"conversation_id"`
	UserID            int64              `bson:"user_id" json:"user_id" msgpack:"user_id"`
	Role              int                `bson:"role" json:"role" msgpack:"role"`
	Settings          MemberSettingsLite `bson:"settings" json:"settings" msgpack:"settings"`
	UnreadCount       int                `bson:"unread_count" json:"unread_count" msgpack:"unread_count"`
	FrozenMessageID   int64              `bson:"frozen_message_id" json:"frozen_message_id" msgpack:"frozen_message_id"`
	LastReadMessageID int64              `bson:"last_read_message_id" json:"last_read_message_id" msgpack:"last_read_message_id"` // ✅ NOUVEAU
	JoinedAt          int64              `bson:"joined_at" json:"joined_at" msgpack:"joined_at"`
}

// Validate vérifie les invariants métier d'un membre allégé en cache.
func (p *MemberLiteRequest) Validate() error {
	if p == nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le payload allégé du membre est nul.", nil)
	}
	if p.ConversationID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de conversation du membre doit être strictement positif.", nil)
	}
	if p.UserID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur du membre doit être strictement positif.", nil)
	}
	if p.Role < variables.MemberRolePendingApproval || p.Role > variables.MemberRoleOwner {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le rôle du membre est invalide.", nil)
	}
	if p.UnreadCount < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le compteur de messages non lus ne peut pas être négatif.", nil)
	}
	if p.FrozenMessageID < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de message figé ne peut pas être négatif.", nil)
	}
	if p.LastReadMessageID < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant du dernier message lu ne peut pas être négatif.", nil)
	}
	if p.JoinedAt < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'horodatage d'adhésion ne peut pas être négatif.", nil)
	}
	return p.Settings.Validate()
}

// ============================================================================
// FAST ZERO-ALLOC MSGPACK CODEC (100% WIRE-COMPATIBLE WITH vmihailenco/msgpack/v5)
// ============================================================================

// Pre-encoded MsgPack fixstr field keys matching MemberLiteRequest & MemberSettingsLite struct tags.
const (
	mpKeyConversationID    = "\xafconversation_id"
	mpKeyUserID            = "\xa7user_id"
	mpKeyRole              = "\xa4role"
	mpKeySettings          = "\xa8settings"
	mpKeyUnreadCount       = "\xacunread_count"
	mpKeyFrozenMessageID   = "\xb1frozen_message_id"
	mpKeyLastReadMessageID = "\xb4last_read_message_id"
	mpKeyJoinedAt          = "\xa9joined_at"

	mpKeyIsMuted           = "\xa8is_muted"
	mpKeyMuteExpireAt      = "\xaemute_expire_at"
	mpKeyPinned            = "\xa6pinned"
	mpKeyMediaAutoDownload = "\xb3media_auto_download"
	mpKeyRestrictedUntil   = "\xb0restricted_until"
)

func appendMsgPackInt64(dst []byte, v int64) []byte {
	if v >= 0 {
		if v <= 127 {
			return append(dst, byte(v))
		}
		if v <= math.MaxUint8 {
			return append(dst, 0xcc, byte(v))
		}
		if v <= math.MaxUint16 {
			return append(dst, 0xcd, byte(v>>8), byte(v))
		}
		if v <= math.MaxUint32 {
			return append(dst, 0xce, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
		}
		u := uint64(v)
		return append(dst, 0xcf, byte(u>>56), byte(u>>48), byte(u>>40), byte(u>>32), byte(u>>24), byte(u>>16), byte(u>>8), byte(u))
	}
	if v >= -32 {
		return append(dst, byte(int8(v)))
	}
	if v >= math.MinInt8 {
		return append(dst, 0xd0, byte(int8(v)))
	}
	if v >= math.MinInt16 {
		return append(dst, 0xd1, byte(v>>8), byte(v))
	}
	if v >= math.MinInt32 {
		return append(dst, 0xd2, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	}
	u := uint64(v)
	return append(dst, 0xd3, byte(u>>56), byte(u>>48), byte(u>>40), byte(u>>32), byte(u>>24), byte(u>>16), byte(u>>8), byte(u))
}

// AppendMemberSettingsLiteMsgPack sérialise MemberSettingsLite au format MsgPack standard sans allocation.
func AppendMemberSettingsLiteMsgPack(dst []byte, s *MemberSettingsLite) []byte {
	dst = append(dst, 0x85) // fixmap(5)
	dst = append(dst, mpKeyIsMuted...)
	dst = appendMsgPackInt64(dst, int64(s.IsMuted))
	dst = append(dst, mpKeyMuteExpireAt...)
	dst = appendMsgPackInt64(dst, s.MuteExpireAt)
	dst = append(dst, mpKeyPinned...)
	dst = appendMsgPackInt64(dst, int64(s.Pinned))
	dst = append(dst, mpKeyMediaAutoDownload...)
	if s.MediaAutoDownload {
		dst = append(dst, 0xc3)
	} else {
		dst = append(dst, 0xc2)
	}
	dst = append(dst, mpKeyRestrictedUntil...)
	dst = appendMsgPackInt64(dst, s.RestrictedUntil)
	return dst
}

// AppendMemberLiteMsgPack sérialise MemberLiteRequest au format MsgPack standard
// (100% compatible filaire avec vmihailenco/msgpack/v5) sans réflexion ni allocation.
func AppendMemberLiteMsgPack(dst []byte, m *MemberLiteRequest) []byte {
	dst = append(dst, 0x88) // fixmap(8)
	dst = append(dst, mpKeyConversationID...)
	dst = appendMsgPackInt64(dst, m.ConversationID)
	dst = append(dst, mpKeyUserID...)
	dst = appendMsgPackInt64(dst, m.UserID)
	dst = append(dst, mpKeyRole...)
	dst = appendMsgPackInt64(dst, int64(m.Role))
	dst = append(dst, mpKeySettings...)
	dst = AppendMemberSettingsLiteMsgPack(dst, &m.Settings)
	dst = append(dst, mpKeyUnreadCount...)
	dst = appendMsgPackInt64(dst, int64(m.UnreadCount))
	dst = append(dst, mpKeyFrozenMessageID...)
	dst = appendMsgPackInt64(dst, m.FrozenMessageID)
	dst = append(dst, mpKeyLastReadMessageID...)
	dst = appendMsgPackInt64(dst, m.LastReadMessageID)
	dst = append(dst, mpKeyJoinedAt...)
	dst = appendMsgPackInt64(dst, m.JoinedAt)
	return dst
}

// DecodeMemberLiteMsgPackString désérialise MemberLiteRequest depuis une string MsgPack sans copie ni allocation.
func DecodeMemberLiteMsgPackString(src string, out *MemberLiteRequest) error {
	if len(src) == 0 {
		return numan_error.New("msgpack: empty input")
	}
	return DecodeMemberLiteMsgPack(unsafe.Slice(unsafe.StringData(src), len(src)), out)
}

// DecodeMemberLiteMsgPack désérialise MemberLiteRequest depuis des octets MsgPack
// (100% compatible avec toute sortie vmihailenco/msgpack/v5) sans réflexion ni allocation.
func DecodeMemberLiteMsgPack(src []byte, out *MemberLiteRequest) error {
	*out = MemberLiteRequest{}
	n, pos, err := readMsgPackMapLen(src, 0)
	if err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		var key []byte
		key, pos, err = readMsgPackBytesOrStr(src, pos)
		if err != nil {
			return err
		}
		switch string(key) {
		case "conversation_id":
			out.ConversationID, pos, err = readMsgPackInt64(src, pos)
		case "user_id":
			out.UserID, pos, err = readMsgPackInt64(src, pos)
		case "role":
			var v int64
			v, pos, err = readMsgPackInt64(src, pos)
			out.Role = int(v)
		case "settings":
			pos, err = decodeMemberSettingsLiteMsgPack(src, pos, &out.Settings)
		case "unread_count":
			var v int64
			v, pos, err = readMsgPackInt64(src, pos)
			out.UnreadCount = int(v)
		case "frozen_message_id":
			out.FrozenMessageID, pos, err = readMsgPackInt64(src, pos)
		case "last_read_message_id":
			out.LastReadMessageID, pos, err = readMsgPackInt64(src, pos)
		case "joined_at":
			out.JoinedAt, pos, err = readMsgPackInt64(src, pos)
		default:
			pos, err = skipMsgPackValue(src, pos)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func decodeMemberSettingsLiteMsgPack(src []byte, pos int, out *MemberSettingsLite) (int, error) {
	if pos < len(src) && src[pos] == 0xc0 { // nil
		return pos + 1, nil
	}
	n, pos, err := readMsgPackMapLen(src, pos)
	if err != nil {
		return pos, err
	}
	for i := 0; i < n; i++ {
		var key []byte
		key, pos, err = readMsgPackBytesOrStr(src, pos)
		if err != nil {
			return pos, err
		}
		switch string(key) {
		case "is_muted":
			var v int64
			v, pos, err = readMsgPackInt64(src, pos)
			out.IsMuted = int(v)
		case "mute_expire_at":
			out.MuteExpireAt, pos, err = readMsgPackInt64(src, pos)
		case "pinned":
			var v int64
			v, pos, err = readMsgPackInt64(src, pos)
			out.Pinned = int(v)
		case "media_auto_download":
			out.MediaAutoDownload, pos, err = readMsgPackBool(src, pos)
		case "restricted_until":
			out.RestrictedUntil, pos, err = readMsgPackInt64(src, pos)
		default:
			pos, err = skipMsgPackValue(src, pos)
		}
		if err != nil {
			return pos, err
		}
	}
	return pos, nil
}

func readMsgPackMapLen(src []byte, pos int) (int, int, error) {
	if pos >= len(src) {
		return 0, pos, numan_error.New("msgpack: unexpected EOF reading map header")
	}
	b := src[pos]
	if b >= 0x80 && b <= 0x8f {
		return int(b & 0x0f), pos + 1, nil
	}
	if b == 0xde {
		if pos+3 > len(src) {
			return 0, pos, numan_error.New("msgpack: truncated map16")
		}
		return int(binary.BigEndian.Uint16(src[pos+1 : pos+3])), pos + 3, nil
	}
	if b == 0xdf {
		if pos+5 > len(src) {
			return 0, pos, numan_error.New("msgpack: truncated map32")
		}
		return int(binary.BigEndian.Uint32(src[pos+1 : pos+5])), pos + 5, nil
	}
	return 0, pos, numan_error.New("msgpack: expected map header")
}

func readMsgPackBytesOrStr(src []byte, pos int) ([]byte, int, error) {
	if pos >= len(src) {
		return nil, pos, numan_error.New("msgpack: unexpected EOF reading string")
	}
	b := src[pos]
	var n int
	switch {
	case b >= 0xa0 && b <= 0xbf:
		n = int(b & 0x1f)
		pos++
	case b == 0xd9 || b == 0xc4:
		if pos+2 > len(src) {
			return nil, pos, numan_error.New("msgpack: truncated str8")
		}
		n = int(src[pos+1])
		pos += 2
	case b == 0xda || b == 0xc5:
		if pos+3 > len(src) {
			return nil, pos, numan_error.New("msgpack: truncated str16")
		}
		n = int(binary.BigEndian.Uint16(src[pos+1 : pos+3]))
		pos += 3
	case b == 0xdb || b == 0xc6:
		if pos+5 > len(src) {
			return nil, pos, numan_error.New("msgpack: truncated str32")
		}
		n = int(binary.BigEndian.Uint32(src[pos+1 : pos+5]))
		pos += 5
	default:
		return nil, pos, numan_error.New("msgpack: expected string key")
	}
	if pos+n > len(src) {
		return nil, pos, numan_error.New("msgpack: truncated string payload")
	}
	return src[pos : pos+n], pos + n, nil
}

func readMsgPackInt64(src []byte, pos int) (int64, int, error) {
	if pos >= len(src) {
		return 0, pos, numan_error.New("msgpack: unexpected EOF reading int")
	}
	b := src[pos]
	if b <= 0x7f {
		return int64(b), pos + 1, nil
	}
	if b >= 0xe0 {
		return int64(int8(b)), pos + 1, nil
	}
	switch b {
	case 0xc0:
		return 0, pos + 1, nil
	case 0xcc:
		if pos+2 > len(src) {
			return 0, pos, numan_error.New("msgpack: truncated uint8")
		}
		return int64(src[pos+1]), pos + 2, nil
	case 0xcd:
		if pos+3 > len(src) {
			return 0, pos, numan_error.New("msgpack: truncated uint16")
		}
		return int64(binary.BigEndian.Uint16(src[pos+1 : pos+3])), pos + 3, nil
	case 0xce:
		if pos+5 > len(src) {
			return 0, pos, numan_error.New("msgpack: truncated uint32")
		}
		return int64(binary.BigEndian.Uint32(src[pos+1 : pos+5])), pos + 5, nil
	case 0xcf:
		if pos+9 > len(src) {
			return 0, pos, numan_error.New("msgpack: truncated uint64")
		}
		return int64(binary.BigEndian.Uint64(src[pos+1 : pos+9])), pos + 9, nil
	case 0xd0:
		if pos+2 > len(src) {
			return 0, pos, numan_error.New("msgpack: truncated int8")
		}
		return int64(int8(src[pos+1])), pos + 2, nil
	case 0xd1:
		if pos+3 > len(src) {
			return 0, pos, numan_error.New("msgpack: truncated int16")
		}
		return int64(int16(binary.BigEndian.Uint16(src[pos+1 : pos+3]))), pos + 3, nil
	case 0xd2:
		if pos+5 > len(src) {
			return 0, pos, numan_error.New("msgpack: truncated int32")
		}
		return int64(int32(binary.BigEndian.Uint32(src[pos+1 : pos+5]))), pos + 5, nil
	case 0xd3:
		if pos+9 > len(src) {
			return 0, pos, numan_error.New("msgpack: truncated int64")
		}
		return int64(binary.BigEndian.Uint64(src[pos+1 : pos+9])), pos + 9, nil
	default:
		return 0, pos, numan_error.New("msgpack: expected integer")
	}
}

func readMsgPackBool(src []byte, pos int) (bool, int, error) {
	if pos >= len(src) {
		return false, pos, numan_error.New("msgpack: unexpected EOF reading bool")
	}
	switch src[pos] {
	case 0xc2, 0xc0:
		return false, pos + 1, nil
	case 0xc3:
		return true, pos + 1, nil
	default:
		return false, pos, numan_error.New("msgpack: expected bool")
	}
}

func skipMsgPackValue(src []byte, pos int) (int, error) {
	if pos >= len(src) {
		return pos, numan_error.New("msgpack: unexpected EOF skipping value")
	}
	b := src[pos]
	switch {
	case b <= 0x7f || b >= 0xe0 || b == 0xc0 || b == 0xc2 || b == 0xc3:
		return pos + 1, nil
	case b >= 0xa0 && b <= 0xbf:
		end := pos + 1 + int(b&0x1f)
		if end > len(src) {
			return pos, numan_error.New("msgpack: truncated fixstr")
		}
		return end, nil
	case b >= 0x90 && b <= 0x9f:
		n := int(b & 0x0f)
		pos++
		for i := 0; i < n; i++ {
			var err error
			pos, err = skipMsgPackValue(src, pos)
			if err != nil {
				return pos, err
			}
		}
		return pos, nil
	case b >= 0x80 && b <= 0x8f:
		n := int(b & 0x0f)
		pos++
		for i := 0; i < n*2; i++ {
			var err error
			pos, err = skipMsgPackValue(src, pos)
			if err != nil {
				return pos, err
			}
		}
		return pos, nil
	}
	switch b {
	case 0xcc, 0xd0:
		return checkEnd(src, pos+2)
	case 0xcd, 0xd1, 0xd4:
		return checkEnd(src, pos+3)
	case 0xd5:
		return checkEnd(src, pos+4)
	case 0xce, 0xd2, 0xca:
		return checkEnd(src, pos+5)
	case 0xd6:
		return checkEnd(src, pos+6)
	case 0xcf, 0xd3, 0xcb:
		return checkEnd(src, pos+9)
	case 0xd7:
		return checkEnd(src, pos+10)
	case 0xd8:
		return checkEnd(src, pos+18)
	case 0xc4, 0xd9:
		if pos+2 > len(src) {
			return pos, numan_error.New("msgpack: truncated len8")
		}
		return checkEnd(src, pos+2+int(src[pos+1]))
	case 0xc5, 0xda:
		if pos+3 > len(src) {
			return pos, numan_error.New("msgpack: truncated len16")
		}
		return checkEnd(src, pos+3+int(binary.BigEndian.Uint16(src[pos+1:pos+3])))
	case 0xc6, 0xdb:
		if pos+5 > len(src) {
			return pos, numan_error.New("msgpack: truncated len32")
		}
		return checkEnd(src, pos+5+int(binary.BigEndian.Uint32(src[pos+1:pos+5])))
	case 0xc7:
		if pos+3 > len(src) {
			return pos, numan_error.New("msgpack: truncated ext8")
		}
		return checkEnd(src, pos+3+int(src[pos+1]))
	case 0xc8:
		if pos+4 > len(src) {
			return pos, numan_error.New("msgpack: truncated ext16")
		}
		return checkEnd(src, pos+4+int(binary.BigEndian.Uint16(src[pos+1:pos+3])))
	case 0xc9:
		if pos+6 > len(src) {
			return pos, numan_error.New("msgpack: truncated ext32")
		}
		return checkEnd(src, pos+6+int(binary.BigEndian.Uint32(src[pos+1:pos+5])))
	case 0xdc:
		if pos+3 > len(src) {
			return pos, numan_error.New("msgpack: truncated array16")
		}
		n := int(binary.BigEndian.Uint16(src[pos+1 : pos+3]))
		pos += 3
		for i := 0; i < n; i++ {
			var err error
			pos, err = skipMsgPackValue(src, pos)
			if err != nil {
				return pos, err
			}
		}
		return pos, nil
	case 0xdd:
		if pos+5 > len(src) {
			return pos, numan_error.New("msgpack: truncated array32")
		}
		n := int(binary.BigEndian.Uint32(src[pos+1 : pos+5]))
		pos += 5
		for i := 0; i < n; i++ {
			var err error
			pos, err = skipMsgPackValue(src, pos)
			if err != nil {
				return pos, err
			}
		}
		return pos, nil
	case 0xde:
		if pos+3 > len(src) {
			return pos, numan_error.New("msgpack: truncated map16")
		}
		n := int(binary.BigEndian.Uint16(src[pos+1 : pos+3]))
		pos += 3
		for i := 0; i < n*2; i++ {
			var err error
			pos, err = skipMsgPackValue(src, pos)
			if err != nil {
				return pos, err
			}
		}
		return pos, nil
	case 0xdf:
		if pos+5 > len(src) {
			return pos, numan_error.New("msgpack: truncated map32")
		}
		n := int(binary.BigEndian.Uint32(src[pos+1 : pos+5]))
		pos += 5
		for i := 0; i < n*2; i++ {
			var err error
			pos, err = skipMsgPackValue(src, pos)
			if err != nil {
				return pos, err
			}
		}
		return pos, nil
	default:
		return pos, numan_error.New("msgpack: unsupported tag")
	}
}

func checkEnd(src []byte, end int) (int, error) {
	if end > len(src) {
		return len(src), numan_error.New("msgpack: truncated value")
	}
	return end, nil
}
