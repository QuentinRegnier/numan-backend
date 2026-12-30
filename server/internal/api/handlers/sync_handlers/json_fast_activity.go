package sync_handlers

import (
	"bytes"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
)

const hexDigitsActivity = "0123456789abcdef"

var syncActivityJSONBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

// writeSyncActivityOutputFast sérialise SyncActivityOutput sans réflexion ni allocation par notification,
// avec un rendu strictement identique octet par octet à encoding/json (échappement HTML/contrôle/UTF-8 inclus).
func writeSyncActivityOutputFast(c *gin.Context, status int, out sync_models.SyncActivityOutput) {
	if len(out.Notifications) == 0 {
		var stack [64]byte
		buf := stack[:0]
		if out.NeedUpdate {
			buf = append(buf, `{"need_update":true,"server_updated":`...)
		} else {
			buf = append(buf, `{"need_update":false,"server_updated":`...)
		}
		buf = strconv.AppendInt(buf, out.ServerUpdated, 10)
		buf = append(buf, '}')

		c.Writer.Header().Set("Content-Type", pkg.JSONContentType)
		c.Writer.WriteHeader(status)
		_, _ = c.Writer.Write(buf)
		return
	}

	b := syncActivityJSONBufPool.Get().(*bytes.Buffer)
	b.Reset()
	defer func() {
		if b.Cap() <= pkg.MaxPooledJSONBufferCap {
			syncActivityJSONBufPool.Put(b)
		}
	}()

	// Estimation haute par notification (~220 octets en moyenne) pour éviter tout growSlice en cours de route.
	b.Grow(64 + len(out.Notifications)*224)
	buf := b.AvailableBuffer()

	if out.NeedUpdate {
		buf = append(buf, `{"need_update":true,"server_updated":`...)
	} else {
		buf = append(buf, `{"need_update":false,"server_updated":`...)
	}
	buf = strconv.AppendInt(buf, out.ServerUpdated, 10)
	buf = append(buf, `,"notifications":[`...)

	for i := range out.Notifications {
		n := &out.Notifications[i]
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, `{"id":`...)
		buf = strconv.AppendInt(buf, n.ID, 10)
		buf = append(buf, `,"type":`...)
		buf = appendJSONStringActivity(buf, n.Type)
		buf = append(buf, `,"target_id":`...)
		buf = strconv.AppendInt(buf, n.TargetID, 10)
		if n.IsRead {
			buf = append(buf, `,"is_read":true,"created_at":`...)
		} else {
			buf = append(buf, `,"is_read":false,"created_at":`...)
		}
		buf = strconv.AppendInt(buf, n.CreatedAt, 10)
		buf = append(buf, `,"actor_id":`...)
		buf = strconv.AppendInt(buf, n.ActorID, 10)
		buf = append(buf, `,"actor_username":`...)
		buf = appendJSONStringActivity(buf, n.ActorUsername)
		buf = append(buf, `,"actor_avatar":{"media_id":`...)
		buf = strconv.AppendInt(buf, n.ActorAvatar.MediaID, 10)
		buf = append(buf, `,"url":`...)
		buf = appendJSONStringActivity(buf, n.ActorAvatar.URL)
		buf = append(buf, '}')
		if n.ActorAvatarCommunityID != 0 {
			buf = append(buf, `,"actor_avatar_community_id":`...)
			buf = strconv.AppendInt(buf, n.ActorAvatarCommunityID, 10)
		}
		buf = append(buf, '}')
	}

	buf = append(buf, "]}"...)

	c.Writer.Header().Set("Content-Type", pkg.JSONContentType)
	c.Writer.WriteHeader(status)
	_, _ = c.Writer.Write(buf)
}

// appendJSONStringActivity ajoute une chaîne encodée JSON (avec guillemets) strictement conforme
// à encoding/json (y compris l'échappement de <, >, &, U+2028, U+2029 et UTF-8 invalide).
func appendJSONStringActivity(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			switch b {
			case '"', '\\':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				// Contrôles < 0x20 restants et HTML (<, >, &) encodés en \u00XX comme encoding/json.
				dst = append(dst, '\\', 'u', '0', '0', hexDigitsActivity[b>>4], hexDigitsActivity[b&0x0f])
			}
			i++
			start = i
			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\ufffd`...)
			i += size
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, '\\', 'u', '2', '0', '2', hexDigitsActivity[r&0x0f])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}
