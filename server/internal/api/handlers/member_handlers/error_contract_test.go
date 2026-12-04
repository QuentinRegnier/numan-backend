package member_handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/member_handlers"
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
		{name: "AcceptCommunityRequestHandler", fn: member_handlers.AcceptCommunityRequestHandler, expectsJSON: true},
		{name: "BanMemberHandler", fn: member_handlers.BanMemberHandler, expectsJSON: true},
		{name: "DemoteMemberHandler", fn: member_handlers.DemoteMemberHandler, expectsJSON: true},
		{name: "GetBannedMembersHandler", fn: member_handlers.GetBannedMembersHandler, expectsJSON: true},
		{name: "GetCommunityRequestsHandler", fn: member_handlers.GetCommunityRequestsHandler, expectsJSON: true},
		{name: "GetConversationMembersHandler", fn: member_handlers.GetConversationMembersHandler, expectsJSON: true},
		{name: "GetMutedMembersHandler", fn: member_handlers.GetMutedMembersHandler, expectsJSON: true},
		{name: "MuteMemberHandler", fn: member_handlers.MuteMemberHandler, expectsJSON: true},
		{name: "PromoteMemberHandler", fn: member_handlers.PromoteMemberHandler, expectsJSON: true},
		{name: "RefuseCommunityRequestHandler", fn: member_handlers.RefuseCommunityRequestHandler, expectsJSON: true},
		{name: "UnbanMembersHandler", fn: member_handlers.UnbanMembersHandler, expectsJSON: true},
		{name: "UpdateMemberSettingsHandler", fn: member_handlers.UpdateMemberSettingsHandler, expectsJSON: true},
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
