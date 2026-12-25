package sync_handlers

import (
	"bytes"
	"net/http"
	"strconv"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
)

const maxPooledSyncJSONCap = pkg.MaxPooledJSONBufferCap

var syncJSONBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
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
