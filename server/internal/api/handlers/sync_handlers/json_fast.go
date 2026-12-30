package sync_handlers

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
)

const (
	maxPooledSyncJSONCap         = pkg.MaxPooledJSONBufferCap
	maxPooledSyncMessagesJSONCap = 256 * 1024
)

var syncJSONBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
}

var syncMessagesJSONBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 16*1024)
		return &b
	},
}

var emptySyncMessagesJSON = []byte(`{"messages":[],"has_more":false,"next_cursor":{"timestamp_ms":0,"message_id":0,"valid":false}}`)

// bindSyncMessagesInputFast lit et désérialise SyncMessagesInput via un buffer poolé + goccy/go-json
// sans invoquer la réflexion validator/v10 (la validation métier stricte est garantie par input.Validate()).
func bindSyncMessagesInputFast(c *gin.Context, dst *sync_models.SyncMessagesInput) error {
	if c.Request == nil || c.Request.Body == nil {
		return numan_error.New("request body is empty")
	}
	buf := syncJSONBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	if cl := c.Request.ContentLength; cl > 0 && cl <= maxPooledSyncJSONCap {
		buf.Grow(int(cl))
	}
	_, err := io.Copy(buf, c.Request.Body)
	if err == nil {
		err = pkg.Unmarshal(buf.Bytes(), dst)
	}
	if buf.Cap() <= maxPooledSyncJSONCap {
		buf.Reset()
		syncJSONBufPool.Put(buf)
	}
	return err
}

// bindJSONFast délègue au codec central pkg.BindJSON (goccy/go-json + buffer poolé 64 KiB + validateur Gin).
func bindJSONFast(c *gin.Context, dst any) error {
	return pkg.BindJSON(c, dst)
}

// writeJSONFast délègue au codec central pkg.WriteJSON (goccy/go-json).
func writeJSONFast(c *gin.Context, status int, v any) {
	pkg.WriteJSON(c, status, v)
}

// writeGetDeltasOutputFast sérialise GetDeltasOutput sans réflexion (100 % identique à encoding/json).
// Utilise la stack pour <= 12 IDs et un buffer poolé pour les lots importants (zéro growSlice répété).
func writeGetDeltasOutputFast(c *gin.Context, status int, out sync_models.GetDeltasOutput) {
	if len(out.ModifiedConversationIDs) <= 12 {
		var stack [192]byte
		buf := stack[:0]
		buf = append(buf, `{"modified_conversation_ids":[`...)
		for i, id := range out.ModifiedConversationIDs {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = strconv.AppendInt(buf, id, 10)
		}
		buf = append(buf, `]}`...)

		c.Writer.Header().Set("Content-Type", pkg.JSONContentType)
		c.Writer.WriteHeader(status)
		_, _ = c.Writer.Write(buf)
		return
	}

	b := syncJSONBufPool.Get().(*bytes.Buffer)
	b.Reset()
	defer func() {
		if b.Cap() <= maxPooledSyncJSONCap {
			syncJSONBufPool.Put(b)
		}
	}()
	needed := 32 + len(out.ModifiedConversationIDs)*12
	b.Grow(needed)
	raw := b.AvailableBuffer()
	raw = append(raw, `{"modified_conversation_ids":[`...)
	for i, id := range out.ModifiedConversationIDs {
		if i > 0 {
			raw = append(raw, ',')
		}
		raw = strconv.AppendInt(raw, id, 10)
	}
	raw = append(raw, `]}`...)

	c.Writer.Header().Set("Content-Type", pkg.JSONContentType)
	c.Writer.WriteHeader(status)
	_, _ = c.Writer.Write(raw)
}

// writeSyncInboxNoUpdateFast sérialise SyncInboxOutput lorsque NeedUpdate == false sans réflexion.
func writeSyncInboxNoUpdateFast(c *gin.Context, serverUpdated int64) {
	var stack [64]byte
	buf := stack[:0]
	buf = append(buf, `{"need_update":false,"server_updated":`...)
	buf = strconv.AppendInt(buf, serverUpdated, 10)
	buf = append(buf, '}')

	c.Writer.Header().Set("Content-Type", pkg.JSONContentType)
	c.Writer.WriteHeader(http.StatusOK)
	_, _ = c.Writer.Write(buf)
}

// writeSyncActivityNoUpdateFast sérialise SyncActivityOutput lorsque NeedUpdate == false sans réflexion.
func writeSyncActivityNoUpdateFast(c *gin.Context, serverUpdated int64) {
	var stack [64]byte
	buf := stack[:0]
	buf = append(buf, `{"need_update":false,"server_updated":`...)
	buf = strconv.AppendInt(buf, serverUpdated, 10)
	buf = append(buf, '}')

	c.Writer.Header().Set("Content-Type", pkg.JSONContentType)
	c.Writer.WriteHeader(http.StatusOK)
	_, _ = c.Writer.Write(buf)
}

const hexDigits = "0123456789abcdef"

// appendJSONString encode une chaîne JSON compatible 100 % avec encoding/json (HTML-safe,
// U+2028/U+2029 et UTF-8 invalide -> \ufffd) sans aucune allocation intermédiaire.
func appendJSONString(dst []byte, s string) []byte {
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
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0x0f])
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
			i++
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			if start < i {
				dst = append(dst, s[start:i]...)
			}
			dst = append(dst, `\u202`...)
			dst = append(dst, hexDigits[r&0x0f])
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

