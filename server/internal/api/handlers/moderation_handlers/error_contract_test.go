package moderation_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandlers_ErrorContractAndNoDoubleWrap(t *testing.T) {
	gin.SetMode(gin.TestMode)

	handlers := []struct {
		name        string
		fn          gin.HandlerFunc
		expectsJSON bool
	}{
		{name: "ClaimTicketHandler", fn: moderation_handlers.ClaimTicketHandler, expectsJSON: true},
		{name: "CloseTicketHandler", fn: moderation_handlers.CloseTicketHandler, expectsJSON: true},
		{name: "EscalateTicketHandler", fn: moderation_handlers.EscalateTicketHandler, expectsJSON: true},
		{name: "FinalVoteBlameHandler", fn: moderation_handlers.FinalVoteBlameHandler, expectsJSON: true},
		{name: "GetModerationQueueHandler", fn: moderation_handlers.GetModerationQueueHandler, expectsJSON: true},
		{name: "ModBatchLikeHandler", fn: moderation_handlers.ModBatchLikeHandler, expectsJSON: true},
		{name: "ProposeBlameHandler", fn: moderation_handlers.ProposeBlameHandler, expectsJSON: true},
		{name: "ReleaseTicketHandler", fn: moderation_handlers.ReleaseTicketHandler, expectsJSON: true},
		{name: "ReplyTicketInfoHandler", fn: moderation_handlers.ReplyTicketInfoHandler, expectsJSON: true},
		{name: "RequestTicketInfoHandler", fn: moderation_handlers.RequestTicketInfoHandler, expectsJSON: true},
		{name: "ReviewBlameHandler", fn: moderation_handlers.ReviewBlameHandler, expectsJSON: true},
		{name: "ReviewQuarantineHandler", fn: moderation_handlers.ReviewQuarantineHandler, expectsJSON: true},
		{name: "TakedownContentHandler", fn: moderation_handlers.TakedownContentHandler, expectsJSON: true},
	}

	for _, h := range handlers {
		t.Run(h.name+"/missing_userID_returns_401_without_internal_leak", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-missing-uid")
			c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusUnauthorized, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-missing-uid", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.NotContains(t, resp.Error, "clé 'userID' introuvable")
		})

		t.Run(h.name+"/invalid_string_userID_preserves_400_CodeInvalidPayload", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-bad-uid")
			c.Set("userID", "not-a-number")
			c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusBadRequest, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-bad-uid", resp.TraceID)
			assert.NotContains(t, resp.Error, "strconv.ParseInt")
		})

		t.Run(h.name+"/corrupt_type_userID_preserves_401_CodeUnauthorized", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-corrupt-uid")
			c.Set("userID", struct{}{})
			c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusUnauthorized, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUnauthorized, resp.Code)
			assert.Equal(t, "trace-corrupt-uid", resp.TraceID)
			assert.NotContains(t, resp.Error, "struct {}")
		})

		if h.expectsJSON {
			t.Run(h.name+"/malformed_json_returns_400_without_internal_leak", func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Set("trace_id", "trace-bad-json")
				c.Set("userID", int64(42))
				c.Request = httptest.NewRequest(http.MethodPost, "/test", bytes.NewBufferString(`{malformed-json`))
				c.Request.Header.Set("Content-Type", "application/json")

				h.fn(c)

				require.Equal(t, http.StatusBadRequest, w.Code)
				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
				assert.Equal(t, "trace-bad-json", resp.TraceID)
				assert.NotContains(t, resp.Error, "invalid character")
			})
		}
	}
}