// writeSyncMessagesOutputFast sérialise SyncMessagesOutput sans réflexion (100 % identique à encoding/json)
// dans un buffer poolé (zéro réallocation pour les lots jusqu'à 256 KiB).
func writeSyncMessagesOutputFast(c *gin.Context, status int, out sync_models.SyncMessagesOutput) {
	if len(out.Messages) == 0 {
		c.Writer.Header().Set("Content-Type", pkg.JSONContentType)
		c.Writer.WriteHeader(status)
		if out.Messages == nil {
			_, _ = c.Writer.Write([]byte(`{"messages":null}`))
			return
		}
		_, _ = c.Writer.Write(emptySyncMessagesJSON)
		return
	}

	bufPtr := syncMessagesJSONBufPool.Get().(*[]byte)
	raw := (*bufPtr)[:0]
	needed := 16 + len(out.Messages)*384
	if cap(raw) < needed {
		raw = make([]byte, 0, needed)
	}
	defer func() {
		if cap(raw) <= maxPooledSyncMessagesJSONCap {
			*bufPtr = raw[:0]
			syncMessagesJSONBufPool.Put(bufPtr)
		}
	}()

	raw = append(raw, `{"messages":[`...)
	for i := range out.Messages {
		if i > 0 {
			raw = append(raw, ',')
		}
		m := &out.Messages[i]
		raw = append(raw, `{"attachments":`...)
		if m.Attachments == nil {
			raw = append(raw, "null"...)
		} else {
			attBytes, errAtt := pkg.Marshal(m.Attachments)
			if errAtt != nil {
				numan_error.RespondWithError(c, numan_error.NewInternal(errAtt))
				return
			}
			raw = append(raw, attBytes...)
		}

		raw = append(raw, `,"content":`...)
		raw = appendJSONString(raw, m.Content)

		raw = append(raw, `,"id":`...)
		raw = strconv.AppendInt(raw, m.ID, 10)

		raw = append(raw, `,"conversation_id":`...)
		raw = strconv.AppendInt(raw, m.ConversationID, 10)

		raw = append(raw, `,"sender_id":`...)
		raw = strconv.AppendInt(raw, m.SenderID, 10)

		raw = append(raw, `,"message_type":`...)
		raw = strconv.AppendInt(raw, int64(m.MessageType), 10)

		raw = append(raw, `,"created_at":`...)
		raw = strconv.AppendInt(raw, m.CreatedAt, 10)

		raw = append(raw, `,"updated_at":`...)
		raw = strconv.AppendInt(raw, m.UpdatedAt, 10)

		if m.Visibility {
			raw = append(raw, `,"visibility":true`...)
		} else {
			raw = append(raw, `,"visibility":false`...)
		}

		if m.AllowNewReactions {
			raw = append(raw, `,"allow_new_reactions":true`...)
		} else {
			raw = append(raw, `,"allow_new_reactions":false`...)
		}

		raw = append(raw, `,"sender_username":`...)
		raw = appendJSONString(raw, m.SenderUsername)

		if m.SenderIsDeleted {
			raw = append(raw, `,"sender_is_deleted":true`...)
		}

		raw = append(raw, `,"sender_avatar":{"media_id":`...)
		raw = strconv.AppendInt(raw, m.SenderAvatar.MediaID, 10)
		raw = append(raw, `,"url":`...)
		raw = appendJSONString(raw, m.SenderAvatar.URL)
		raw = append(raw, '}')

		if m.SenderAvatarCommunityID != 0 {
			raw = append(raw, `,"sender_avatar_community_id":`...)
			raw = strconv.AppendInt(raw, m.SenderAvatarCommunityID, 10)
		}

		raw = append(raw, `,"reaction_counts":`...)
		if len(m.ReactionCounts) == 0 {
			raw = append(raw, "{}"...)
		} else if len(m.ReactionCounts) == 1 {
			raw = append(raw, '{')
			for k, v := range m.ReactionCounts {
				raw = appendJSONString(raw, k)
				raw = append(raw, ':')
				raw = strconv.AppendInt(raw, int64(v), 10)
			}
			raw = append(raw, '}')
		} else {
			var stackKeys [8]string
			var keys []string
			if len(m.ReactionCounts) <= len(stackKeys) {
				keys = stackKeys[:0]
			} else {
				keys = make([]string, 0, len(m.ReactionCounts))
			}
			for k := range m.ReactionCounts {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			raw = append(raw, '{')
			for j, k := range keys {
				if j > 0 {
					raw = append(raw, ',')
				}
				raw = appendJSONString(raw, k)
				raw = append(raw, ':')
				raw = strconv.AppendInt(raw, int64(m.ReactionCounts[k]), 10)
			}
			raw = append(raw, '}')
		}

		raw = append(raw, `,"user_reaction":`...)
		raw = appendJSONString(raw, m.UserReaction)
		raw = append(raw, '}')
	}
	raw = append(raw, `],"has_more":`...)
	if out.HasMore {
		raw = append(raw, "true"...)
	} else {
		raw = append(raw, "false"...)
	}
	raw = append(raw, `,"next_cursor":{"timestamp_ms":`...)
	raw = strconv.AppendInt(raw, out.NextCursor.TimestampMs, 10)
	raw = append(raw, `,"message_id":`...)
	raw = strconv.AppendInt(raw, out.NextCursor.MessageID, 10)
	raw = append(raw, `,"valid":`...)
	if out.NextCursor.Valid {
		raw = append(raw, "true}}"...)
	} else {
		raw = append(raw, "false}}"...)
	}

	c.Writer.Header().Set("Content-Type", pkg.JSONContentType)
	c.Writer.WriteHeader(status)
	_, _ = c.Writer.Write(raw)
}
